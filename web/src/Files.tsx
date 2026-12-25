import { memo, useState } from "react";
import type { View } from "./client.ts";
import { bytes, files } from "./format.ts";

/** How many rows are shown before "Show all". */
const SHOWN = 8;

/**
 * FileList is what the invitation covers, ticked off as it goes. Of a long
 * list it shows the part around the file under way, until asked for the rest.
 */
export function FileList({ view }: { view: View }) {
  const [all, setAll] = useState(false);
  const n = view.files.length;
  // One file is on the ticket already.
  if (n === 1 && !view.files[0].name.includes("/")) return null;

  const cut = !all && n > SHOWN + 1;
  const started = view.step !== "offered";
  const from = cut ? Math.max(0, Math.min(view.finished - 2, n - SHOWN)) : 0;
  const rows = cut ? view.files.slice(from, from + SHOWN) : view.files;
  return (
    <section className="files" aria-label="Files">
      <ul className="filelist">
        {rows.map((f, i) => (
          <FileRow
            key={from + i}
            name={f.name}
            size={f.size}
            state={!started ? "" : from + i < view.finished ? "is-done" : from + i === view.finished && view.step === "moving" ? "is-now" : ""}
          />
        ))}
      </ul>
      {n > SHOWN + 1 && (
        <button className="link-btn" onClick={() => setAll(!all)}>
          {all ? "Show fewer" : `Show all ${files(n)}`}
        </button>
      )}
    </section>
  );
}

const FileRow = memo(function FileRow({ name, size, state }: { name: string; size: number; state: string }) {
  const cut = name.lastIndexOf("/") + 1;
  return (
    <li className={`file ${state}`}>
      <span className="file-name" title={name}>
        {cut > 0 && <span className="file-folder">{name.slice(0, cut)}</span>}
        <span className="file-base">{name.slice(cut)}</span>
      </span>
      {state === "is-done" && <span className="visually-hidden">done</span>}
      <span className="file-size">{bytes(size)}</span>
    </li>
  );
});
