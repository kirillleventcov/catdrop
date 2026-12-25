package node

import (
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// webApp serves the built browser client from a directory, as the Worker in
// web/worker/src/index.ts does from its static assets and R2.
//
// It serves regular files only, through an os.Root, so neither a ".." nor a
// symlink can reach outside the directory, and it never lists a directory.
type webApp struct {
	root *os.Root
}

// wasmCache is how long a browser may cache main.wasm, as the Worker sets
// it. The page asks for it as /main.wasm?v=<hash>, so a new build has a new
// address, and what is at the old one never changes. Asked for without, it
// is checked again every time: a browser that kept it for a year would run an
// old client under a new page.
const (
	wasmCache   = "public, max-age=31536000, immutable"
	wasmNoCache = "public, no-cache"
)

// webWriteTimeout bounds writing one static file. The server's own write
// timeout is short, for the relay's sake; main.wasm is 25 MiB uncompressed
// and a browser on a slow link needs minutes for it.
const webWriteTimeout = 30 * time.Minute

// invitePath is an invitation link's path, /i/<id>. The id means something
// only to the page, so the page itself is served there.
var invitePath = regexp.MustCompile(`^/i/[A-Za-z0-9_-]{1,64}$`)

// hiddenFiles are build products the Worker never uploads as assets (see
// web/public/.assetsignore): the wasm variants, which only the negotiated
// /main.wasm serves, and the source map, which nobody should download.
var hiddenFiles = map[string]bool{
	"main.wasm":     true,
	"main.wasm.gz":  true,
	"main.wasm.zst": true,
	"main.js.map":   true,
}

func newWebApp(dir string) (*webApp, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, fmt.Errorf("node: the web directory: %w", err)
	}
	fi, err := root.Stat("index.html")
	if err != nil || !fi.Mode().IsRegular() {
		root.Close()
		return nil, fmt.Errorf("node: %s has no index.html; build the web app into it first (cd web && bun run build)", dir)
	}
	return &webApp{root: root}, nil
}

func (a *webApp) Close() error { return a.root.Close() }

// hasWasm reports whether any variant of main.wasm is there to serve.
func (a *webApp) hasWasm() bool {
	for _, n := range []string{"main.wasm", "main.wasm.zst", "main.wasm.gz"} {
		if fi, err := a.root.Stat(n); err == nil && fi.Mode().IsRegular() {
			return true
		}
	}
	return false
}

func (a *webApp) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		securityHeaders(w.Header())
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	p := r.URL.Path
	switch {
	case p == "/main.wasm":
		a.serveWasm(w, r)
	case p == "/" || invitePath.MatchString(p):
		a.serveFile(w, r, "index.html")
	default:
		name := strings.TrimPrefix(p, "/")
		if !servable(name) {
			notFound(w, r)
			return
		}
		a.serveFile(w, r, name)
	}
}

// servable reports whether name may be served: no dot-files or dot-dirs (so
// no "..", and nothing like .assetsignore), no empty segment (so no trailing
// slash and no directory), and no build product the Worker keeps back.
func servable(name string) bool {
	if name == "" || strings.ContainsAny(name, "\\\x00") || hiddenFiles[name] {
		return false
	}
	for _, seg := range strings.Split(name, "/") {
		if seg == "" || strings.HasPrefix(seg, ".") {
			return false
		}
	}
	return true
}

func (a *webApp) open(name string) (*os.File, fs.FileInfo, error) {
	f, err := a.root.Open(name)
	if err != nil {
		return nil, nil, err
	}
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() {
		f.Close()
		return nil, nil, fs.ErrNotExist
	}
	return f, fi, nil
}

func (a *webApp) serveFile(w http.ResponseWriter, r *http.Request, name string) {
	f, fi, err := a.open(name)
	if err != nil {
		notFound(w, r)
		return
	}
	defer f.Close()
	h := w.Header()
	securityHeaders(h)
	// main.js and the rest are not content-hashed, so a browser must
	// revalidate them; Last-Modified makes that cheap.
	h.Set("Cache-Control", "no-cache")
	http.NewResponseController(w).SetWriteDeadline(time.Now().Add(webWriteTimeout))
	http.ServeContent(w, r, name, fi.ModTime(), f)
}

