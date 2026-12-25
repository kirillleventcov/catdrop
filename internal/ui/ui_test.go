package ui

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/kirillleventcov/catdrop/internal/engine"
	"github.com/kirillleventcov/catdrop/internal/registry"
)

type testServer struct {
	*Server
	t      *testing.T
	base   string
	record string
	done   chan error
	cancel context.CancelFunc
}

func startServer(t *testing.T, mode string, tweak ...func(*Options)) *testServer {
	t.Helper()
	cmd, record := fakeCommand(t, mode)
	o := Options{
		ConfigPath: filepath.Join(t.TempDir(), "config.json"),
		Command:    cmd,
		Desktop:    fakeDesktop{},
		StopGrace:  time.Second,
	}
	for _, f := range tweak {
		f(&o)
	}
	s, err := New(o)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	ts := &testServer{Server: s, t: t, base: "http://127.0.0.1:" + strconv.Itoa(s.port), record: record, done: make(chan error, 1), cancel: cancel}
	go func() { ts.done <- s.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-ts.done:
		case <-time.After(10 * time.Second):
			t.Error("the server did not stop")
		}
	})
	return ts
}

type fakeDesktop struct{}

func (fakeDesktop) ChooseFiles(context.Context, string) ([]string, error) { return nil, nil }
func (fakeDesktop) ChooseFolder(context.Context, string) (string, error)  { return "", nil }
func (fakeDesktop) Copy(context.Context, string) error                    { return nil }
func (fakeDesktop) Reveal(context.Context, string) error                  { return nil }

// request sends a request the way the page does, then lets edit change it.
func (ts *testServer) request(method, path string, body any, edit ...func(*http.Request)) *http.Response {
	ts.t.Helper()
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, ts.base+path, rd)
	req.Header.Set("X-Catdrop-Token", ts.token)
	req.Header.Set("Origin", ts.base)
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for _, f := range edit {
		f(req)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		ts.t.Fatal(err)
	}
	return res
}

func (ts *testServer) post(path string, body any) map[string]any {
	ts.t.Helper()
	if body == nil {
		body = struct{}{} // as the page sends
	}
	res := ts.request("POST", path, body)
	defer res.Body.Close()
	var out map[string]any
	json.NewDecoder(res.Body).Decode(&out)
	if res.StatusCode != http.StatusOK {
		ts.t.Fatalf("POST %s: %d %v", path, res.StatusCode, out)
	}
	return out
}

func (ts *testServer) state() []Transfer {
	ts.t.Helper()
	res := ts.request("GET", "/api/state", nil)
	defer res.Body.Close()
	var snap struct{ Transfers []Transfer }
	if err := json.NewDecoder(res.Body).Decode(&snap); err != nil {
		ts.t.Fatal(err)
	}
	return snap.Transfers
}

