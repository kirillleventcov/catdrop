/**
 * Turning a sender-supplied file name into a safe place to write, mirroring
 * dropfs.SafePath in Go.
 *
 * A manifest name is chosen by the sender, who is only as trusted as whoever
 * holds the invitation. Since directories can be sent, a name may be a path
 * such as "photos/2024/a.jpg", and that path decides which folders the page
 * creates inside the one the user chose. It never reaches the file system
 * unchecked. The rules are the Go ones exactly, checked against the same
 * vectors (testdata/path-vectors.json), so a file lands under the same name
 * whichever client receives it.
 */

/** MAX_NAME_LEN caps one component, in UTF-8 bytes. */
export const MAX_NAME_LEN = 255;
/** MAX_PATH_LEN and MAX_PATH_DEPTH cap a whole path. */
export const MAX_PATH_LEN = 4096;
export const MAX_PATH_DEPTH = 64;

const utf8Length = (s: string) => new TextEncoder().encode(s).length;

/**
 * safePath returns name as a safe, slash-separated relative path, or throws
 * an Error saying why it cannot be written.
 *
 * Both separators split components, leading slashes and "." or empty
 * components vanish, and a ".." component is refused outright rather than
 * stripped: a sender naming one is broken or probing.
 */
export function safePath(name: string): string {
  if (name === "") throw new Error("The sender offered a file with no name.");
  if (/\p{Cs}/u.test(name)) {
    throw new Error(`The sender offered a file whose name is not valid text: "${name}".`);
  }
  if (utf8Length(name) > MAX_PATH_LEN) {
    throw new Error(`The sender offered a file whose path is over ${MAX_PATH_LEN} bytes long.`);
  }
  const parts: string[] = [];
  for (const c of name.replace(/\\/g, "/").split("/")) {
    if (c === "" || c === ".") continue;
    if (c === "..") {
      throw new Error(
        `The sender offered "${name}", which would land outside the folder you chose. ` +
          `Nothing was saved.`,
      );
    }
    if (parts.length === MAX_PATH_DEPTH) {
      throw new Error(`The sender offered "${name}", which is more than ${MAX_PATH_DEPTH} folders deep.`);
    }
    parts.push(safeComponent(c, name));
  }
  if (parts.length === 0) throw new Error(`The sender offered "${name}", which names no file.`);
  const out = parts.join("/");
  if (utf8Length(out) > MAX_PATH_LEN) {
    throw new Error(`The sender offered a file whose path is over ${MAX_PATH_LEN} bytes long.`);
  }
  return out;
}

/**
 * safeComponent applies the per-component rules to one component, which
 * contains no separator. The Windows rules apply everywhere, because the
 * folder chosen may be on a share or a stick that a Windows machine reads.
 */
function safeComponent(c: string, whole: string): string {
  // Bidirectional controls reorder what follows them, so "photo‮gpj.exe"
  // displays as "photoexe.jpg". Dropping them changes only how it renders.
  c = c.replace(/\p{Bidi_Control}/gu, "");
  if (/\p{Cc}/u.test(c)) {
    throw new Error(`The sender offered "${whole}", whose name contains a control character.`);
  }
  // Reserved by Windows; ':' would name an NTFS stream instead of a file.
  c = c.replace(/[<>:"|?*]/g, "_");
  // Windows drops trailing dots and spaces, so ".. " is ".." there.
  c = c.replace(/[. ]+$/, "");
  if (c === "") throw new Error(`The sender offered "${whole}", which has a part that names nothing.`);
  if (c.startsWith(".") || isReservedDevice(c)) {
    // Hidden files are a surprise in a download folder; a device name opens
    // the device on Windows instead of creating a file.
    c = "_" + c;
  }
  if (utf8Length(c) > MAX_NAME_LEN) {
    throw new Error(`The sender offered "${whole}", which has a name over ${MAX_NAME_LEN} bytes long.`);
  }
  return c;
}

const DEVICES = new Set(["CON", "PRN", "AUX", "NUL", "CONIN$", "CONOUT$"]);

/** isReservedDevice reports whether Windows reads a name as a device. */
function isReservedDevice(c: string): boolean {
  const dot = c.indexOf(".");
  const stem = (dot < 0 ? c : c.slice(0, dot)).replace(/ +$/, "").toUpperCase();
  return DEVICES.has(stem) || /^(COM|LPT)[1-9¹²³]$/u.test(stem);
}

/** isNested reports whether a safe path has a folder in it. */
export function isNested(path: string): boolean {
  return path.includes("/");
}

/** baseName returns the last component of a safe path. */
export function baseName(path: string): string {
  return path.slice(path.lastIndexOf("/") + 1);
}
