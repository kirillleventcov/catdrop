/**
 * The honest version of what this protects against.
 *
 * It is on the page rather than buried in a README because the single most
 * likely misunderstanding -- that a one-time link stops working once used --
 * is wrong in the way that matters, and because a tool shaped like this
 * invites people to assume it hides their network identity. It does not.
 */
export function Trust() {
  return (
    <section className="terms trust" aria-labelledby="trust">
      <div className="terms-head">
        <h2 id="trust">What this protects, and what it does not</h2>
      </div>
      <dl>
        <div>
          <dt>What is in the files</dt>
          <dd>
            <strong>Protected.</strong> They are encrypted from one computer to the other. The relay
            in between passes on what it cannot read, and nothing is stored along the way.
          </dd>
        </div>
        <div>
          <dt>IP addresses</dt>
          <dd>
            <strong>Not hidden.</strong> The relay and the site serving this page see yours. Unless
            the sender chose a private transfer, their computer tells whoever connects its network
            addresses too. To hide who you are from a determined adversary, use OnionShare over Tor
            instead; this is the wrong tool.
          </dd>
        </div>
        <div>
          <dt>That a transfer happened</dt>
          <dd>
            <strong>Not hidden.</strong> Whoever runs the relay sees sizes and timing. There is no
            padding and no cover traffic.
          </dd>
        </div>
        <div>
          <dt>A link that was used</dt>
          <dd>
            <strong>Is not a revoked link.</strong> A link for a set number of people stops opening
            once that many have opened it; a link for anyone never does. Neither takes access away
            from someone who already opened it. The transfer ends when the sender's catdrop stops,
            and nothing else ends it.
          </dd>
        </div>
        <div>
          <dt>This page</dt>
          <dd>
            <strong>Is only as good as where it came from,</strong> which is {location.host}. Whoever
            runs that site decides what this page does. If you would not trust them with these files,
            open the invitation with the catdrop program.
          </dd>
        </div>
      </dl>
    </section>
  );
}
