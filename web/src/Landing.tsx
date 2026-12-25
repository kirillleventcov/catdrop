import { type FormEvent, useState } from "react";
import { readInvitation } from "./invite.ts";

/** Landing is the page without an invitation: somewhere to paste one. */
export function Landing() {
  const [bad, setBad] = useState(false);

  const go = (text: string): boolean => {
    const u = readInvitation(text, location.origin);
    if (!u) return false;
    // To the site that keeps it, if that is another one. What the visitor
    // pasted is what they asked to open.
    location.assign(u);
    return true;
  };
  const submit = (e: FormEvent<HTMLFormElement>) => {
    e.preventDefault();
    const text = new FormData(e.currentTarget).get("invitation");
    setBad(!go(String(text ?? "")));
  };

  return (
    <main className="landing">
      <h1 className="headline">Files, straight from one computer to another.</h1>
      <p className="lead">
        Somebody sends you an invitation, and you open it here. The files come directly from their
        computer, encrypted all the way and stored nowhere in between.
      </p>

      <form className="ghost" onSubmit={submit}>
        <div className="ghost-main">
          <label className="ghost-title" htmlFor="invitation">
            Have an invitation?
          </label>
          <div className="paste-row">
            <input
              id="invitation"
              name="invitation"
              className="input input-code"
              placeholder="Paste it here"
              autoComplete="off"
              autoCapitalize="off"
              spellCheck={false}
              aria-invalid={bad}
              aria-describedby="invitation-help"
              onChange={() => setBad(false)}
              onPaste={(e) => {
                if (go(e.clipboardData.getData("text"))) e.preventDefault();
              }}
            />
            <button className="btn btn-primary">Open</button>
          </div>
          <p id="invitation-help" className={bad ? "hint is-error" : "hint"} role={bad ? "alert" : undefined}>
            {bad
              ? "That is not a whole invitation. Copy all of it, including everything after the #."
              : "It is a link, or a long text that starts with catdrop1_."}
          </p>
        </div>
        <div className="ghost-stub" aria-hidden="true">
          <span className="hole" />
        </div>
      </form>

      <section className="terms" aria-labelledby="send">
        <div className="terms-head">
          <h2 id="send">Sending something yourself</h2>
          <p>
            That starts with the catdrop program, which is free software.{" "}
            <a href="https://github.com/kirillleventcov/catdrop" rel="noreferrer">
              Get catdrop
            </a>
          </p>
        </div>
        <dl>
          <div>
            <dt>
              <code>catdrop send photos/</code>
            </dt>
            <dd>Prints an invitation to give to somebody.</dd>
          </div>
          <div>
            <dt>
              <code>catdrop inbox</code>
            </dt>
            <dd>Prints one that lets them send files to you.</dd>
          </div>
          <div>
            <dt>
              <code>catdrop ui</code>
            </dt>
            <dd>Does both in a window, with buttons.</dd>
          </div>
        </dl>
      </section>
    </main>
  );
}
