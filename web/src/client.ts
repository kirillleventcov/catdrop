/**
 * One invitation, from its link to the last file: what the page does, apart
 * from how it looks. The page draws the View and calls the methods.
 */
import { Speed } from "./format.ts";
import { loadIdentity } from "./identity.ts";
import {
  decodeDirect,
  decodeSecret,
  encodeDirect,
  fetchInvite,
  inviteIdFromPath,
  isDirect,
  openInvite,
  parseFragmentKey,
  type Payload,
} from "./invite.ts";
import { type Pick, totalSize } from "./picks.ts";
import { ConnectionLost, Problem, SaveFailed, codeOf, explain, isCancelled } from "./problem.ts";
import { Session } from "./session.ts";
import { type Destination, type Saved, openDestination, sweepPrivate } from "./storage.ts";
import { dial, loadWasm } from "./wasm.ts";
import { type Manifest, base64ToBytes, chunkRange, numChunks } from "./wire.ts";

/**
 * Where things stand.
 *
 *   none          there is no invitation in the address
 *   opening       it is being fetched
 *   ready         it is open, and nobody has been contacted
 *   connecting    the sender is being reached for the first time
 *   offered       the sender said what they have, or that they want files
 *   moving        files are crossing
 *   reconnecting  the connection dropped and is being made again
 *   stopped       the person at this end stopped it
 *   failed        see problem
 *   done          everything has crossed
 */
export type Step =
  | "none"
  | "opening"
  | "ready"
  | "connecting"
  | "offered"
  | "moving"
  | "reconnecting"
  | "stopped"
  | "failed"
  | "done";

export interface Row {
  name: string;
  size: number;
}

export interface View {
  step: Step;
  /** The sender's own words about what this is. */
  hint?: string;
  /** The invitation for the catdrop program, until this browser takes it up. */
  command?: string;
  /** While connecting: how much of the client has arrived, from 0 to 1. */
  loaded: number;
  /** What the sender said they are doing, once they have been asked. */
  mode?: "send" | "receive";
  /** The files offered or, once some are on their way, the files sent. */
  files: Row[];
  /** Files that are through; the next one is the one under way. */
  finished: number;
  done: number;
  total: number;
  /** Bytes a second, or 0 until that can be said. */
  speed: number;
  /** Nothing has moved for a while, though the connection is still there. */
  still: boolean;
  /** Seconds it took, once done. */
  took?: number;
  saved?: Saved;
  problem?: Problem;
}

/**
 * Work is one direction's transfer, and holds all that a dropped connection
 * must not lose. Running it again on a new session carries on from there.
 */
interface Work {
  readonly rows: Row[];
  readonly total: number;
  /** Bytes through, and files through. */
  done: number;
  finished: number;
  run(s: Session): Promise<void>;
  /** saved tells what became of it, once run has returned. */
  saved(): Saved | undefined;
}

class Download implements Work {
  readonly rows: Row[];
  readonly total: number;
  finished = 0;
  /** Bytes of files that are through, and of the one under way. */
  private settled = 0;
  private current = 0;
  private present: boolean[][];

  constructor(
    private m: Manifest,
    private to: Destination,
  ) {
    this.rows = m.files;
    this.total = m.total_size;
    // Session.download updates these in place, so a new connection asks only
    // for what is still missing.
    this.present = m.files.map((f) => new Array<boolean>(numChunks(f)).fill(false));
  }

  get done(): number {
    return this.settled + this.current;
  }

  async run(s: Session): Promise<void> {
    while (this.finished < this.m.files.length) {
      const i = this.finished;
      const sink = this.to.sinks[i];
      try {
        await s.download(this.m, i, sink, (n) => (this.current = n), this.present[i]);
        await sink.finish();
      } catch (e) {
        if (e instanceof SaveFailed) {
          // What was written may be lost with the write that failed, so this
          // file comes again from its start. The others are safe.
          await sink.restart();
          this.present[i].fill(false);
        }
        // Part of a chunk is of no use to the next connection.
        this.current = this.kept(i);
        throw e;
      }
      this.settled += this.m.files[i].size;
      this.current = 0;
      this.finished++;
    }
  }

  /** kept is how much of a file has been checked and written. */
  private kept(i: number): number {
    return this.present[i].reduce((n, here, c) => n + (here ? chunkRange(this.m.files[i], c).length : 0), 0);
  }

  saved(): Saved {
    return this.to.saved();
  }
}

class Upload implements Work {
  readonly rows: Row[];
  readonly total: number;
  finished = 0;
  private settled = 0;
  private current = 0;

  constructor(private picks: Pick[]) {
    this.rows = picks.map((p) => ({ name: p.path, size: p.file.size }));
    this.total = totalSize(picks);
  }

  get done(): number {
    return this.settled + this.current;
  }

  async run(s: Session): Promise<void> {
    while (this.finished < this.picks.length) {
      const { path, file } = this.picks[this.finished];
      try {
        await s.upload(path, file, (n) => (this.current = n));
      } catch (e) {
        // A file is taken whole or not at all, so this one starts over.
        this.current = 0;
        throw e;
      }
      this.settled += file.size;
      this.current = 0;
      this.finished++;
    }
  }

