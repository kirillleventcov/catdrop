-- catdrop broker schema.
--
-- The invites table holds everything the broker knows about an invitation,
-- and that is deliberately almost nothing: an opaque id, a blob it cannot
-- decrypt, an expiry, a use counter, and a hash of the token that authorises
-- cancellation. No sender address, no recipient address, no user agent, no
-- referrer, no timestamps beyond the expiry.

CREATE TABLE IF NOT EXISTS invites (
  id            TEXT PRIMARY KEY,
  ciphertext    BLOB NOT NULL,
  expires_at    INTEGER NOT NULL, -- unix seconds
  uses_remaining INTEGER NOT NULL,
  delete_hash   TEXT NOT NULL     -- SHA-256 of the delete token, hex
);

CREATE INDEX IF NOT EXISTS invites_expires_at ON invites(expires_at);

-- Rate limiting counters.
--
-- The key is an HMAC of the client address under a server-side salt, bucketed
-- into a short window. That is enough to count repeat requests from one
-- source without the broker holding an address it could ever hand over: the
-- rows are unlinkable to an IP without the salt, and they expire in minutes.
CREATE TABLE IF NOT EXISTS ratelimit (
  key        TEXT PRIMARY KEY,
  count      INTEGER NOT NULL,
  expires_at INTEGER NOT NULL
);

CREATE INDEX IF NOT EXISTS ratelimit_expires_at ON ratelimit(expires_at);
