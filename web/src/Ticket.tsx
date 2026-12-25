import { type ReactNode, useEffect, useRef, useState } from "react";
import type { Client, View } from "./client.ts";
import { bytes, files, percent, spoken, timeLeft } from "./format.ts";
import { baseName } from "./names.ts";
import { type Pick, totalSize } from "./picks.ts";
import { canChoosePlace, handOver, needsFolder } from "./storage.ts";

/** What the ticket says at one step. */
interface Face {
  kind: string;
  title: ReactNode;
  body?: ReactNode;
  actions?: ReactNode;
  stub: Stub;
}

interface Stub {
  /** How full the hole is, or "punched" once the ticket has been used. */
  hole: number | "punched" | "busy";
  /** A figure, or a word in its place. */
  figure?: string;
  word?: string;
  label?: string;
}

/**
 * The invitation, drawn as a claim ticket: what it is for on the left, and
 * past the perforation how far along it is.
 */
export function Ticket({ view, client, picks }: { view: View; client: Client; picks: Pick[] }) {
  const f = face(view, client, picks);
  const dead = view.step === "failed" && !view.problem?.retry;

  // The button somebody pressed is often gone at the next step. Without this
  // the keyboard would start over from the top of the page.
  const title = useRef<HTMLHeadingElement>(null);
  useEffect(() => {
    if (view.step !== "opening" && document.activeElement === document.body) title.current?.focus({ preventScroll: true });
  }, [view.step]);

  return (
    <section className={`ticket is-${view.step}${dead ? " is-void" : ""}`} aria-label="Invitation">
      <div className="ticket-main">
        <p className="ticket-kind">{f.kind}</p>
        <h1 className="ticket-title" ref={title} tabIndex={-1}>
          {f.title}
        </h1>
        {f.body && <div className="ticket-body">{f.body}</div>}
        {f.actions && <div className="ticket-actions">{f.actions}</div>}
      </div>
      <div className="ticket-stub">
        <Hole fill={f.stub.hole} />
        <div className="stub-text">
          {f.stub.figure && <p className="stub-figure">{f.stub.figure}</p>}
          {f.stub.word && <p className="stub-word">{f.stub.word}</p>}
          {f.stub.label && <p className="stub-label">{f.stub.label}</p>}
        </div>
      </div>
    </section>
  );
}

function Hole({ fill }: { fill: Stub["hole"] }) {
  const state = typeof fill === "number" ? "open" : fill;
  // Set through the DOM, which the content security policy allows; a style
  // attribute in markup it does not.
  return <span className="hole" data-state={state} style={{ "--p": typeof fill === "number" ? fill : 0 } as React.CSSProperties} aria-hidden="true" />;
}

function Bar({ done, total }: { done: number; total: number }) {
  return (
    <div
      className="bar"
      role="progressbar"
      aria-valuemin={0}
      aria-valuemax={100}
      aria-valuenow={percent(done, total)}
      aria-label="Progress"
    >
      <span className="bar-fill" style={{ transform: `scaleX(${total > 0 ? done / total : 1})` }} />
    </div>
  );
}

/** A note the sender's catdrop wrote by itself: how much there is. */
const COUNTED = /^[\d,]+ files?, [\d.,]+ \w+$/;

