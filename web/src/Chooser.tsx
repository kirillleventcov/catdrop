import { useRef } from "react";
import { bytes, files } from "./format.ts";
import { type Pick, fromDialog, totalSize } from "./picks.ts";

/** Chooser collects what to send to somebody's inbox. */
export function Chooser({
  picks,
  onChange,
  onAdd,
  over,
}: {
  picks: Pick[];
  onChange: (p: Pick[]) => void;
  onAdd: (p: Pick[]) => void;
  over: boolean;
}) {
  const fileInput = useRef<HTMLInputElement>(null);
  const folderInput = useRef<HTMLInputElement>(null);
  const take = (el: HTMLInputElement) => {
    onAdd(fromDialog(el.files ?? []));
    el.value = ""; // so that choosing the same file again counts as a change
  };
  return (
    <section className="chooser" aria-label="Files to send">
      <div className={`dropzone${over ? " is-over" : ""}`}>
        <p className="dropzone-title">{over ? "Let go to add them" : "Drop files or folders here"}</p>
        <div className="btn-row">
          <button className="btn" onClick={() => fileInput.current?.click()}>
            Choose files
          </button>
          <button className="btn" onClick={() => folderInput.current?.click()}>
            Choose a folder
          </button>
        </div>
        <input ref={fileInput} type="file" multiple hidden onChange={(e) => take(e.currentTarget)} aria-label="Files to send" />
        <input
          ref={folderInput}
          type="file"
          multiple
          hidden
          onChange={(e) => take(e.currentTarget)}
          aria-label="A folder to send"
          {...{ webkitdirectory: "" }}
        />
      </div>
      {picks.length > 0 && (
        <>
          <ul className="filelist">
            {picks.map((p, i) => {
              const cut = p.path.lastIndexOf("/") + 1;
              return (
                <li className="file is-pick" key={`${p.path} ${p.file.size} ${p.file.lastModified}`}>
                  <span className="file-name" title={p.path}>
                    {cut > 0 && <span className="file-folder">{p.path.slice(0, cut)}</span>}
                    <span className="file-base">{p.path.slice(cut)}</span>
                  </span>
                  <span className="file-size">{bytes(p.file.size)}</span>
                  <button
                    className="icon-btn"
                    aria-label={`Remove ${p.path}`}
                    onClick={() => onChange(picks.filter((_, j) => j !== i))}
                  >
                    ×
                  </button>
                </li>
              );
            })}
          </ul>
          <p className="chooser-sum">
            {files(picks.length)}, {bytes(totalSize(picks))}
            <button className="link-btn" onClick={() => onChange([])}>
              Remove all
            </button>
          </p>
        </>
      )}
    </section>
  );
}
