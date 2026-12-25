import { useCallback, useEffect, useMemo, useRef, useState, useSyncExternalStore } from "react";
import { Chooser } from "./Chooser.tsx";
import { Client, type Step, type View } from "./client.ts";
import { FileList } from "./Files.tsx";
import { files, percent } from "./format.ts";
import { Landing } from "./Landing.tsx";
import { type Pick, add, fromDrop } from "./picks.ts";
import { Ticket } from "./Ticket.tsx";
import { Trust } from "./Trust.tsx";

/** Steps in which leaving the page would lose something. */
const HOLDING: Step[] = ["moving", "reconnecting", "stopped"];

export function App() {
  const client = useMemo(() => new Client(), []);
  const view = useSyncExternalStore(client.subscribe, client.current);
  const [picks, setPicks] = useState<Pick[]>([]);
  const [over, setOver] = useState(false);

  // Opening consumes one of the invitation's uses, and React's development
  // mode runs effects twice. Without the guard a dev build burns a single-use
  // invitation on the second run and shows "gone" for a link that was fine.
  const opened = useRef(false);
  useEffect(() => {
    if (opened.current) return;
    opened.current = true;
    void client.open(location.pathname, location.hash);
  }, [client]);

  // Another invitation pasted into the address bar changes only what is
  // after the '#', which by itself does not load the page again.
  useEffect(() => {
    const again = () => location.reload();
    window.addEventListener("hashchange", again);
    return () => window.removeEventListener("hashchange", again);
  }, []);

  // A transfer cannot be picked up by a new page, so ask before leaving one.
  const holding = HOLDING.includes(view.step) || (view.step === "failed" && view.done > 0);
  useEffect(() => {
    if (!holding) return;
    const warn = (e: BeforeUnloadEvent) => e.preventDefault();
    window.addEventListener("beforeunload", warn);
    return () => window.removeEventListener("beforeunload", warn);
  }, [holding]);

  // A file dropped where nothing takes it would replace the page with itself,
  // and end the transfer. So every drop is caught, wanted or not.
  const wanted = view.step === "offered" && view.mode === "receive";
  const addPicks = useCallback((more: Pick[]) => setPicks((have) => add(have, more)), []);
  useEffect(() => {
    let depth = 0;
    const hasFiles = (e: DragEvent) => e.dataTransfer?.types.includes("Files") ?? false;
    const enter = (e: DragEvent) => {
      if (!hasFiles(e)) return;
      depth++;
      if (wanted) setOver(true);
    };
    const leave = (e: DragEvent) => {
      if (hasFiles(e) && --depth <= 0) setOver(false);
    };
    const hover = (e: DragEvent) => {
      if (!hasFiles(e)) return;
      e.preventDefault();
      if (e.dataTransfer) e.dataTransfer.dropEffect = wanted ? "copy" : "none";
    };
    const drop = (e: DragEvent) => {
      if (!hasFiles(e)) return;
      e.preventDefault();
      depth = 0;
      setOver(false);
      if (wanted && e.dataTransfer) void fromDrop(e.dataTransfer).then(addPicks);
    };
    window.addEventListener("dragenter", enter);
    window.addEventListener("dragleave", leave);
    window.addEventListener("dragover", hover);
    window.addEventListener("drop", drop);
    return () => {
      window.removeEventListener("dragenter", enter);
      window.removeEventListener("dragleave", leave);
      window.removeEventListener("dragover", hover);
      window.removeEventListener("drop", drop);
      setOver(false);
    };
  }, [wanted, addPicks]);

  useWakeLock(view.step === "moving" || view.step === "reconnecting");
  const title = tabTitle(view);
  useEffect(() => {
    document.title = title;
  }, [title]);

  return (
    <div className="shell">
      <header className="topbar">
        <a className="wordmark" href="/">
          <svg className="mark" viewBox="0 0 32 32" aria-hidden="true">
            <path className="mark-stock" d="M4 7h24v6a3 3 0 0 0 0 6v6H4v-6a3 3 0 0 0 0-6z" />
            <path className="mark-perf" d="M20 9v14" strokeWidth="1.5" strokeDasharray="2 2" />
          </svg>
          catdrop
        </a>
      </header>
      {view.step === "none" ? (
        <Landing />
      ) : (
        <main className="invitation">
          <Ticket view={view} client={client} picks={picks} />
          {wanted && <Chooser picks={picks} onChange={setPicks} onAdd={addPicks} over={over} />}
          {view.files.length > 0 && view.step !== "connecting" && <FileList view={view} />}
        </main>
      )}
      <Trust />
      <p className="visually-hidden" aria-live="polite" aria-atomic="true">
        {announcement(view)}
      </p>
    </div>
  );
}

/** useWakeLock keeps the screen on, and so the page running, while on. */
function useWakeLock(on: boolean) {
  useEffect(() => {
    if (!on || !navigator.wakeLock) return;
    let gone = false;
    let lock: WakeLockSentinel | undefined;
    // The browser takes the lock back whenever the page is hidden.
    const take = async () => {
      if (gone || document.visibilityState !== "visible") return;
      try {
        lock = await navigator.wakeLock.request("screen");
        if (gone) void lock.release();
      } catch {
        /* refused, on a low battery for one: the transfer goes on regardless */
      }
    };
    void take();
    document.addEventListener("visibilitychange", take);
    return () => {
      gone = true;
      document.removeEventListener("visibilitychange", take);
      void lock?.release();
    };
  }, [on]);
}

function tabTitle(v: View): string {
  switch (v.step) {
    case "none":
      return "catdrop";
    case "moving":
      return `${percent(v.done, v.total)}% · catdrop`;
    case "reconnecting":
      return "Reconnecting · catdrop";
    case "stopped":
      return "Stopped · catdrop";
    case "failed":
      return `${v.problem?.title ?? "Stopped"} · catdrop`;
    case "done":
      return "Done · catdrop";
    default:
      return "An invitation · catdrop";
  }
}

/**
 * announcement is what a screen reader hears as things change. Progress is
 * told in quarters: every percent would drown out everything else.
 */
function announcement(v: View): string {
  switch (v.step) {
    case "connecting":
      return "Reaching the sender.";
    case "offered":
      return v.mode === "send" ? `Connected. ${files(v.files.length)} on offer.` : "Connected. You can choose files to send.";
    case "moving": {
      const quarter = Math.floor(percent(v.done, v.total) / 25) * 25;
      return quarter > 0 && quarter < 100 ? `${quarter} percent.` : "Under way.";
    }
    case "reconnecting":
      return "The connection dropped. Reconnecting.";
    case "stopped":
      return "Stopped.";
    case "failed":
      return v.problem ? `${v.problem.title}. ${v.problem.message}` : "";
    case "done":
      return v.mode === "receive" ? "Done. Everything was sent." : "Done. Everything is saved.";
    default:
      return "";
  }
}