// serveWasm serves the best encoding of main.wasm the client accepts, from
// precompressed files beside it. The page cannot decompress the binary
// itself, since WebAssembly.instantiateStreaming needs the browser to, so
// this is the difference between a 5 MiB and a 25 MiB first load.
func (a *webApp) serveWasm(w http.ResponseWriter, r *http.Request) {
	accept := r.Header.Get("Accept-Encoding")
	type variant struct{ file, encoding string }
	var candidates []variant
	if acceptsEncoding(accept, "zstd") {
		candidates = append(candidates, variant{"main.wasm.zst", "zstd"})
	}
	if acceptsEncoding(accept, "gzip") {
		candidates = append(candidates, variant{"main.wasm.gz", "gzip"})
	}
	candidates = append(candidates, variant{"main.wasm", ""})

	for _, c := range candidates {
		f, fi, err := a.open(c.file)
		if err != nil {
			continue
		}
		defer f.Close()
		h := w.Header()
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("X-Content-Type-Options", "nosniff")
		// Set explicitly rather than sniffed: the file's name ends in .zst
		// or .gz, which would produce the wrong type.
		h.Set("Content-Type", "application/wasm")
		if r.URL.Query().Get("v") != "" {
			h.Set("Cache-Control", wasmCache)
		} else {
			h.Set("Cache-Control", wasmNoCache)
		}
		h.Set("Vary", "Accept-Encoding")
		if c.encoding != "" {
			h.Set("Content-Encoding", c.encoding)
		}
		h.Set("ETag", fmt.Sprintf(`"%s-%x-%x"`, strings.TrimPrefix(c.file, "main."), fi.Size(), fi.ModTime().UnixNano()))
		http.NewResponseController(w).SetWriteDeadline(time.Now().Add(webWriteTimeout))
		// The bytes go out as stored: net/http does not compress, so the
		// Content-Encoding above describes them exactly.
		http.ServeContent(w, r, c.file, fi.ModTime(), f)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	http.Error(w, "main.wasm is not in the web directory; build the web app into it (cd web && bun run build)", http.StatusServiceUnavailable)
}

// acceptsEncoding reports whether an Accept-Encoding header names coding.
// The Worker checks for the substring; this also honours "q=0", which says
// the coding is not acceptable.
func acceptsEncoding(header, coding string) bool {
	for _, part := range strings.Split(header, ",") {
		name, params, _ := strings.Cut(part, ";")
		if !strings.EqualFold(strings.TrimSpace(name), coding) {
			continue
		}
		for _, p := range strings.Split(params, ";") {
			k, v, ok := strings.Cut(strings.TrimSpace(p), "=")
			if ok && strings.EqualFold(strings.TrimSpace(k), "q") {
				if q, err := strconv.ParseFloat(strings.TrimSpace(v), 64); err == nil && q == 0 {
					return false
				}
			}
		}
		return true
	}
	return false
}

// securityHeaders sets the headers the app depends on, exactly as the
// Worker's withSecurityHeaders does.
//
// The referrer policy is the load-bearing one: an invitation id sits in the
// URL path, so any outbound request that carried a referrer would hand it to
// a third party.
func securityHeaders(h http.Header) {
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("X-Frame-Options", "DENY")
	h.Set("Content-Security-Policy", strings.Join([]string{
		"default-src 'self'",
		// WebAssembly needs wasm-unsafe-eval; the Go runtime will not
		// start without it.
		"script-src 'self' 'wasm-unsafe-eval'",
		"style-src 'self'",
		// The relay is reached over WebSockets, and the broker over HTTPS.
		"connect-src 'self' https: wss:",
		"img-src 'self' data:",
		"object-src 'none'",
		"base-uri 'none'",
		"frame-ancestors 'none'",
	}, "; "))
}

func notFound(w http.ResponseWriter, r *http.Request) {
	securityHeaders(w.Header())
	http.NotFound(w, r)
}
