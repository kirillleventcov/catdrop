import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import {
  decodeDirect,
  decodeSecret,
  fetchInvite,
  inviteIdFromPath,
  isDirect,
  openInvite,
  parseFragmentKey,
  type Payload,
} from "./invite.ts";
import { loadIdentity } from "./identity.ts";
import { Session, type Progress as ProgressFn } from "./session.ts";
import { openSinks, streamingSupported, type ChunkSink } from "./storage.ts";
import { base64ToBytes, numChunks, type Manifest } from "./wire.ts";
import { dial, loadWasm } from "./wasm.ts";

type Phase = "loading" | "ready" | "connecting" | "offered" | "transferring" | "done" | "error";

interface ProgressState {
  file: string;
  done: number;
  total: number;
}

/**
 * Everything a dropped connection must not lose.
 *
 * It lives in a ref rather than state because it is mutated as chunks land
 * and read by a later reconnect, never rendered directly. present[] is
 * handed to Session.download, which updates it in place, so a reconnect
 * asks the sender only for what is still missing. Sinks stay open across
 * reconnects: a file being written straight to disk keeps its handle, and
 * an in-memory one keeps its chunks.
 */
interface Transfer {
  manifestKey: string;
  present: boolean[][];
  finished: boolean[];
  sinks: ChunkSink[];
  /** Receive mode: the files the user picked, and which are already sent. */
  uploads: File[];
  uploaded: boolean[];
}