// waitFor polls the state until ok says the transfer id is as wanted.
func (ts *testServer) waitFor(id string, what string, ok func(Transfer) bool) Transfer {
	ts.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	var last Transfer
	for time.Now().Before(deadline) {
		for _, t := range ts.state() {
			if t.ID == id {
				last = t
				if ok(t) {
					return t
				}
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	ts.t.Fatalf("transfer %s never became %s; last %+v", id, what, last)
	return last
}

func phaseIs(p string) func(Transfer) bool { return func(t Transfer) bool { return t.Phase == p } }

func tempFile(t *testing.T) string {
	p := filepath.Join(t.TempDir(), "a.txt")
	os.WriteFile(p, []byte("hello"), 0o600)
	return p
}

// ------------------------------------------------------------- security

func TestStaticPageHeaders(t *testing.T) {
	ts := startServer(t, "normal")
	res := ts.request("GET", "/", nil, func(r *http.Request) { r.Header.Del("X-Catdrop-Token") })
	body, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != 200 || !strings.Contains(string(body), "/js/main.js") {
		t.Fatalf("GET / = %d", res.StatusCode)
	}
	h := res.Header
	csp := h.Get("Content-Security-Policy")
	for _, want := range []string{"default-src 'self'", "script-src 'self'", "frame-ancestors 'none'", "object-src 'none'"} {
		if !strings.Contains(csp, want) {
			t.Errorf("CSP %q lacks %q", csp, want)
		}
	}
	if strings.Contains(csp, "unsafe-inline") || strings.Contains(csp, "unsafe-eval") {
		t.Errorf("CSP allows inline code: %q", csp)
	}
	if h.Get("X-Content-Type-Options") != "nosniff" || h.Get("Referrer-Policy") != "no-referrer" {
		t.Errorf("missing nosniff or no-referrer: %v", h)
	}
	if h.Get("Access-Control-Allow-Origin") != "" {
		t.Error("a CORS header was sent")
	}
	if strings.Contains(string(body), "<script>") || strings.Contains(string(body), "style=") {
		t.Error("the page has inline script or style")
	}

	for path, ctype := range map[string]string{"/js/main.js": "text/javascript", "/app.css": "text/css", "/fonts/MartianMono.ttf": "font/ttf"} {
		res := ts.request("GET", path, nil)
		res.Body.Close()
		if res.StatusCode != 200 || !strings.HasPrefix(res.Header.Get("Content-Type"), ctype) {
			t.Errorf("%s: %d %s", path, res.StatusCode, res.Header.Get("Content-Type"))
		}
	}
	res = ts.request("GET", "/nope.js", nil)
	res.Body.Close()
	if res.StatusCode != 404 {
		t.Errorf("a missing file is %d, want 404", res.StatusCode)
	}
}

func TestTokenRequired(t *testing.T) {
	ts := startServer(t, "normal")
	for name, edit := range map[string]func(*http.Request){
		"none":  func(r *http.Request) { r.Header.Del("X-Catdrop-Token") },
		"wrong": func(r *http.Request) { r.Header.Set("X-Catdrop-Token", ts.token[:len(ts.token)-1]+"x") },
		// A cookie or the query string is never accepted in its place.
		"query": func(r *http.Request) { r.Header.Del("X-Catdrop-Token"); r.URL.RawQuery = "k=" + ts.token },
		"cookie": func(r *http.Request) {
			r.Header.Del("X-Catdrop-Token")
			r.AddCookie(&http.Cookie{Name: "k", Value: ts.token})
		},
	} {
		for _, path := range []string{"/api/state", "/api/events", "/api/settings"} {
			res := ts.request("GET", path, nil, edit)
			res.Body.Close()
			if res.StatusCode != http.StatusUnauthorized {
				t.Errorf("%s token, GET %s = %d, want 401", name, path, res.StatusCode)
			}
		}
		res := ts.request("POST", "/api/send", sendRequest{Paths: []string{tempFile(t)}}, edit)
		res.Body.Close()
		if res.StatusCode != http.StatusUnauthorized {
			t.Errorf("%s token, POST /api/send = %d, want 401", name, res.StatusCode)
		}
	}
	if n := len(ts.state()); n != 0 {
		t.Fatalf("%d transfers started without the token", n)
	}
	res := ts.request("GET", "/api/state", nil)
	res.Body.Close()
	if res.StatusCode != 200 {
		t.Fatalf("with the token: %d", res.StatusCode)
	}
}

func TestHostChecked(t *testing.T) {
	ts := startServer(t, "normal")
	port := strconv.Itoa(ts.port)
	for _, host := range []string{"evil.example:" + port, "127.0.0.1:1", "127.0.0.1", "localhost.evil.example:" + port, "[::1]:" + port} {
		for _, path := range []string{"/", "/api/state"} {
			res := ts.request("GET", path, nil, func(r *http.Request) { r.Host = host })
			res.Body.Close()
			if res.StatusCode != http.StatusMisdirectedRequest {
				t.Errorf("Host %q, GET %s = %d, want 421", host, path, res.StatusCode)
			}
		}
	}
	res := ts.request("GET", "/api/state", nil, func(r *http.Request) { r.Host = "localhost:" + port })
	res.Body.Close()
	if res.StatusCode != 200 {
		t.Errorf("Host localhost = %d", res.StatusCode)
	}
}

func TestCrossOriginRefused(t *testing.T) {
	ts := startServer(t, "normal")
	for name, edit := range map[string]func(*http.Request){
		"origin":      func(r *http.Request) { r.Header.Set("Origin", "https://evil.example") },
		"other port":  func(r *http.Request) { r.Header.Set("Origin", "http://127.0.0.1:1") },
		"null origin": func(r *http.Request) { r.Header.Set("Origin", "null") },
		"cross-site":  func(r *http.Request) { r.Header.Del("Origin"); r.Header.Set("Sec-Fetch-Site", "cross-site") },
		"same-site":   func(r *http.Request) { r.Header.Set("Sec-Fetch-Site", "same-site") },
	} {
		res := ts.request("POST", "/api/send", sendRequest{Paths: []string{tempFile(t)}}, edit)
		res.Body.Close()
		if res.StatusCode != http.StatusForbidden {
			t.Errorf("%s: %d, want 403", name, res.StatusCode)
		}
	}
	// A form-encoded body, what a cross-site form could send, is refused
	// even with the token.
	res := ts.request("POST", "/api/send", nil, func(r *http.Request) {
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		r.Body = io.NopCloser(strings.NewReader("paths=/etc/passwd"))
	})
	res.Body.Close()
	if res.StatusCode != http.StatusUnsupportedMediaType {
		t.Errorf("form post: %d, want 415", res.StatusCode)
	}
	// A preflight gets no CORS approval.
	res = ts.request("OPTIONS", "/api/send", nil, func(r *http.Request) {
		r.Header.Set("Origin", "https://evil.example")
		r.Header.Set("Access-Control-Request-Method", "POST")
	})
	res.Body.Close()
	if res.Header.Get("Access-Control-Allow-Origin") != "" || res.Header.Get("Access-Control-Allow-Headers") != "" {
		t.Error("a preflight was answered with CORS headers")
	}
	if n := len(ts.state()); n != 0 {
		t.Fatalf("%d transfers started cross-origin", n)
	}
}

func TestBodyBounded(t *testing.T) {
	ts := startServer(t, "normal")
	big := strings.Repeat("a", maxBody+10)
	res := ts.request("POST", "/api/stat", map[string]any{"paths": []string{big}})
	res.Body.Close()
	if res.StatusCode != http.StatusRequestEntityTooLarge {
		t.Errorf("oversized body: %d, want 413", res.StatusCode)
	}
	res = ts.request("POST", "/api/stat", map[string]any{"paths": []string{"/"}, "extra": 1})
	res.Body.Close()
	if res.StatusCode != http.StatusBadRequest {
		t.Errorf("unknown field: %d, want 400", res.StatusCode)
	}
}

func TestListensOnLoopbackOnly(t *testing.T) {
	cmd, _ := fakeCommand(t, "normal")
	if _, err := New(Options{Command: cmd, Listen: "0.0.0.0:0"}); err == nil {
		t.Fatal("listening on every interface was allowed")
	}
}

// ------------------------------------------------------------- state

func TestApplySendStream(t *testing.T) {
	stream := `{"event":"hashing","file":"album/2024/a.jpg","done":70000,"total":70000}
{"event":"offer","mode":"send","files":[{"name":"album/2024/a.jpg","size":70000},{"name":"album/readme.txt","size":6}],"total_size":70006}
{"event":"log","level":"info","message":"relaying through 127.0.0.1"}
{"event":"log","level":"warn","message":"something to see"}
{"event":"network","relay":["127.0.0.1"]}
{"event":"invitation","mode":"send","invitation":"catdrop1_eyJ2Ijox","kind":"direct","expires_at":1797436302,"recipients":2}
{"event":"peer","peer":"532f46","state":"connected"}
{"event":"progress","done":35000,"total":70006,"peer":"532f46"}
{"event":"progress","done":70006,"total":70006,"peer":"532f46"}
{"event":"peer","peer":"532f46","state":"done","peers_done":1}
{"event":"peer","peer":"532f46","state":"gone"}
{"event":"peer","peer":"77aa01","state":"connected"}
{"event":"end","reason":"interrupted"}`
	tr := &Transfer{Kind: KindSend}
	phases := applyAll(t, tr, stream)
	if !slices.Equal(phases, []string{PhasePreparing, PhaseSharing, PhaseEnded}) {
		t.Errorf("phases %v", phases)
	}
	if tr.OfferCount != 2 || tr.TotalSize != 70006 || len(tr.Files) != 2 {
		t.Errorf("offer: %d files, %d bytes", tr.OfferCount, tr.TotalSize)
	}
	if tr.Invitation != "catdrop1_eyJ2Ijox" || tr.Admits != 2 || tr.ExpiresAt != 1797436302 {
		t.Errorf("invitation: %+v", tr)
	}
	if len(tr.Peers) != 2 || tr.PeersDone != 1 {
		t.Fatalf("peers: %+v", tr.Peers)
	}
	p1, p2 := tr.Peers[0], tr.Peers[1]
	if p1.N != 1 || !p1.Finished || p1.State != "gone" || p1.Done != 70006 {
		t.Errorf("first peer: %+v", p1)
	}
	if p2.N != 2 || p2.Finished || p2.State != "connected" {
		t.Errorf("second peer: %+v", p2)
	}
	if tr.Warnings != 1 || len(tr.Logs) != 2 {
		t.Errorf("logs: %d warnings, %d lines", tr.Warnings, len(tr.Logs))
	}
	if tr.End == nil || tr.End.Reason != engine.ReasonInterrupted || tr.Hashing != nil {
		t.Errorf("end: %+v", tr.End)
	}
}

func TestApplyGetStream(t *testing.T) {
	stream := `{"event":"opened","hint":"2 files, 70 kB"}
{"event":"connecting"}
{"event":"manifest","mode":"send","files":[{"name":"album/2024/a.jpg","size":70000},{"name":"album/readme.txt","size":6}],"total_size":70006}
{"event":"progress","file":"album/2024/a.jpg","done":70000,"total":70000,"overall_done":70000,"overall_total":70006}
{"event":"saved","file":"album/2024/a.jpg","path":"/abs/dst/album/2024/a.jpg"}
{"event":"progress","file":"album/readme.txt","done":6,"total":6,"overall_done":70006,"overall_total":70006}
{"event":"saved","file":"album/readme.txt","path":"/abs/dst/album/readme.txt"}
{"event":"end","reason":"complete"}`
	tr := &Transfer{Kind: KindGet}
	phases := applyAll(t, tr, stream)
	if !slices.Equal(phases, []string{PhaseOpening, PhaseConnecting, PhaseOffered, PhaseEnded}) {
		t.Errorf("phases %v", phases)
	}
	if tr.Hint != "2 files, 70 kB" || tr.OverallDone != 70006 || tr.SavedCount != 2 || tr.End.Reason != "complete" {
		t.Errorf("got %+v", tr)
	}
	tr.Dir = "/abs/dst"
	if got := revealTarget(tr, -1); got != filepath.Join("/abs/dst", "album") {
		t.Errorf("reveal shows %q, want the album folder", got)
	}
}

func TestApplyDropBoxAndErrors(t *testing.T) {
	tr := &Transfer{Kind: KindGet}
	applyAll(t, tr, `{"event":"opened"}
{"event":"end","message":"this invitation is a drop box: it accepts files and offers none. Send it some with 'catdrop put'","reason":"error"}`)
	if tr.Phase != PhaseDropBox || tr.End != nil {
		t.Errorf("a drop box: phase %s, end %+v", tr.Phase, tr.End)
	}
	tr = &Transfer{Kind: KindSend}
	applyAll(t, tr, `{"event":"end","reason":"error","message":"there is no relay to use. Add a registry of public nodes with 'catdrop nodes add <url>'"}`)
	if tr.End.Problem != "setup" {
		t.Errorf("no relay classified as %q", tr.End.Problem)
	}
	// The engine's own word for the kind of error wins over reading the
	// message, which is free to change.
	tr = &Transfer{Kind: KindGet}
	applyAll(t, tr, `{"event":"end","reason":"error","code":"unreachable","message":"reworded entirely"}`)
	if tr.End.Problem != "unreachable" {
		t.Errorf("a coded error classified as %q", tr.End.Problem)
	}
	tr = &Transfer{Kind: KindGet}
	applyAll(t, tr, `{"event":"end","reason":"error","code":"dropbox","message":"reworded entirely"}`)
	if tr.Phase != PhaseDropBox {
		t.Errorf("a coded drop box: phase %s", tr.Phase)
	}
}

// TestHeld is a download whose connection stalls, drops and comes back: the
// page has to be able to say so, and to stop saying so.
func TestHeld(t *testing.T) {
	tr := &Transfer{Kind: KindGet, Phase: PhaseReceiving}
	for _, step := range []struct{ event, want string }{
		{`{"event":"progress","file":"a","done":1,"total":9,"overall_done":1,"overall_total":9}`, ""},
		{`{"event":"stalled"}`, "stalled"},
		{`{"event":"reconnecting"}`, "reconnecting"},
		{`{"event":"progress","file":"a","done":2,"total":9,"overall_done":2,"overall_total":9}`, ""},
		{`{"event":"reconnecting"}`, "reconnecting"},
		{`{"event":"end","reason":"error","code":"lost","message":"gone"}`, ""},
	} {
		applyAll(t, tr, step.event)
		if tr.Held != step.want {
			t.Errorf("after %s held is %q, want %q", step.event, tr.Held, step.want)
		}
	}
	if tr.Phase != PhaseEnded || tr.End.Problem != "lost" || tr.OverallDone != 2 {
		t.Errorf("ended as %s, %+v, with %d done", tr.Phase, tr.End, tr.OverallDone)
	}
}

func TestLogsBounded(t *testing.T) {
	tr := &Transfer{}
	tr.apply(engine.Event{Event: engine.EvLog, Level: "warn", Message: "keep me"})
	for i := 0; i < maxLogs*2; i++ {
		tr.apply(engine.Event{Event: engine.EvLog, Level: "info", Message: "chatter"})
	}
	if len(tr.Logs) > maxLogs || tr.Logs[0].Message != "keep me" {
		t.Fatalf("%d logs, first %q", len(tr.Logs), tr.Logs[0].Message)
	}
}

func applyAll(t *testing.T, tr *Transfer, stream string) (phases []string) {
	t.Helper()
	for _, line := range strings.Split(stream, "\n") {
		var ev engine.Event
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			t.Fatalf("%s: %v", line, err)
		}
		tr.apply(ev)
		if len(phases) == 0 || phases[len(phases)-1] != tr.Phase {
			phases = append(phases, tr.Phase)
		}
	}
	return phases
}

// ------------------------------------------------------------- children

func TestSendAndStop(t *testing.T) {
	ts := startServer(t, "normal")
	path := tempFile(t)
	id := ts.post("/api/send", sendRequest{Paths: []string{path}, Recipients: 3, Private: true, Expire: 3600})["id"].(string)
	tr := ts.waitFor(id, "sharing", phaseIs(PhaseSharing))
	if tr.Invitation != "catdrop1_fake" || tr.OfferCount != 1 || tr.Warnings != 1 {
		t.Errorf("sharing: %+v", tr)
	}
	rec := readRecord(t, ts.record)
	for _, want := range []string{"send", "--json", "--control", "--private=true", "--expire=1h0m0s", "--to=3", "--config=" + ts.opts.ConfigPath} {
		if !slices.Contains(rec.Args, want) {
			t.Errorf("args %q lack %q", rec.Args, want)
		}
	}
	if i := slices.Index(rec.Args, "--"); i < 0 || rec.Args[len(rec.Args)-1] != path {
		t.Errorf("paths are not after --: %q", rec.Args)
	}

	ts.post("/api/transfers/"+id+"/stop", nil)
	tr = ts.waitFor(id, "ended", phaseIs(PhaseEnded))
	if tr.End.Reason != engine.ReasonInterrupted {
		t.Errorf("stopped: %+v", tr.End)
	}
	// Dismissed, it goes.
	ts.post("/api/transfers/"+id+"/dismiss", nil)
	if n := len(ts.state()); n != 0 {
		t.Errorf("%d transfers after dismissing", n)
	}
}

func TestStopKillsAChildThatIgnoresIt(t *testing.T) {
	ts := startServer(t, "stubborn", func(o *Options) { o.StopGrace = 300 * time.Millisecond })
	id := ts.post("/api/send", sendRequest{Paths: []string{tempFile(t)}, Recipients: 1})["id"].(string)
	ts.waitFor(id, "sharing", phaseIs(PhaseSharing))
	start := time.Now()
	ts.post("/api/transfers/"+id+"/stop", nil)
	tr := ts.waitFor(id, "ended", phaseIs(PhaseEnded))
	if tr.End.Reason != engine.ReasonInterrupted {
		t.Errorf("killed after a stop: %+v", tr.End)
	}
	if d := time.Since(start); d < 250*time.Millisecond {
		t.Errorf("killed after %v, before the grace period", d)
	}
}

func TestChildFailureIsExplained(t *testing.T) {
	ts := startServer(t, "crash")
	id := ts.post("/api/send", sendRequest{Paths: []string{tempFile(t)}, Recipients: 1})["id"].(string)
	tr := ts.waitFor(id, "ended", phaseIs(PhaseEnded))
	if tr.End.Reason != engine.ReasonError || tr.End.Problem != "setup" || !strings.HasPrefix(tr.End.Message, "there is no relay") {
		t.Errorf("end %+v", tr.End)
	}
}

func TestReceiveKeepsTheInvitationOffTheCommandLine(t *testing.T) {
	ts := startServer(t, "normal")
	const secret = "catdrop1_secretsecretsecret"
	id := ts.post("/api/open", openRequest{Invitation: "  '" + secret + "'\n"})["id"].(string)
	tr := ts.waitFor(id, "offered", phaseIs(PhaseOffered))
	if tr.Hint != "1 file(s), <b>5 B</b>" || len(tr.Files) != 1 {
		t.Errorf("offered: %+v", tr)
	}
	rec := readRecord(t, ts.record)
	if rec.Invitation != secret {
		t.Errorf("the child read %q from its environment", rec.Invitation)
	}
	for _, a := range rec.Args {
		if strings.Contains(a, "secret") {
			t.Fatalf("the invitation is on the command line: %q", rec.Args)
		}
	}
	if rec.Args[len(rec.Args)-1] != "-" {
		t.Errorf("args %q do not end with -", rec.Args)
	}
	// The page is never sent the invitation it pasted.
	res := ts.request("GET", "/api/state", nil)
	b, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if bytes.Contains(b, []byte("secret")) {
		t.Error("the state carries the pasted invitation")
	}

	dir := t.TempDir()
	ts.post("/api/transfers/"+id+"/accept", dirRequest{Dir: dir})
	tr = ts.waitFor(id, "ended", phaseIs(PhaseEnded))
	if tr.End.Reason != engine.ReasonComplete || tr.SavedCount != 1 || tr.Saved[0].Path != filepath.Join(dir, "a.txt") {
		t.Errorf("done: %+v", tr)
	}
}

func TestDecline(t *testing.T) {
	ts := startServer(t, "normal")
	id := ts.post("/api/open", openRequest{Invitation: "catdrop1_x"})["id"].(string)
	ts.waitFor(id, "offered", phaseIs(PhaseOffered))
	ts.post("/api/transfers/"+id+"/stop", nil)
	tr := ts.waitFor(id, "ended", phaseIs(PhaseEnded))
	if tr.End.Reason != engine.ReasonInterrupted {
		t.Errorf("declined: %+v", tr.End)
	}
}

func TestDropBoxBecomesUpload(t *testing.T) {
	ts := startServer(t, "normal")
	id := ts.post("/api/open", openRequest{Invitation: fakeDropBox})["id"].(string)
	ts.waitFor(id, "a drop box", phaseIs(PhaseDropBox))
	path := tempFile(t)
	ts.post("/api/transfers/"+id+"/upload", pathsRequest{Paths: []string{path}})
	tr := ts.waitFor(id, "uploaded", phaseIs(PhaseEnded))
	if tr.Kind != KindPut || tr.End.Reason != engine.ReasonComplete || tr.Uploaded != 1 {
		t.Errorf("upload: %+v", tr)
	}
	rec := readRecord(t, ts.record)
	if rec.Args[0] != "put" || rec.Invitation != fakeDropBox || !slices.Equal(rec.Args[len(rec.Args)-3:], []string{"--", "-", path}) {
		t.Errorf("put args %q, invitation %q", rec.Args, rec.Invitation)
	}
}

func TestRequestsAreChecked(t *testing.T) {
	ts := startServer(t, "normal")
	for _, c := range []struct {
		path string
		body any
	}{
		{"/api/send", sendRequest{}},
		{"/api/send", sendRequest{Paths: []string{"relative/path"}}},
		{"/api/send", sendRequest{Paths: []string{"/no/such/file/here"}}},
		{"/api/send", sendRequest{Paths: []string{tempFile(t)}, Expire: 1}},
		{"/api/send", sendRequest{Paths: []string{tempFile(t)}, Recipients: -1}},
		{"/api/send", sendRequest{Paths: []string{tempFile(t)}, Recipients: 1, Allow: []string{"nodekey:short"}}},
		{"/api/send", sendRequest{Paths: []string{tempFile(t)}, Recipients: 1, Hint: strings.Repeat("x", maxHint+1)}},
		{"/api/inbox", inboxRequest{Dir: t.TempDir(), Recipients: -1}},
		{"/api/inbox", inboxRequest{Dir: t.TempDir(), Recipients: maxRecipients + 1}},
		{"/api/open", openRequest{Invitation: "hello there"}},
		{"/api/open", openRequest{Invitation: ""}},
		{"/api/inbox", inboxRequest{Dir: tempFile(t)}},
		{"/api/dialog", dialogRequest{Purpose: "anything"}},
		{"/api/transfers/99/stop", nil},
	} {
		res := ts.request("POST", c.path, c.body)
		var out map[string]string
		json.NewDecoder(res.Body).Decode(&out)
		res.Body.Close()
		if res.StatusCode < 400 || out["error"] == "" {
			t.Errorf("POST %s %+v: %d %v", c.path, c.body, res.StatusCode, out)
		}
	}
	if n := len(ts.state()); n != 0 {
		t.Errorf("%d transfers started from bad requests", n)
	}
}

// ------------------------------------------------------------- events

type sseEvent struct {
	name string
	data []byte
}

func openStream(t *testing.T, ts *testServer) (<-chan sseEvent, func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(ctx, "GET", ts.base+"/api/events", nil)
	req.Header.Set("X-Catdrop-Token", ts.token)
	res, err := http.DefaultClient.Do(req)
	if err != nil || res.StatusCode != 200 {
		t.Fatalf("event stream: %v %v", err, res)
	}
	ch := make(chan sseEvent, 64)
	go func() {
		defer close(ch)
		defer res.Body.Close()
		sc := bufio.NewScanner(res.Body)
		sc.Buffer(nil, 1<<20)
		var ev sseEvent
		for sc.Scan() {
			line := sc.Text()
			switch {
			case strings.HasPrefix(line, "event: "):
				ev.name = line[7:]
			case strings.HasPrefix(line, "data: "):
				ev.data = []byte(line[6:])
			case line == "" && ev.name != "":
				ch <- ev
				ev = sseEvent{}
			}
		}
	}()
	return ch, cancel
}

func next(t *testing.T, ch <-chan sseEvent) sseEvent {
	t.Helper()
	select {
	case ev, ok := <-ch:
		if !ok {
			t.Fatal("the stream ended")
		}
		return ev
	case <-time.After(10 * time.Second):
		t.Fatal("no event")
	}
	return sseEvent{}
}

func TestEventStreamResyncs(t *testing.T) {
	ts := startServer(t, "normal")
	id := ts.post("/api/send", sendRequest{Paths: []string{tempFile(t)}, Recipients: 1})["id"].(string)
	ts.waitFor(id, "sharing", phaseIs(PhaseSharing))

	ch, stop := openStream(t, ts)
	first := next(t, ch)
	var snap struct{ Transfers []Transfer }
	json.Unmarshal(first.data, &snap)
	if first.name != "snapshot" || len(snap.Transfers) != 1 || snap.Transfers[0].Phase != PhaseSharing || len(snap.Transfers[0].Files) != 1 {
		t.Fatalf("first event %s %s", first.name, first.data)
	}

	ts.post("/api/transfers/"+id+"/stop", nil)
	for {
		ev := next(t, ch)
		var tr Transfer
		json.Unmarshal(ev.data, &tr)
		if ev.name != "transfer" || tr.ID != id {
			t.Fatalf("unexpected %s %s", ev.name, ev.data)
		}
		if len(tr.Files) != 0 {
			t.Error("an update resent the unchanged file list")
		}
		if tr.Phase == PhaseEnded {
			break
		}
	}
	stop()

	// A page that reconnects is given everything as it is now.
	ch, stop = openStream(t, ts)
	first = next(t, ch)
	json.Unmarshal(first.data, &snap)
	if first.name != "snapshot" || len(snap.Transfers) != 1 || snap.Transfers[0].Phase != PhaseEnded || len(snap.Transfers[0].Files) != 1 {
		t.Fatalf("resync %s %s", first.name, first.data)
	}
	ts.post("/api/transfers/"+id+"/dismiss", nil)
	if ev := next(t, ch); ev.name != "removed" || !bytes.Contains(ev.data, []byte(`"`+id+`"`)) {
		t.Fatalf("after dismissing: %s %s", ev.name, ev.data)
	}
	stop()
}

func TestShutdownStopsChildren(t *testing.T) {
	ts := startServer(t, "normal")
	id := ts.post("/api/send", sendRequest{Paths: []string{tempFile(t)}, Recipients: 1})["id"].(string)
	ts.waitFor(id, "sharing", phaseIs(PhaseSharing))
	ch, stop := openStream(t, ts)
	defer stop()
	next(t, ch)

	ts.cancel()
	select {
	case err := <-ts.done:
		if err != nil {
			t.Fatal(err)
		}
		ts.done <- nil // for the cleanup
	case <-time.After(10 * time.Second):
		t.Fatal("Run did not return")
	}
	ts.mu.Lock()
	tr := ts.transfers[id]
	phase, end, kids := tr.Phase, tr.End, len(ts.children)
	ts.mu.Unlock()
	if phase != PhaseEnded || end.Reason != engine.ReasonInterrupted || kids != 0 {
		t.Errorf("after shutdown: %s %+v, %d children", phase, end, kids)
	}
	// The page was told.
	for {
		ev, ok := <-ch
		if !ok {
			t.Fatal("the stream closed without saying catdrop quit")
		}
		if ev.name == "shutdown" {
			break
		}
	}
}

func TestIdleExit(t *testing.T) {
	ts := startServer(t, "normal", func(o *Options) { o.IdleExit = 300 * time.Millisecond })
	// A page connected keeps it running.
	_, stop := openStream(t, ts)
	select {
	case <-ts.done:
		t.Fatal("quit with a page connected")
	case <-time.After(700 * time.Millisecond):
	}
	// So does a transfer, with no page.
	stop()
	id := ts.post("/api/send", sendRequest{Paths: []string{tempFile(t)}, Recipients: 1})["id"].(string)
	ts.waitFor(id, "sharing", phaseIs(PhaseSharing))
	select {
	case <-ts.done:
		t.Fatal("quit with a transfer running")
	case <-time.After(700 * time.Millisecond):
	}
	ts.post("/api/transfers/"+id+"/stop", nil)
	select {
	case err := <-ts.done:
		ts.done <- err
	case <-time.After(5 * time.Second):
		t.Fatal("did not quit once idle")
	}
}

// ------------------------------------------------------------- settings

func TestSettingsRoundTrip(t *testing.T) {
	ts := startServer(t, "normal")
	res := ts.request("GET", "/api/settings", nil)
	var v settingsView
	json.NewDecoder(res.Body).Decode(&v)
	res.Body.Close()
	if v.Ready {
		t.Fatal("ready with nothing configured")
	}
	dl := t.TempDir()
	out := ts.post("/api/settings", map[string]any{"relay": "derp.example.com", "download_dir": dl, "private": true})
	if out["relay"] != "derp.example.com" || out["ready"] != true || out["download_dir"] != dl || out["private"] != true {
		t.Fatalf("saved: %v", out)
	}
	b, _ := os.ReadFile(ts.opts.ConfigPath)
	if !strings.Contains(string(b), "derp.example.com") {
		t.Fatalf("config file: %s", b)
	}
	// A relay and a region file together are refused, and name the field.
	region := filepath.Join(t.TempDir(), "region.json")
	os.WriteFile(region, []byte(`{}`), 0o600)
	res = ts.request("POST", "/api/settings", map[string]any{"relay_region": region})
	var e map[string]string
	json.NewDecoder(res.Body).Decode(&e)
	res.Body.Close()
	if res.StatusCode != 400 || e["field"] != "relay" || !strings.HasPrefix(e["error"], "Use either") {
		t.Errorf("both: %d %v", res.StatusCode, e)
	}
	out = ts.post("/api/settings", map[string]any{"node": "alpha", "hops": "hop1.example,hop2.example:444", "via": "socks5://127.0.0.1:9050"})
	if out["node"] != "alpha" || out["hops"] != "hop1.example, hop2.example:444" || out["via"] != "socks5://127.0.0.1:9050" {
		t.Errorf("route: %v", out)
	}
	for _, bad := range []map[string]any{{"hops": "https://hop.example/"}, {"via": "http://127.0.0.1:8080"}, {"relay": "https://derp.example.com"}, {"broker": "http://example.com"}, {"download_dir": "relative"}} {
		res := ts.request("POST", "/api/settings", bad)
		res.Body.Close()
		if res.StatusCode != 400 {
			t.Errorf("%v accepted", bad)
		}
	}
	// A certificate file is checked to be one before it is saved.
	notCert := filepath.Join(t.TempDir(), "notes.txt")
	os.WriteFile(notCert, []byte("hello"), 0o600)
	res = ts.request("POST", "/api/settings", map[string]any{"ca": notCert})
	json.NewDecoder(res.Body).Decode(&e)
	res.Body.Close()
	if res.StatusCode != 400 || e["field"] != "ca" {
		t.Errorf("a file that is no certificate: %d %v", res.StatusCode, e)
	}
	res = ts.request("POST", "/api/registries", registryRequest{Address: "https://example.org/nodes.json"})
	json.NewDecoder(res.Body).Decode(&e)
	res.Body.Close()
	if res.StatusCode != 400 || !strings.Contains(e["error"], "key") {
		t.Errorf("registry without a key: %d %v", res.StatusCode, e)
	}
}

// TestSendOptions: what the page offers beyond files and people reaches the
// command, in the form the command takes it.
func TestSendOptions(t *testing.T) {
	ts := startServer(t, "normal", func(o *Options) { o.IdentityPath = filepath.Join(t.TempDir(), "client.key") })
	res := ts.request("GET", "/api/key", nil)
	var k map[string]string
	json.NewDecoder(res.Body).Decode(&k)
	res.Body.Close()
	if !strings.HasPrefix(k["key"], "nodekey:") {
		t.Fatalf("own key: %v", k)
	}
	ts.post("/api/send", sendRequest{Paths: []string{tempFile(t)}, Recipients: 1, Hint: "  the photos\nyou wanted ", Allow: []string{" " + k["key"], ""}})
	args := readRecord(t, ts.record).Args
	for _, want := range []string{"--hint=the photos you wanted", "--allow=" + k["key"], "--to=1"} {
		if !slices.Contains(args, want) {
			t.Errorf("send ran with %q, without %q", args, want)
		}
	}
}

func TestInboxForSeveral(t *testing.T) {
	ts := startServer(t, "normal")
	ts.post("/api/inbox", inboxRequest{Dir: t.TempDir(), Recipients: 5, Hint: "homework"})
	args := readRecord(t, ts.record).Args
	if !slices.Contains(args, "--to=5") || !slices.Contains(args, "--hint=homework") || slices.Contains(args, "--anyone") {
		t.Errorf("inbox ran with %q", args)
	}
}

// TestQR: a link gets a code, and an invitation a camera could not open does
// not pretend to.
func TestQR(t *testing.T) {
	ts := startServer(t, "normal")
	id := ts.post("/api/send", sendRequest{Paths: []string{tempFile(t)}, Recipients: 1})["id"].(string)
	ts.waitFor(id, "an invitation", func(tr Transfer) bool { return tr.Invitation != "" })
	res := ts.request("GET", "/api/transfers/"+id+"/qr", nil)
	res.Body.Close()
	if res.StatusCode != http.StatusConflict {
		t.Errorf("a catdrop1_ invitation: %d", res.StatusCode)
	}
	ts.mu.Lock()
	ts.transfers[id].Invitation = "https://node.example/i/abcdefgh#" + strings.Repeat("k", 43)
	ts.mu.Unlock()
	res = ts.request("GET", "/api/transfers/"+id+"/qr", nil)
	var out struct{ Rows []string }
	json.NewDecoder(res.Body).Decode(&out)
	res.Body.Close()
	if res.StatusCode != http.StatusOK || len(out.Rows) < 21 || len(out.Rows[0]) != len(out.Rows) {
		t.Errorf("a link: %d, %d rows", res.StatusCode, len(out.Rows))
	}
}

func TestCleanInvitation(t *testing.T) {
	for in, want := range map[string]string{
		" catdrop1_abc ":                   "catdrop1_abc",
		"'https://x.example/i/a#k'":        "https://x.example/i/a#k",
		"`catdrop1_abc`":                   "catdrop1_abc",
		"\"catdrop1_abc\"\n":               "catdrop1_abc",
		"ftp://x":                          "",
		"catdrop1_a b":                     "",
		strings.Repeat("a", maxInvitation): "",
	} {
		got, err := cleanInvitation(in)
		if (err == nil) != (want != "") || got != want {
			t.Errorf("cleanInvitation(%q) = %q, %v", in, got, err)
		}
	}
}

func TestSentence(t *testing.T) {
	if got := sentence("there is no relay"); got != "There is no relay." {
		t.Error(got)
	}
	if got := sentence("Done?"); got != "Done?" {
		t.Error(got)
	}
}

func TestBuiltInRegistriesCount(t *testing.T) {
	ref := "https://example.org/nodes.json#regkey:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"
	ts := startServer(t, "normal", func(o *Options) { o.DefaultRegistries = []string{ref} })
	res := ts.request("GET", "/api/settings", nil)
	var v settingsView
	json.NewDecoder(res.Body).Decode(&v)
	res.Body.Close()
	if !v.Ready || len(v.Registries) != 1 || v.Registries[0].URL != "https://example.org/nodes.json" {
		t.Errorf("a build with a registry of its own starts ready and shows it: %+v", v)
	}
}

// TestNodesUntimedWhenPrivate: refreshing the relays connects to each of them
// to time it, and must not when that would show them the address that private
// transfers hide. The list comes from a server only the CA file vouches for.
func TestNodesUntimedWhenPrivate(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	priv, err := registry.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	doc, err := registry.Sign(&registry.List{
		V: registry.Version, Name: "test", Issued: now, Expires: now.Add(time.Hour),
		Nodes: []registry.Node{{Name: "alpha", Operator: "Alpha", Relay: "relay.catdrop.test"}},
	}, priv)
	if err != nil {
		t.Fatal(err)
	}
	lists := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write(doc) }))
	defer lists.Close()
	ca := filepath.Join(t.TempDir(), "ca.pem")
	os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: lists.Certificate().Raw}), 0o600)

	ts := startServer(t, "normal")
	ts.post("/api/settings", map[string]any{"ca": ca, "private": true})
	if out := ts.post("/api/registries", registryRequest{Address: lists.URL + "/n.json#" + priv.Public().String()}); out["nodes"] != 1.0 {
		t.Fatalf("adding the list: %v", out)
	}
	res := ts.request("GET", "/api/nodes?refresh=1", nil)
	defer res.Body.Close()
	var out struct {
		Nodes   []nodeView
		Untimed bool
		Error   string
	}
	json.NewDecoder(res.Body).Decode(&out)
	if len(out.Nodes) != 1 || !out.Untimed || out.Nodes[0].Silent || out.Nodes[0].LatencyMS != 0 {
		t.Errorf("nodes: %+v", out)
	}
}
