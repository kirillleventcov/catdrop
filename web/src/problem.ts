/**
 * What can go wrong, in the words the person reading the page needs: what
 * happened, and what they can do about it.
 */
export class Problem extends Error {
  constructor(
    readonly title: string,
    message: string,
    /** Whether trying again, from this page, could work. */
    readonly retry: boolean,
  ) {
    super(message);
    this.name = "Problem";
  }
}

/**
 * ConnectionLost is a stream that ended or went quiet before its time. The
 * transfer picks up again on a new one, so it is not a Problem until several
 * of those have failed.
 */
export class ConnectionLost extends Error {
  constructor(
    message = "the connection to the sender was lost",
    /** The sender closed it, so they are there, and stopping. */
    readonly closed = false,
  ) {
    super(message);
    this.name = "ConnectionLost";
  }
}

/** Refused is the other side saying no, in its own words. */
export class Refused extends Error {
  constructor(readonly reason: string) {
    super(`refused: ${reason}`);
    this.name = "Refused";
  }
}

/** SaveFailed is this computer failing to keep what arrived. */
export class SaveFailed extends Error {
  constructor(
    readonly file: string,
    readonly why: unknown,
  ) {
    super(`could not save ${file}`);
    this.name = "SaveFailed";
  }
}

/** codeOf reads the code the wasm client and Node-style errors carry. */
export function codeOf(e: unknown): string {
  const c = (e as { code?: unknown } | null)?.code;
  return typeof c === "string" ? c : "";
}

function nameOf(e: unknown): string {
  return e instanceof Error || e instanceof DOMException ? e.name : "";
}

/** isCancelled reports whether e is somebody closing a file dialog. */
export function isCancelled(e: unknown): boolean {
  return nameOf(e) === "AbortError";
}

/**
 * explain turns whatever was thrown into a Problem.
 *
 * Its last case is a bug or a protocol error, which nobody can act on, so it
 * keeps the original text for whoever is asked about it.
 */
export function explain(e: unknown): Problem {
  if (e instanceof Problem) return e;

  if (e instanceof Refused) return refusal(e.reason);

  if (e instanceof SaveFailed) {
    switch (nameOf(e.why)) {
      case "QuotaExceededError":
        return new Problem(
          "There is not enough room",
          `“${e.file}” does not fit on this device. Make some room, then continue; what has arrived is kept.`,
          true,
        );
      case "NotAllowedError":
      case "SecurityError":
        return new Problem(
          "The browser was not allowed to save",
          `It may not write “${e.file}” there. Continue to try again, or open the invitation again and choose another folder.`,
          true,
        );
      case "NotFoundError":
        return new Problem(
          "The folder is gone",
          `“${e.file}” could not be saved, because the folder you chose was moved or deleted. Put it back, then continue.`,
          true,
        );
    }
    return new Problem("A file could not be saved", `“${e.file}”: ${textOf(e.why)}`, true);
  }

  switch (codeOf(e)) {
    case "unreachable":
      return offline() ?? new Problem(
        "The sender is not answering",
        "catdrop has to be running on their computer for as long as this takes. It may have been stopped, " +
          "their computer may be asleep or offline, or the invitation may already belong to somebody else.",
        true,
      );
    case "invitation":
      return new Problem(
        "This invitation is damaged",
        "It could be read, but it does not say how to reach the sender. Ask them for a new one.",
        false,
      );
  }

  if (e instanceof ConnectionLost && e.closed) {
    return new Problem(
      "The sender has stopped",
      "Their catdrop closed the connection, and does not answer any more. Ask them to share it again and to send you the new invitation.",
      true,
    );
  }
  if (e instanceof ConnectionLost) {
    return offline() ?? new Problem(
      "The connection was lost",
      "The sender stopped answering. If catdrop is still running on their computer, you can continue from where this stopped.",
      true,
    );
  }

  return new Problem("Something went wrong", textOf(e), true);
}

function refusal(reason: string): Problem {
  switch (reason) {
    case "unauthorized":
      return new Problem(
        "This invitation is taken",
        "The sender turned this browser away: the invitation already belongs to as many people as it was made for. Ask the sender for a new one.",
        false,
      );
    case "file unavailable":
    case "file changed while being sent":
      return new Problem(
        "The file changed on the sender's computer",
        "It was changed, moved or deleted after it was offered, so what arrives could no longer be checked. Ask the sender to send it again.",
        true,
      );
    case "write failed":
    case "cannot write here":
      return new Problem(
        "They could not save it",
        "The other computer could not write the file. Its disk may be full. Ask them to have a look, then continue.",
        true,
      );
    case "unacceptable filename":
      return new Problem(
        "They cannot save a file by that name",
        "The other computer refused the file's name. Rename it, then open the invitation again.",
        false,
      );
  }
  return new Problem("The sender said no", `Their catdrop answered: ${reason}.`, true);
}

function offline(): Problem | null {
  if (typeof navigator === "undefined" || navigator.onLine !== false) return null;
  return new Problem("You are offline", "This device has no internet connection. Reconnect it, then continue.", true);
}

function textOf(e: unknown): string {
  const s = e instanceof Error ? e.message : String(e);
  return s.replace(/[.\s]*$/, "") + ".";
}