export function App() {
  const [phase, setPhase] = useState<Phase>("loading");
  const [error, setError] = useState<string | null>(null);
  const [payload, setPayload] = useState<Payload | null>(null);
  const [manifest, setManifest] = useState<Manifest | null>(null);
  const [session, setSession] = useState<Session | null>(null);
  const [progress, setProgress] = useState<ProgressState | null>(null);
  const [saved, setSaved] = useState<string[]>([]);
  const [picked, setPicked] = useState<File[]>([]);
  const transfer = useRef<Transfer | null>(null);

  const brokerBase = useMemo(() => window.location.origin, []);

  // Resolve the invitation from the URL before doing anything else, so a bad
  // link fails without loading tens of megabytes of WebAssembly.
  //
  // The ref guard matters: fetching consumes one of the invitation's uses,
  // and React's development-mode StrictMode runs effects twice. Without it a
  // dev build burns a single-use invitation on the second run and shows
  // "gone" for a link that was fine.
  const resolved = useRef(false);
  useEffect(() => {
    if (resolved.current) return;
    resolved.current = true;
    (async () => {
      try {
        const p = await resolveInvitation(brokerBase);
        setPayload(p);
        setPhase("ready");
      } catch (e) {
        setError(message(e));
        setPhase("error");
      }
    })();
  }, [brokerBase]);

  // Leaving mid-transfer loses the connection, and with a single-use
  // invitation the page cannot simply be reopened. Ask first.
  useEffect(() => {
    if (phase !== "transferring") return;
    const warn = (e: BeforeUnloadEvent) => {
      e.preventDefault();
    };
    window.addEventListener("beforeunload", warn);
    return () => window.removeEventListener("beforeunload", warn);
  }, [phase]);

  useEffect(
    () => () => {
      void session?.close();
    },
    [session],
  );

  /** openSession brings up a fresh tunnel under this browser's identity. */
  const openSession = useCallback(async (): Promise<{ s: Session; m: Manifest }> => {
    if (!payload) throw new Error("No invitation loaded.");
    await loadWasm();
    const id = await loadIdentity();
    const stream = await dial(payload.token, payload.port, id.privateKey);
    const s = await Session.open(
      stream,
      decodeSecret(payload.session_secret),
      base64ToBytes(id.publicKey),
    );
    const m = await s.manifest();
    return { s, m };
  }, [payload]);

  const connect = useCallback(async () => {
    setPhase("connecting");
    setError(null);
    try {
      const { s, m } = await openSession();
      setSession(s);
      setManifest(m);
      setPhase("offered");
    } catch (e) {
      setError(message(e));
      setPhase("error");
    }
  }, [openSession]);

  const report: ProgressFn = useCallback((file, done, total) => {
    setProgress({ file, done, total });
  }, []);

  /**
   * runSend drives the send-mode transfer against whatever session is
   * current, skipping files already finished and resuming the rest from
   * their present[] state.
   */
  const runSend = useCallback(
    async (s: Session, m: Manifest, t: Transfer) => {
      for (const [i, f] of m.files.entries()) {
        if (t.finished[i]) continue;
        await s.download(m, i, t.sinks[i], report, t.present[i]);
        await t.sinks[i].finish();
        t.finished[i] = true;
        setSaved(m.files.filter((_, j) => t.finished[j]).map((x) => x.name));
        void f;
      }
      await s.done();
      setPhase("done");
      await s.close();
    },
    [report],
  );

  /** runReceive uploads every picked file not yet delivered. */
  const runReceive = useCallback(
    async (s: Session, t: Transfer) => {
      for (const [i, file] of t.uploads.entries()) {
        if (t.uploaded[i]) continue;
        await s.upload(file, report);
        t.uploaded[i] = true;
        setSaved(t.uploads.filter((_, j) => t.uploaded[j]).map((x) => x.name));
      }
      await s.done();
      setPhase("done");
      await s.close();
    },
    [report],
  );

  const download = useCallback(async () => {
    if (!session || !manifest) return;
    setError(null);
    try {
      // Sinks are opened here, inside the click, because the file pickers
      // need the user gesture and it does not survive the first await on
      // the network. See storage.openSinks.
      const sinks = await openSinks(manifest.files);
      const t: Transfer = {
        manifestKey: manifestKey(manifest),
        present: manifest.files.map((f) => new Array<boolean>(numChunks(f)).fill(false)),
        finished: manifest.files.map(() => false),
        sinks,
        uploads: [],
        uploaded: [],
      };
      transfer.current = t;
      setPhase("transferring");
      await runSend(session, manifest, t);
    } catch (e) {
      setError(message(e));
      setPhase("error");
    }
  }, [session, manifest, runSend]);

  const upload = useCallback(async () => {
    if (!session || !manifest || picked.length === 0) return;
    setError(null);
    const t: Transfer = {
      manifestKey: manifestKey(manifest),
      present: [],
      finished: [],
      sinks: [],
      uploads: picked,
      uploaded: picked.map(() => false),
    };
    transfer.current = t;
    setPhase("transferring");
    try {
      await runReceive(session, t);
    } catch (e) {
      setError(message(e));
      setPhase("error");
    }
  }, [session, manifest, picked, runReceive]);

  /**
   * resume reconnects after a failure and carries on from where the
   * transfer stopped. It works within one sender session only: the sender's
   * token dies with its process, so if the sender has exited this fails
   * with the same "no response" a stranger would get.
   */
  const resume = useCallback(async () => {
    const t = transfer.current;
    if (!t || !manifest) {
      await connect();
      return;
    }
    setPhase("connecting");
    setError(null);
    try {
      const { s, m } = await openSession();
      if (manifestKey(m) !== t.manifestKey) {
        throw new Error(
          "The sender is now offering something different, so the interrupted transfer cannot be resumed.",
        );
      }
      setSession(s);
      setManifest(m);
      setPhase("transferring");
      if (m.mode === "send") await runSend(s, m, t);
      else await runReceive(s, t);
    } catch (e) {
      setError(message(e));
      setPhase("error");
    }
  }, [manifest, connect, openSession, runSend, runReceive]);

  const canRetry = phase === "error" && payload !== null;
  const isReceive = manifest?.mode === "receive";

  return (
    <main>
      <header>
        <h1>catdrop</h1>
        <p className="sub">End-to-end encrypted file transfer, straight from the sender.</p>
      </header>

      {error && (
        <div className="panel error" role="alert">
          <strong>Something went wrong</strong>
          <p>{error}</p>
          {canRetry && (
            <>
              <button onClick={resume}>
                {transfer.current ? "Reconnect and continue" : "Try again"}
              </button>
              <p className="muted small">
                Retry here rather than reloading. Opening a short link uses it up, so a
                reloaded page may not be able to open it again. Retrying works only while
                the sender is still running.
              </p>
            </>
          )}
        </div>
      )}

      {phase === "loading" && <p className="muted">Opening the invitation…</p>}

      {phase === "ready" && payload && (
        <section className="panel">
          <h2>You have been sent an invitation</h2>
          {payload.hint && (
            <p className="hint">
              The sender describes this as: <em>{payload.hint}</em>
            </p>
          )}
          <p>
            Nothing is transferred until you connect. Connecting opens an encrypted tunnel
            to the sender's computer, through a relay that cannot read what it carries.
          </p>
          <button onClick={connect}>Connect to the sender</button>
          <FirstLoadNote />
        </section>
      )}

      {phase === "connecting" && (
        <section className="panel">
          <h2>Connecting…</h2>
          <p className="muted">
            Starting the client and reaching the sender through the relay. This can take a
            few seconds on a first load.
          </p>
        </section>
      )}

      {(phase === "offered" || phase === "transferring") && manifest && !isReceive && (
        <section className="panel">
          <h2>{phase === "offered" ? "Ready to download" : "Downloading"}</h2>
          <ul className="files">
            {manifest.files.map((f) => (
              <li key={f.name}>
                <span className="name">{f.name}</span>
                <span className="size">{humanBytes(f.size)}</span>
              </li>
            ))}
          </ul>
          <p className="muted">
            {manifest.files.length} {manifest.files.length === 1 ? "file" : "files"},{" "}
            {humanBytes(manifest.total_size)} in all
          </p>

          {phase === "offered" && manifest.files.length > 0 && (
            <button onClick={download}>
              {manifest.files.length > 1 ? "Choose a folder and download" : "Download"}
            </button>
          )}
          {phase === "offered" && manifest.files.length === 0 && (
            <p className="muted">The sender is offering no files.</p>
          )}
          {phase === "transferring" && progress && <Progress {...progress} />}
          <StorageNote />
        </section>
      )}

      {(phase === "offered" || phase === "transferring") && manifest && isReceive && (
        <section className="panel">
          <h2>{phase === "offered" ? "The sender is asking for files" : "Uploading"}</h2>
          <p>
            Choose what to send. Each file goes straight to the sender's computer over the
            encrypted tunnel; nothing is stored anywhere along the way.
          </p>
          {phase === "offered" && (
            <>
              <input
                type="file"
                multiple
                onChange={(e) => setPicked(Array.from(e.target.files ?? []))}
              />
              {picked.length > 0 && (
                <ul className="files">
                  {picked.map((f) => (
                    <li key={f.name}>
                      <span className="name">{f.name}</span>
                      <span className="size">{humanBytes(f.size)}</span>
                    </li>
                  ))}
                </ul>
              )}
              <button onClick={upload} disabled={picked.length === 0}>
                Send{" "}
                {picked.length === 0
                  ? "files"
                  : `${picked.length} ${picked.length === 1 ? "file" : "files"}`}
              </button>
            </>
          )}
          {phase === "transferring" && progress && <Progress {...progress} />}
        </section>
      )}

      {phase === "done" && (
        <section className="panel success">
          <h2>Done</h2>
          <ul className="files">
            {saved.map((n) => (
              <li key={n}>
                <span className="name">{n}</span>
              </li>
            ))}
          </ul>
          <p className="muted">
            {isReceive
              ? "The sender has your files. This link stops working when their catdrop stops."
              : "You have everything. This link stops working when the sender's catdrop stops."}
          </p>
        </section>
      )}

      <ThreatModel />
    </main>
  );
}

