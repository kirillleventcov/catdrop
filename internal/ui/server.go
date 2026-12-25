// Package ui is catdrop's desktop app: a small web server on the loopback
// interface that serves a page to the user's own browser, and runs every
// transfer the page asks for as a child process of catdrop itself.
//
// A child per transfer is not a convenience. Privacy modes are process-wide
// and cannot be undone, and an invitation is revoked only by its process
// exiting, so stopping a share here means closing its child's stdin, which
// makes it drain and exit, and killing it if it has not gone after a while.
//
// The server is reachable by anything on this machine that can open a
// socket, including every web page the user visits, so every request must
// carry a secret made for this run, name this server in its Host header (no
// DNS rebinding), and come from this server's own origin.
package ui

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/kirillleventcov/catdrop/internal/desktop"
	"github.com/kirillleventcov/catdrop/internal/engine"
)

// Options configures a Server.
type Options struct {
	// ConfigPath is the settings file the app edits and every child uses.
	ConfigPath string

	// Command builds a child's command; see ExecCommand.
	Command CommandFunc

	// Desktop shows dialogs, copies and reveals; nil is the real desktop.
	Desktop Desktop

	// NoDialogs makes the page ask for typed paths instead of showing the
	// system's file dialogs.
	NoDialogs bool

	// IdleExit is how long the server keeps running with no page connected
	// and no transfer running; 0 means until the context ends.
	IdleExit time.Duration

	// StopGrace is how long a child has to exit after being told to stop
	// before it is killed.
	StopGrace time.Duration

	// Listen is the loopback address to listen on; "" picks a free port.
	Listen string

	// IdentityPath is this machine's saved key, whose public half the page
	// shows; "" is the usual one.
	IdentityPath string

	// DefaultRegistries is the registries this build of catdrop uses when
	// none are saved, which the children use too.
	DefaultRegistries []string
}

// Desktop is the handful of things the app asks of the desktop it runs on.
type Desktop interface {
	ChooseFiles(ctx context.Context, title string) ([]string, error)
	ChooseFolder(ctx context.Context, title string) (string, error)
	Copy(ctx context.Context, text string) error
	Reveal(ctx context.Context, path string) error
}

type realDesktop struct{}

func (realDesktop) ChooseFiles(ctx context.Context, title string) ([]string, error) {
	return desktop.ChooseFiles(ctx, title)
}
func (realDesktop) ChooseFolder(ctx context.Context, title string) (string, error) {
	return desktop.ChooseFolder(ctx, title)
}
func (realDesktop) Copy(ctx context.Context, text string) error   { return desktop.Copy(ctx, text) }
func (realDesktop) Reveal(ctx context.Context, path string) error { return desktop.Reveal(ctx, path) }

// Server is the app's local server.
type Server struct {
	opts  Options
	ln    net.Listener
	port  int
	token string
	srv   *http.Server
	quit  chan struct{} // closed when the server starts shutting down

	mu        sync.Mutex
	transfers map[string]*Transfer
	order     []string // oldest first
	children  map[string]*child
	seq       uint64        // change counter
	changed   chan struct{} // closed and replaced on every change
	subs      int           // pages connected
	lastBusy  time.Time
	nextID    int
	closing   bool

	settingsMu sync.Mutex // serialises reading and writing the settings file

	wg sync.WaitGroup // child watchers
}

// New listens on a loopback port and returns a server ready to Run.
func New(o Options) (*Server, error) {
	if o.Command == nil {
		return nil, errors.New("ui: no command to run transfers with")
	}
	if o.Desktop == nil {
		o.Desktop = realDesktop{}
	}
	if o.StopGrace <= 0 {
		o.StopGrace = 15 * time.Second
	}
	if o.IdentityPath == "" {
		o.IdentityPath = engine.DefaultIdentityPath()
	}
	addr := o.Listen
	if addr == "" {
		addr = "127.0.0.1:0"
	}
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	if ip := net.ParseIP(host); ip == nil || !ip.IsLoopback() {
		return nil, fmt.Errorf("ui: %s is not a loopback address; the app serves this machine only", addr)
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, err
	}
	var secret [32]byte
	if _, err := rand.Read(secret[:]); err != nil {
		ln.Close()
		return nil, err
	}
	s := &Server{
		opts:      o,
		ln:        ln,
		port:      ln.Addr().(*net.TCPAddr).Port,
		token:     base64.RawURLEncoding.EncodeToString(secret[:]),
		quit:      make(chan struct{}),
		transfers: map[string]*Transfer{},
		children:  map[string]*child{},
		changed:   make(chan struct{}),
		lastBusy:  time.Now(),
	}
	s.srv = &http.Server{
		Handler:           s.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		// No write timeout: the event stream stays open as long as the page.
	}
	return s, nil
}

