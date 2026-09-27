package via_test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"slices"
	"testing"

	"github.com/kirillleventcov/catdrop/internal/via"
	"github.com/kirillleventcov/catdrop/internal/via/viatest"
)

func TestParse(t *testing.T) {
	for _, s := range []string{
		"socks5://127.0.0.1:9050",
		"socks5h://127.0.0.1:9050",
		"socks5://user:pass@127.0.0.1:9050/",
	} {
		p, err := via.Parse(s)
		if err != nil {
			t.Errorf("Parse(%q): %v", s, err)
			continue
		}
		if s == "socks5://user:pass@127.0.0.1:9050/" && p.String() != "socks5://user:xxxxx@127.0.0.1:9050/" {
			t.Errorf("String() = %q, want the password redacted", p.String())
		}
	}
	for _, s := range []string{
		"",
		"127.0.0.1:9050",
		"http://127.0.0.1:8080",
		"socks4://127.0.0.1:9050",
		"socks5://127.0.0.1",
		"socks5://:9050",
		"socks5://127.0.0.1:9050/path",
		"socks5://127.0.0.1:9050?x=1",
	} {
		if _, err := via.Parse(s); err == nil {
			t.Errorf("Parse(%q) succeeded, want an error", s)
		}
	}
}

// TestHTTPClient checks that broker requests go through the proxy, which
// resolves the broker's name: the name resolves nowhere else.
func TestHTTPClient(t *testing.T) {
	const name = "broker.catdrop.test"
	var remote string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		remote = r.RemoteAddr
		io.WriteString(w, "ok")
	}))
	defer srv.Close()
	su, _ := url.Parse(srv.URL)

	socks := viatest.NewSOCKS5(t, map[string]netip.Addr{name: netip.MustParseAddr("127.0.0.1")})
	p, err := via.Parse(socks.URL())
	if err != nil {
		t.Fatal(err)
	}
	resp, err := p.HTTPClient().Get("http://" + name + ":" + su.Port() + "/")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if b, _ := io.ReadAll(resp.Body); string(b) != "ok" {
		t.Fatalf("got %q from the server", b)
	}
	if !slices.Contains(socks.Resolved(), name) {
		t.Errorf("the proxy resolved %q, not %q", socks.Resolved(), name)
	}
	if !socks.Made(remote) {
		t.Errorf("the server was reached from %s, which is not a connection the proxy made", remote)
	}
}