function face(v: View, client: Client, picks: Pick[]): Face {
  const put = v.mode === "receive";
  const pct = `${percent(v.done, v.total)}%`;
  const share = v.total > 0 ? v.done / v.total : 0;
  const amount = `${bytes(v.done)} of ${bytes(v.total)}`;
  const theirs = v.hint && !COUNTED.test(v.hint) ? <q>{v.hint}</q> : undefined;

  switch (v.step) {
    case "none":
    case "opening":
      return { kind: "Invitation", title: "Opening it…", stub: { hole: "busy" } };

    case "ready":
      return {
        kind: v.hint ? (theirs ? "Somebody sent you an invitation, saying" : "Somebody is sending you") : "Invitation",
        title: theirs ?? v.hint ?? "Somebody wants to share files with you",
        body: (
          <p>
            Connecting makes an encrypted line to their computer, through a relay that cannot read
            what it carries. No file moves until you say so.
          </p>
        ),
        actions: (
          <>
            <button className="btn btn-on-ticket" onClick={() => client.connect()}>
              Connect
            </button>
            {v.command && <WithProgram command={v.command} />}
          </>
        ),
        stub: { hole: 0, word: "Unused", label: "Nobody has been contacted" },
      };

    case "connecting":
      return {
        kind: "Connecting",
        title: "Reaching the sender…",
        body: v.loaded < 1 ? (
          <p>First, the part of this page that makes the connection: a few megabytes, which your browser keeps for next time.</p>
        ) : (
          <Patience />
        ),
        actions: (
          <button className="btn btn-on-ticket-quiet" onClick={() => client.stop()}>
            Cancel
          </button>
        ),
        stub:
          v.loaded < 1
            ? { hole: v.loaded, figure: `${percent(v.loaded, 1)}%`, label: "of the client loaded" }
            : { hole: "busy", word: "Calling", label: "waiting for an answer" },
      };

    case "offered":
      return put ? offeredInbox(client, picks, theirs) : offeredFiles(v, client, theirs);

    case "moving":
    case "reconnecting": {
      const n = v.files.length;
      const row = v.files[Math.min(v.finished, n - 1)];
      const verb = put ? "Sending" : "Saving";
      const back = v.step === "reconnecting";
      const ending = v.done >= v.total;
      return {
        kind: back ? "The connection dropped" : n > 1 ? `${verb} file ${Math.min(v.finished + 1, n)} of ${n}` : verb,
        title: back ? "Reaching the sender again…" : row ? baseName(row.name) : verb,
        body: (
          <>
            <Bar done={v.done} total={v.total} />
            <p className="ticket-line">
              {amount}
              {back ? (put ? " is through." : " is safe here.") : v.speed > 0 && !ending && !v.still ? ` at ${bytes(Math.round(v.speed))} a second` : ""}
            </p>
            {v.still && !back && !ending && <p>Nothing has come through for a few seconds. Their computer or the connection may be held up.</p>}
          </>
        ),
        actions: (
          <button className="btn btn-on-ticket-quiet" onClick={() => client.stop()}>
            Stop
          </button>
        ),
        stub: {
          hole: share,
          figure: pct,
          label: back ? "on hold" : ending ? "finishing" : v.still ? "waiting" : timeLeft(v.speed > 0 ? (v.total - v.done) / v.speed : Number.NaN) || "just started",
        },
      };
    }

    case "stopped":
      return {
        kind: "Stopped",
        title: put ? "The rest has not been sent" : "The rest has not arrived",
        body: (
          <>
            <Bar done={v.done} total={v.total} />
            <p className="ticket-line">{amount}</p>
            <p>
              {put
                ? "Files that are through are on their computer. Continue sends the others, as long as this page stays open and their catdrop is still running."
                : "What has arrived is kept while this page stays open. Continue fetches the rest, as long as the sender's catdrop is still running."}
            </p>
          </>
        ),
        actions: (
          <button className="btn btn-on-ticket" onClick={() => client.resume()}>
            Continue
          </button>
        ),
        stub: { hole: share, figure: pct, label: "on hold" },
      };

    case "failed": {
      const p = v.problem;
      const begun = v.done > 0;
      return {
        kind: begun ? "Interrupted" : p?.retry ? "Not connected" : "Invitation",
        title: p?.title,
        body: (
          <>
            <p>{p?.message}</p>
            {begun && (
              <>
                <Bar done={v.done} total={v.total} />
                <p className="ticket-line">{amount}</p>
              </>
            )}
          </>
        ),
        actions: p?.retry && (
          <>
            <button className="btn btn-on-ticket" onClick={() => client.resume()}>
              {begun ? "Continue" : "Try again"}
            </button>
            {v.command && <WithProgram command={v.command} />}
          </>
        ),
        stub: begun ? { hole: share, figure: pct, label: "on hold" } : p?.retry ? { hole: 0, word: "On hold" } : { hole: 0, word: "Void" },
      };
    }

    case "done":
      return done(v);
  }
}

function offeredFiles(v: View, client: Client, theirs: ReactNode): Face {
  const n = v.files.length;
  const one = n === 1 ? baseName(v.files[0].name) : undefined;
  const offered = v.files.map((f) => ({ ...f, chunk_size: 0, chunks: [] }));
  const folder = needsFolder(offered);
  const place = canChoosePlace();
  if (n === 0) {
    return {
      kind: "Connected",
      title: "There is nothing to save",
      body: <p>The sender is offering no files.</p>,
      stub: { hole: 0, word: "Empty" },
    };
  }
  return {
    kind: "Connected. They are offering you",
    title: one ?? files(n),
    body: (
      <>
        {theirs && <p className="their-words">They call it {theirs}</p>}
        <p>
          {place
            ? folder
              ? "Everything is written into the folder you choose as it arrives, and nothing already there is replaced."
              : "It is written straight to the place you choose as it arrives."
            : n > 1
              ? "Your browser holds them until all have arrived, then puts them with your downloads as one .zip file."
              : "Your browser holds it until all of it has arrived, then puts it with your downloads."}
        </p>
      </>
    ),
    actions: (
      <button className="btn btn-on-ticket" onClick={() => client.download()}>
        {place ? (folder ? "Choose a folder and save" : "Save as…") : "Download"}
      </button>
    ),
    stub: { hole: 0, figure: bytes(v.total), label: one ? "in one file" : `in ${files(n)}` },
  };
}