// URL is the address to open the app at. The secret is in the fragment,
// which a browser never sends to any server; the page moves it to its own
// storage and drops it from the address bar.
func (s *Server) URL() string {
	return fmt.Sprintf("http://127.0.0.1:%d/#k=%s", s.port, s.token)
}

// Run serves until ctx ends or, with IdleExit, until no page has been
// connected and no transfer running for that long. It then stops every child
// gracefully and returns.
func (s *Server) Run(ctx context.Context) error {
	errc := make(chan error, 1)
	go func() { errc <- s.srv.Serve(s.ln) }()

	var idle <-chan time.Time
	if s.opts.IdleExit > 0 {
		every := min(s.opts.IdleExit/4, 5*time.Second)
		t := time.NewTicker(max(every, 10*time.Millisecond))
		defer t.Stop()
		idle = t.C
	}
	var err error
loop:
	for {
		select {
		case <-ctx.Done():
			break loop
		case err = <-errc:
			break loop
		case <-idle:
			if s.idleFor() >= s.opts.IdleExit {
				break loop
			}
		}
	}
	s.shutdown()
	if errors.Is(err, http.ErrServerClosed) {
		err = nil
	}
	return err
}

// idleFor reports how long it has been since a page was connected or a
// transfer was running.
func (s *Server) idleFor() time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.subs > 0 || s.anyActiveLocked() {
		s.lastBusy = time.Now()
		return 0
	}
	return time.Since(s.lastBusy)
}

func (s *Server) anyActiveLocked() bool {
	if len(s.children) > 0 {
		return true
	}
	for _, t := range s.transfers {
		if t.Phase != PhaseEnded && t.Phase != PhaseDropBox {
			return true
		}
	}
	return false
}

// shutdown stops every child, waits for them up to the grace period, and
// closes the server.
func (s *Server) shutdown() {
	s.mu.Lock()
	if s.closing {
		s.mu.Unlock()
		return
	}
	s.closing = true
	close(s.quit)
	var kids []*child
	for id, c := range s.children {
		if t := s.transfers[id]; t != nil {
			t.stopRequested = true
			t.Stopping = true
		}
		c.closeInput()
		kids = append(kids, c)
	}
	s.mu.Unlock()

	deadline := time.After(s.opts.StopGrace)
	for _, c := range kids {
		select {
		case <-c.done:
		case <-deadline:
			for _, k := range kids {
				k.kill()
			}
		}
	}
	s.wg.Wait()

	sctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	s.srv.Shutdown(sctx)
}

// touch records a change to t and wakes every page. The caller holds s.mu.
func (s *Server) touch(t *Transfer) {
	s.seq++
	if t != nil {
		t.rev = s.seq
	}
	close(s.changed)
	s.changed = make(chan struct{})
}

// add registers a new transfer. The caller holds s.mu.
func (s *Server) add(t *Transfer) {
	s.nextID++
	t.ID = strconv.Itoa(s.nextID)
	t.Created = nowMillis()
	s.transfers[t.ID] = t
	s.order = append(s.order, t.ID)
	s.touch(t)
}

// remove forgets a finished transfer. The caller holds s.mu.
func (s *Server) remove(id string) {
	delete(s.transfers, id)
	for i, o := range s.order {
		if o == id {
			s.order = append(s.order[:i], s.order[i+1:]...)
			break
		}
	}
	s.touch(nil)
}

