package registry

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// tlsServer serves h over TLS and returns the server and a client that
// trusts its certificate.
func tlsServer(t *testing.T, h http.Handler) (*httptest.Server, *http.Client) {
	t.Helper()
	srv := httptest.NewTLSServer(h)
	t.Cleanup(srv.Close)
	return srv, srv.Client()
}

func refTo(t *testing.T, url string, k PrivateKey) Ref {
	t.Helper()
	r, err := ParseRef(url + "#" + k.Public().String())
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestFetchHTTPS(t *testing.T) {
	k := mustKey(t)
	doc := mustSign(t, testList(), k)
	var gotReq *http.Request
	srv, hc := tlsServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotReq = r
		w.Write(doc)
	}))
	// A client with a cookie jar: Fetch must not use it.
	hc.Jar = cookieJar{}

	got, err := Fetch(context.Background(), refTo(t, srv.URL+"/nodes.json", k), hc)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, doc) {
		t.Fatal("body differs")
	}
	if gotReq.URL.Path != "/nodes.json" || gotReq.Header.Get("Cookie") != "" ||
		gotReq.Header.Get("Referer") != "" || strings.Contains(gotReq.UserAgent(), "Go-http-client") {
		t.Errorf("request leaked something: %v", gotReq.Header)
	}
	if hc.Jar == nil {
		t.Error("Fetch modified the caller's client")
	}
}

// cookieJar offers a cookie for every request, so a request that used it
// carries a Cookie header.
type cookieJar struct{}

func (cookieJar) SetCookies(*url.URL, []*http.Cookie) {}
func (cookieJar) Cookies(*url.URL) []*http.Cookie {
	return []*http.Cookie{{Name: "tracker", Value: "1"}}
}

func TestFetchSizeCap(t *testing.T) {
	k := mustKey(t)
	t.Run("declared length", func(t *testing.T) {
		srv, hc := tlsServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Write(bytes.Repeat([]byte("x"), MaxDocSize+1))
		}))
		_, err := Fetch(context.Background(), refTo(t, srv.URL+"/n.json", k), hc)
		if !errors.Is(err, ErrTooLarge) {
			t.Fatalf("got %v", err)
		}
	})
	t.Run("streamed without length", func(t *testing.T) {
		srv, hc := tlsServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			chunk := bytes.Repeat([]byte("x"), 64<<10)
			for range (MaxDocSize / len(chunk)) + 2 {
				w.Write(chunk)
				w.(http.Flusher).Flush()
			}
		}))
		_, err := Fetch(context.Background(), refTo(t, srv.URL+"/n.json", k), hc)
		if !errors.Is(err, ErrTooLarge) {
			t.Fatalf("got %v", err)
		}
	})
	t.Run("exactly the cap", func(t *testing.T) {
		srv, hc := tlsServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Write(bytes.Repeat([]byte("x"), MaxDocSize))
		}))
		b, err := Fetch(context.Background(), refTo(t, srv.URL+"/n.json", k), hc)
		if err != nil || len(b) != MaxDocSize {
			t.Fatalf("got %d bytes, %v", len(b), err)
		}
	})
}

func TestFetchStatus(t *testing.T) {
	k := mustKey(t)
	srv, hc := tlsServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "gone", http.StatusNotFound)
	}))
	_, err := Fetch(context.Background(), refTo(t, srv.URL+"/n.json", k), hc)
	if err == nil || !strings.Contains(err.Error(), "404") {
		t.Fatalf("got %v", err)
	}
}

func TestFetchRedirects(t *testing.T) {
	k := mustKey(t)
	doc := mustSign(t, testList(), k)

	t.Run("to http is refused", func(t *testing.T) {
		srv, hc := tlsServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "http://registry.example/n.json", http.StatusFound)
		}))
		_, err := Fetch(context.Background(), refTo(t, srv.URL+"/n.json", k), hc)
		if !errors.Is(err, errInsecureRedirect) {
			t.Fatalf("got %v", err)
		}
	})
	t.Run("to http on loopback from https is refused", func(t *testing.T) {
		plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			t.Error("followed a redirect from https to http")
			w.Write(doc)
		}))
		defer plain.Close()
		srv, hc := tlsServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, plain.URL+"/n.json", http.StatusFound)
		}))
		_, err := Fetch(context.Background(), refTo(t, srv.URL+"/n.json", k), hc)
		if !errors.Is(err, errInsecureRedirect) {
			t.Fatalf("got %v", err)
		}
	})
	t.Run("https to https with no Referer", func(t *testing.T) {
		var referer = "unset"
		mux := http.NewServeMux()
		mux.HandleFunc("/old.json", func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "/new.json", http.StatusMovedPermanently)
		})
		mux.HandleFunc("/new.json", func(w http.ResponseWriter, r *http.Request) {
			referer = r.Header.Get("Referer")
			w.Write(doc)
		})
		srv, hc := tlsServer(t, mux)
		got, err := Fetch(context.Background(), refTo(t, srv.URL+"/old.json", k), hc)
		if err != nil || !bytes.Equal(got, doc) {
			t.Fatalf("got %v", err)
		}
		if referer != "" {
			t.Errorf("sent Referer %q", referer)
		}
	})
	t.Run("redirect loop", func(t *testing.T) {
		srv, hc := tlsServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, r.URL.Path+"x", http.StatusFound)
		}))
		_, err := Fetch(context.Background(), refTo(t, srv.URL+"/n", k), hc)
		if err == nil || !strings.Contains(err.Error(), "redirects") {
			t.Fatalf("got %v", err)
		}
	})
	t.Run("plain loopback ref may redirect within loopback", func(t *testing.T) {
		mux := http.NewServeMux()
		mux.HandleFunc("/old.json", func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "/new.json", http.StatusFound)
		})
		mux.HandleFunc("/new.json", func(w http.ResponseWriter, r *http.Request) { w.Write(doc) })
		plain := httptest.NewServer(mux)
		defer plain.Close()
		got, err := Fetch(context.Background(), refTo(t, plain.URL+"/old.json", k), nil)
		if err != nil || !bytes.Equal(got, doc) {
			t.Fatalf("got %v", err)
		}
	})
}

func TestFetchRefusesBadRef(t *testing.T) {
	k := mustKey(t)
	for _, u := range []string{"http://registry.example/n.json", "ftp://x.example/n", ""} {
		if _, err := Fetch(context.Background(), Ref{URL: u, Keys: []PublicKey{k.Public()}}, nil); err == nil {
			t.Errorf("fetched %q", u)
		}
	}
}

func TestFetchFile(t *testing.T) {
	k := mustKey(t)
	doc := mustSign(t, testList(), k)
	dir := t.TempDir()
	p := filepath.Join(dir, "nodes.json")
	if err := os.WriteFile(p, doc, 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := Fetch(context.Background(), refTo(t, p, k), nil)
	if err != nil || !bytes.Equal(got, doc) {
		t.Fatalf("got %v", err)
	}

	big := filepath.Join(dir, "big.json")
	if err := os.WriteFile(big, bytes.Repeat([]byte(" "), MaxDocSize+1), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Fetch(context.Background(), refTo(t, big, k), nil); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("got %v", err)
	}
	if _, err := Fetch(context.Background(), refTo(t, filepath.Join(dir, "missing.json"), k), nil); err == nil {
		t.Fatal("read a missing file")
	}
}