/**
 * manifestKey identifies what a manifest offers, so a reconnect can tell
 * whether it is still resuming the same transfer.
 */
function manifestKey(m: Manifest): string {
  return JSON.stringify({ mode: m.mode, files: m.files });
}

/**
 * Where a resolved invitation is kept for this tab's lifetime.
 *
 * A brokered invitation is deleted from the broker when it is fetched, so a
 * reload would otherwise turn a momentary hiccup into "this invitation is
 * gone". sessionStorage is per tab and cleared when it closes, and the
 * payload is already in this tab's memory, so keeping it there adds no
 * exposure the tab did not already have.
 */
const PAYLOAD_KEY = "catdrop.invite.v1";

/**
 * Resolve the invitation from either a brokered link (fragment key plus an
 * id) or a direct one pasted into the fragment.
 */
async function resolveInvitation(brokerBase: string): Promise<Payload> {
  const fragment = window.location.hash.replace(/^#/, "");
  if (isDirect(fragment)) return decodeDirect(fragment);

  const id = inviteIdFromPath(window.location.pathname);
  const key = parseFragmentKey(fragment);

  const cached = readCachedPayload(id);
  if (cached) return cached;

  const sealed = await fetchInvite(brokerBase, id);
  const p = openInvite(key, sealed);
  try {
    sessionStorage.setItem(PAYLOAD_KEY, JSON.stringify({ id, payload: p }));
  } catch {
    /* storage denied: a reload will have to fetch again */
  }
  return p;
}

function readCachedPayload(id: string): Payload | null {
  try {
    const raw = sessionStorage.getItem(PAYLOAD_KEY);
    if (!raw) return null;
    const c = JSON.parse(raw) as { id: string; payload: Payload };
    if (c.id === id && c.payload?.token && c.payload?.port) return c.payload;
  } catch {
    /* unreadable */
  }
  return null;
}

function Progress({ file, done, total }: ProgressState) {
  const pct = total > 0 ? (done / total) * 100 : 100;
  return (
    <div className="progress">
      <div className="bar">
        <div className="fill" style={{ width: `${pct}%` }} />
      </div>
      <p className="muted">
        {file} — {humanBytes(done)} of {humanBytes(total)} ({pct.toFixed(1)}%)
      </p>
    </div>
  );
}

function FirstLoadNote() {
  return (
    <p className="muted small">
      The first connection downloads the catdrop client, a few megabytes. It is cached afterwards.
    </p>
  );
}

function StorageNote() {
  if (streamingSupported()) {
    return (
      <p className="muted small">
        Files are written straight to disk as they arrive, so size is not limited by memory.
        If the connection drops, you can reconnect and continue from where it stopped, as
        long as the sender is still running.
      </p>
    );
  }
  return (
    <p className="muted small">
      This browser cannot save straight to disk, so files are held in memory until the
      transfer finishes. For large files, use a Chromium-based browser or the{" "}
      <code>catdrop</code> command-line client.
    </p>
  );
}

/**
 * The honest version of what this protects against.
 *
 * It is on the page rather than buried in a README because the single most
 * likely misunderstanding -- that a one-time link stops working once used --
 * is wrong in the way that matters, and because a tool shaped like this
 * invites people to assume it hides their network identity. It does not.
 */
function ThreatModel() {
  return (
    <footer className="threat">
      <h3>What this does and does not protect</h3>
      <ul>
        <li>
          <strong>Protected:</strong> the file is encrypted end to end. No cloud provider
          holds it, the relay only ever sees ciphertext, and nothing is stored at rest.
        </li>
        <li>
          <strong>Not hidden: IP addresses.</strong> The relay and the site serving this
          page see yours. Unless the sender chose a private transfer, their computer tells
          whoever connects its network addresses too. To hide who you are from a
          determined adversary, use OnionShare over Tor instead; this is the wrong tool.
        </li>
        <li>
          <strong>Not hidden: that a transfer happened.</strong> The relay operator sees
          sizes and timing. There is no padding and no cover traffic.
        </li>
        <li>
          <strong>A used link is not a revoked link.</strong> A link for a set number of
          people stops opening once that many have opened it; a link for anyone never does.
          Neither takes access away from anyone who already opened it. The transfer stops
          working when the sender's catdrop stops, and nothing else ends it.
        </li>
      </ul>
    </footer>
  );
}

function humanBytes(n: number): string {
  if (n < 1024) return `${n} B`;
  const units = ["KiB", "MiB", "GiB", "TiB"];
  let v = n / 1024;
  let i = 0;
  while (v >= 1024 && i < units.length - 1) {
    v /= 1024;
    i++;
  }
  return `${v.toFixed(1)} ${units[i]}`;
}

function message(e: unknown): string {
  return e instanceof Error ? e.message : String(e);
}