  saved(): undefined {}
}

/** How long to wait before each new try, and how long to give it. */
const PAUSES_MS = [500, 3000, 8000];
const REDIAL_MS = 30_000;

/**
 * CLOSED_MS is that when it was the sender who closed the connection. They
 * have most likely stopped, and get one try in case they have not.
 */
const CLOSED_MS = 10_000;

/** How often the page hears about progress. */
const TICK_MS = 200;

/** How long nothing may move before the page says so. */
const STILL_MS = 5000;

const START: View = { step: "opening", loaded: 0, files: [], finished: 0, done: 0, total: 0, speed: 0, still: false };

export class Client {
  private view: View = START;
  private listeners = new Set<() => void>();
  private payload: Payload | undefined;
  private manifest: Manifest | undefined;
  private session: Session | undefined;
  private work: Work | undefined;
  /** Fires when the person stops what is going on. */
  private halt = new AbortController();

  constructor(private origin = globalThis.location?.origin ?? "") {}

  subscribe = (f: () => void): (() => void) => {
    this.listeners.add(f);
    return () => void this.listeners.delete(f);
  };

  current = (): View => this.view;

  private set(v: Partial<View>): void {
    this.view = { ...this.view, ...v };
    for (const f of this.listeners) f();
  }

  private fail(e: unknown): void {
    const problem = explain(e);
    if (problem.title === "Something went wrong") console.error("catdrop:", e);
    this.set({ step: "failed", problem });
  }