function offeredInbox(client: Client, picks: Pick[], theirs: ReactNode): Face {
  const n = picks.length;
  return {
    kind: "Connected. They are asking you for files",
    title: theirs ?? "Send files to their computer",
    body: <p>Add what you want to send. It goes straight to the other computer, and is stored nowhere on the way.</p>,
    actions: (
      <button className="btn btn-on-ticket" disabled={n === 0} onClick={() => client.upload(picks)}>
        {n === 0 ? "Send" : `Send ${files(n)}`}
      </button>
    ),
    stub: n === 0 ? { hole: 0, word: "Empty", label: "Nothing chosen yet" } : { hole: 0, figure: bytes(totalSize(picks)), label: `in ${files(n)}` },
  };
}

const all = (n: number) => (n === 2 ? "Both files" : `All ${files(n)}`);

function done(v: View): Face {
  const n = v.files.length;
  const one = n === 1 ? baseName(v.files[0].name) : undefined;
  const label = `${bytes(v.total)}${v.took ? ` in ${spoken(v.took)}` : ""}`;
  if (v.mode === "receive") {
    return {
      kind: "Sent",
      title: one ?? all(n),
      body: <p>{one ? "It is" : "They are"} on the other computer now. You can close this page.</p>,
      stub: { hole: "punched", word: "Done", label },
    };
  }
  const again = v.saved?.download;
  return {
    kind: "Saved",
    title: one ?? all(n),
    body: again ? (
      <p>
        Your browser has <strong>{again.name}</strong> among its downloads.{" "}
        {one ? "It was" : "Every file was"} checked against the sender's copy.
      </p>
    ) : (
      <p>
        {one ? "It is saved" : "They are"}
        {v.saved?.where && (
          <>
            {one && v.saved.where === one ? "" : one && !v.files[0].name.includes("/") ? " as " : " in "}
            {one && v.saved.where === one ? "" : <strong>{v.saved.where}</strong>}
          </>
        )}
        , and {one ? "was" : "every one was"} checked against the sender's copy. You can close this page.
      </p>
    ),
    actions: again && (
      <button className="btn btn-on-ticket-quiet" onClick={() => handOver(again)}>
        Download it again
      </button>
    ),
    stub: { hole: "punched", word: "Done", label },
  };
}

/** Patience says more once an answer has been a while in coming. */
function Patience() {
  const [long, setLong] = useState(false);
  useEffect(() => {
    const t = setTimeout(() => setLong(true), 8000);
    return () => clearTimeout(t);
  }, []);
  return long ? (
    <p>Still no answer. The sender's computer has to be awake, with catdrop running on it. This goes on trying for a minute.</p>
  ) : (
    <p>This takes a few seconds. catdrop has to be running on their computer.</p>
  );
}

/**
 * WithProgram shows the command that opens this invitation outside the
 * browser. The link itself may no longer work there: opening it here used it.
 */
function WithProgram({ command }: { command: string }) {
  const [open, setOpen] = useState(false);
  const [copied, setCopied] = useState(false);
  useEffect(() => {
    if (!copied) return;
    const t = setTimeout(() => setCopied(false), 2500);
    return () => clearTimeout(t);
  }, [copied]);
  return (
    <>
      <button className="btn btn-on-ticket-quiet" aria-expanded={open} onClick={() => setOpen(!open)}>
        Use the catdrop program
      </button>
      {open && (
        <div className="program">
          <p>Run this on the computer that should have the files. Use one or the other: an invitation belongs to whichever connects first.</p>
          <code className="ticket-code" tabIndex={0}>
            {command}
          </code>
          <button className="btn btn-on-ticket-quiet" onClick={() => navigator.clipboard.writeText(command).then(() => setCopied(true), () => {})}>
            {copied ? "Copied" : "Copy the command"}
          </button>
        </div>
      )}
    </>
  );
}