// Handler returns the server's HTTP handler.
func (s *Server) Handler() http.Handler {
	api := http.NewServeMux()
	api.HandleFunc("GET /api/events", s.handleEvents)
	api.HandleFunc("GET /api/state", s.handleState)
	api.HandleFunc("POST /api/send", s.handleSend)
	api.HandleFunc("POST /api/inbox", s.handleInbox)
	api.HandleFunc("POST /api/open", s.handleOpen)
	api.HandleFunc("POST /api/transfers/{id}/accept", s.handleAccept)
	api.HandleFunc("POST /api/transfers/{id}/upload", s.handleUpload)
	api.HandleFunc("POST /api/transfers/{id}/stop", s.handleStop)
	api.HandleFunc("POST /api/transfers/{id}/retry", s.handleRetry)
	api.HandleFunc("POST /api/transfers/{id}/dismiss", s.handleDismiss)
	api.HandleFunc("POST /api/transfers/{id}/copy", s.handleCopy)
	api.HandleFunc("POST /api/transfers/{id}/reveal", s.handleReveal)
	api.HandleFunc("GET /api/transfers/{id}/qr", s.handleQR)
	api.HandleFunc("POST /api/dialog", s.handleDialog)
	api.HandleFunc("POST /api/stat", s.handleStat)
	api.HandleFunc("GET /api/settings", s.handleGetSettings)
	api.HandleFunc("POST /api/settings", s.handleSetSettings)
	api.HandleFunc("POST /api/registries", s.handleAddRegistry)
	api.HandleFunc("POST /api/registries/remove", s.handleRemoveRegistry)
	api.HandleFunc("GET /api/nodes", s.handleNodes)
	api.HandleFunc("GET /api/key", s.handleKey)

	static := staticHandler()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", contentSecurityPolicy)
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Cross-Origin-Opener-Policy", "same-origin")
		h.Set("Cross-Origin-Resource-Policy", "same-origin")
		h.Set("Permissions-Policy", "camera=(), microphone=(), geolocation=(), clipboard-write=(self)")

		if !s.hostAllowed(r.Host) {
			http.Error(w, "wrong host", http.StatusMisdirectedRequest)
			return
		}
		if strings.HasPrefix(r.URL.Path, "/api/") {
			if !s.sameOrigin(r) {
				writeError(w, http.StatusForbidden, "requests from other sites are refused")
				return
			}
			if !s.authorized(r) {
				writeError(w, http.StatusUnauthorized, "this page is not from the running catdrop; open the address it printed")
				return
			}
			h.Set("Cache-Control", "no-store")
			if r.Method == http.MethodPost {
				if !isJSON(r.Header.Get("Content-Type")) {
					writeError(w, http.StatusUnsupportedMediaType, "requests must be JSON")
					return
				}
				r.Body = http.MaxBytesReader(w, r.Body, maxBody)
			}
			api.ServeHTTP(w, r)
			return
		}
		static.ServeHTTP(w, r)
	})
}

// contentSecurityPolicy allows nothing but this server's own files: no inline
// script, no third-party request of any kind, no framing.
const contentSecurityPolicy = "default-src 'self'; script-src 'self'; style-src 'self'; img-src 'self'; " +
	"font-src 'self'; connect-src 'self'; object-src 'none'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'"

// maxBody bounds a request body. The largest is a list of paths.
const maxBody = 256 << 10

// hostAllowed is the defence against DNS rebinding: a page on another name
// that resolves to 127.0.0.1 still says its own name in Host.
func (s *Server) hostAllowed(host string) bool {
	p := strconv.Itoa(s.port)
	return host == "127.0.0.1:"+p || host == "localhost:"+p
}

// sameOrigin refuses a request a browser made on behalf of another site.
// Browsers send Origin with every POST and Sec-Fetch-Site with every request;
// a program on this machine sends neither, and is held to the token alone.
func (s *Server) sameOrigin(r *http.Request) bool {
	if o := r.Header.Get("Origin"); o != "" {
		p := strconv.Itoa(s.port)
		if o != "http://127.0.0.1:"+p && o != "http://localhost:"+p {
			return false
		}
	}
	switch r.Header.Get("Sec-Fetch-Site") {
	case "", "same-origin", "none":
		return true
	}
	return false
}

// authorized checks the secret made for this run. It travels in a header,
// never a cookie, so a browser never attaches it on another site's behalf.
func (s *Server) authorized(r *http.Request) bool {
	got := r.Header.Get("X-Catdrop-Token")
	return got != "" && subtle.ConstantTimeCompare([]byte(got), []byte(s.token)) == 1
}

func isJSON(ct string) bool {
	ct, _, _ = strings.Cut(ct, ";")
	return strings.EqualFold(strings.TrimSpace(ct), "application/json")
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": sentence(msg)})
}

// sentence makes msg read as a sentence on the page: a capital first, a full
// stop last. The lower layers write for a terminal, in lower case.
func sentence(msg string) string {
	msg = strings.TrimSpace(msg)
	if msg == "" {
		return msg
	}
	r, n := utf8.DecodeRuneInString(msg)
	msg = string(unicode.ToUpper(r)) + msg[n:]
	if !strings.ContainsAny(msg[len(msg)-1:], ".?!") {
		msg += "."
	}
	return msg
}

// readJSON decodes a request body into v, answering the request itself and
// returning false if it cannot.
func readJSON(w http.ResponseWriter, r *http.Request, v any) bool {
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			writeError(w, http.StatusRequestEntityTooLarge, "the request is too large")
			return false
		}
		if errors.Is(err, io.EOF) {
			writeError(w, http.StatusBadRequest, "the request is empty")
			return false
		}
		writeError(w, http.StatusBadRequest, "the request is not valid JSON: "+err.Error())
		return false
	}
	return true
}