  /**
   * open reads the invitation in the address.
   *
   * It comes before anything else, so that a bad link fails without loading
   * megabytes of WebAssembly. Those start to load once there is something to
   * use them for, unless the person asked their browser to spare data.
   */
  async open(path: string, hash: string): Promise<void> {
    this.set({ ...START });
    void sweepPrivate();
    try {
      const p = await resolve(this.origin, path, hash.replace(/^#/, ""));
      if (!p) {
        this.set({ step: "none" });
        return;
      }
      this.payload = p;
      this.set({ step: "ready", hint: cleanHint(p.hint), command: `catdrop get ${encodeDirect(p)}` });
      const spare = (navigator as { connection?: { saveData?: boolean } }).connection?.saveData;
      if (!spare) loadWasm().catch(() => {}); // it is asked for again on connecting
    } catch (e) {
      this.fail(e);
    }
  }

  /** begin starts something the person can stop. */
  private begin(): AbortSignal {
    this.halt = new AbortController();
    return this.halt.signal;
  }

  /** stop ends what is going on, keeping what has arrived. */
  stop(): void {
    this.halt.abort();
    this.drop();
  }

  private drop(): void {
    void this.session?.abandon();
    this.session = undefined;
  }

  /** dialSender opens a session under this browser's identity. */
  private async dialSender(signal: AbortSignal, timeout?: number): Promise<{ s: Session; m: Manifest }> {
    const p = this.payload;
    if (!p) throw new Error("there is no invitation");
    await loadWasm((loaded) => this.set({ loaded }));
    this.set({ loaded: 1 });
    signal.throwIfAborted();
    const id = await loadIdentity();
    const stream = await dial({ token: p.token, port: p.port, privateKey: id.privateKey, timeout, signal });
    const drop = () => void stream.close().catch(() => {});
    signal.addEventListener("abort", drop, { once: true });
    try {
      const s = await Session.open(stream, decodeSecret(p.session_secret), base64ToBytes(id.publicKey));
      return { s, m: await s.manifest() };
    } catch (e) {
      drop();
      throw e;
    } finally {
      signal.removeEventListener("abort", drop);
    }
  }

  /** connect reaches the sender and asks what this is. */
  async connect(): Promise<void> {
    const signal = this.begin();
    this.set({ step: "connecting", problem: undefined });
    try {
      const { s, m } = await this.dialSender(signal);
      this.session = s;
      this.manifest = m;
      // From here on the invitation is this browser's, and the catdrop
      // program would be turned away as somebody else.
      this.set({
        step: "offered",
        command: undefined,
        mode: m.mode,
        files: m.mode === "send" ? m.files : [],
        total: m.total_size,
      });
    } catch (e) {
      if (signal.aborted) this.set({ step: "ready" });
      else this.fail(e);
    }
  }

  /**
   * download asks where to put the files, then fetches them. Call it straight
   * from a click: the file dialogs need one, and it does not last beyond the
   * first wait.
   */
  async download(): Promise<void> {
    const m = this.manifest;
    if (!m || this.view.step !== "offered") return;
    let to: Destination;
    try {
      to = await openDestination(m.files);
    } catch (e) {
      // Closing the dialog is not a failure; the offer still stands.
      if (!isCancelled(e)) this.fail(e);
      return;
    }
    await this.drive(new Download(m, to));
  }

  /** upload sends what was picked. */
  async upload(picks: Pick[]): Promise<void> {
    if (picks.length === 0 || this.view.step !== "offered") return;
    await this.drive(new Upload(picks));
  }

  /** resume carries on after a stop or a failure, from wherever that was. */
  async resume(): Promise<void> {
    if (this.work) await this.drive(this.work);
    else if (this.payload) await this.connect();
    else await this.open(location.pathname, location.hash);
  }

  /**
   * drive runs work until it is through, making the connection again as often
   * as it drops, as long as that gets anywhere.
   *
   * It works within one run of the sender's catdrop only. Its token dies with
   * the process, so once that has ended nobody answers.
   */
  private async drive(work: Work): Promise<void> {
    const signal = this.begin();
    const again = this.work === work;
    this.work = work;
    const speed = new Speed();
    let moved = performance.now();
    const report = () => {
      const now = performance.now();
      if (work.done !== this.view.done) moved = now;
      speed.add(work.done, now);
      this.set({ done: work.done, finished: work.finished, speed: speed.perSecond, still: now - moved > STILL_MS });
    };
    this.set({ step: "moving", problem: undefined, files: work.rows, total: work.total });
    const began = performance.now();
    const ticker = setInterval(() => this.view.step === "moving" && report(), TICK_MS);

    try {
      let closed = false;
      for (let fruitless = 0; ; ) {
        const before = work.done;
        try {
          this.session ??= await this.redial(signal, closed ? CLOSED_MS : REDIAL_MS);
          speed.reset();
          moved = performance.now();
          this.set({ step: "moving", still: false });
          await work.run(this.session);
          break;
        } catch (e) {
          this.drop();
          signal.throwIfAborted();
          const lost = e instanceof ConnectionLost || codeOf(e) === "unreachable";
          if (!lost) throw e;
          if (closed && work.done <= before) throw new ConnectionLost(undefined, true);
          closed = e instanceof ConnectionLost && e.closed;
          fruitless = work.done > before ? 0 : fruitless + 1;
          if (fruitless >= PAUSES_MS.length) throw e instanceof ConnectionLost ? e : new ConnectionLost();
          report();
          this.set({ step: "reconnecting" });
          await pause(PAUSES_MS[fruitless], signal);
        }
      }
      const s = this.session;
      this.session = undefined;
      const saved = work.saved();
      await s?.done();
      report();
      // A transfer that was stopped has no length of its own worth telling.
      this.set({ step: "done", saved, took: again ? undefined : (performance.now() - began) / 1000 });
      void s?.close();
    } catch (e) {
      report();
      if (signal.aborted) this.set({ step: "stopped" });
      else this.fail(e);
    } finally {
      clearInterval(ticker);
    }
  }

  private async redial(signal: AbortSignal, timeout: number): Promise<Session> {
    this.set({ step: "reconnecting" });
    const { s, m } = await this.dialSender(signal, timeout);
    if (offerKey(m) !== offerKey(this.manifest)) {
      void s.abandon();
      throw new Problem(
        "The sender changed the offer",
        "They are now offering something else, so this transfer cannot be continued. Open the invitation again to see what it is.",
        false,
      );
    }
    return s;
  }
}

/**
 * offerKey identifies what a manifest offers, so that a new connection can
 * tell whether it is still the same transfer.
 */
function offerKey(m: Manifest | undefined): string {
  return JSON.stringify([m?.mode, m?.files]);
}

/** pause waits, or fails as soon as signal fires. */
function pause(ms: number, signal: AbortSignal): Promise<void> {
  return new Promise((ok, fail) => {
    const stopped = () => {
      clearTimeout(timer);
      fail(signal.reason);
    };
    const timer = setTimeout(() => {
      signal.removeEventListener("abort", stopped);
      ok();
    }, ms);
    signal.addEventListener("abort", stopped, { once: true });
  });
}

/** cleanHint is the sender's note on one line, without what could disguise it. */
export function cleanHint(hint: string | undefined): string | undefined {
  const s = hint?.replace(/\p{Bidi_Control}/gu, "").replace(/[\s\p{Cc}]+/gu, " ").trim();
  return s ? [...s].slice(0, 200).join("") : undefined;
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
 * resolve reads the invitation in an address: a brokered link (a key in the
 * fragment, an id in the path) or a direct one, whole in the fragment. It is
 * null for an address that has neither.
 */
async function resolve(origin: string, path: string, fragment: string): Promise<Payload | null> {
  if (isDirect(fragment)) return decodeDirect(fragment);
  const id = inviteIdFromPath(path);
  if (!id) return null;
  const key = parseFragmentKey(fragment);

  const cached = readCached(id);
  if (cached) return cached;
  const p = openInvite(key, await fetchInvite(origin, id));
  try {
    sessionStorage.setItem(PAYLOAD_KEY, JSON.stringify({ id, payload: p }));
  } catch {
    /* storage denied: a reload will have to fetch again */
  }
  return p;
}

function readCached(id: string): Payload | null {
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
