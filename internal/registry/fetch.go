package registry

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"time"
)

// FetchTimeout bounds a fetch made with the default client.
const FetchTimeout = 20 * time.Second

const maxRedirects = 5

var errInsecureRedirect = errors.New("registry: refusing a redirect to a non-https URL")

// Fetch reads the document ref names, without verifying it; pass the result
// to Verify, or use Cache.Update, which does both.
//
// hc carries the request, so a caller that must not reveal its address can
// route it through a proxy or a hop chain. nil means a client with
// FetchTimeout that follows the environment's proxy settings, like
// http.DefaultTransport. Whatever hc is, Fetch sends no cookies, no Referer,
// follows at most five redirects and none that leaves https (an http://
// loopback Ref may also redirect to http:// on loopback), and reads at most
// MaxDocSize bytes. A file:/// Ref is read from disk and ignores hc.
func Fetch(ctx context.Context, ref Ref, hc *http.Client) ([]byte, error) {
	loc, err := canonLocation(ref.URL)
	if err != nil {
		return nil, err
	}
	u, err := url.Parse(loc)
	if err != nil {
		return nil, fmt.Errorf("registry: %w", err)
	}
	if u.Scheme == "file" {
		return readFile(localPath(u.Path))
	}

	if hc == nil {
		hc = &http.Client{Timeout: FetchTimeout}
	}
	c := *hc
	c.Jar = nil
	c.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= maxRedirects {
			return fmt.Errorf("registry: more than %d redirects", maxRedirects)
		}
		// net/http sets Referer on a redirect before consulting this hook.
		req.Header.Del("Referer")
		switch {
		case req.URL.Scheme == "https":
			return nil
		case u.Scheme == "http" && req.URL.Scheme == "http" && isLoopbackIP(req.URL.Hostname()):
			return nil
		}
		return fmt.Errorf("%w (%s)", errInsecureRedirect, req.URL.Redacted())
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, loc, nil)
	if err != nil {
		return nil, fmt.Errorf("registry: %w", err)
	}
	// A fixed, uninformative User-Agent: Go's default names the Go version.
	req.Header.Set("User-Agent", "catdrop")
	req.Header.Set("Accept", "application/json")
	// Ask intermediate caches for the current file: a stale one is not
	// unsafe, since it must still verify and pass the rollback check, but
	// it delays a client learning of new or removed nodes.
	req.Header.Set("Cache-Control", "no-cache")
	resp, err := c.Do(req)
	if err != nil {
		return nil, fmt.Errorf("registry: fetching %s: %w", loc, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("registry: fetching %s: %s", loc, resp.Status)
	}
	if resp.ContentLength > MaxDocSize {
		return nil, fmt.Errorf("%w (%s)", ErrTooLarge, loc)
	}
	return readCapped(resp.Body)
}

func readCapped(r io.Reader) ([]byte, error) {
	b, err := io.ReadAll(io.LimitReader(r, MaxDocSize+1))
	if err != nil {
		return nil, fmt.Errorf("registry: %w", err)
	}
	if len(b) > MaxDocSize {
		return nil, ErrTooLarge
	}
	return b, nil
}

func readFile(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("registry: %w", err)
	}
	defer f.Close()
	return readCapped(f)
}

// localPath turns a file URL's path back into an OS path.
func localPath(p string) string {
	if runtime.GOOS == "windows" && len(p) > 2 && p[0] == '/' && p[2] == ':' {
		p = p[1:] // /C:/x -> C:/x
	}
	return filepath.FromSlash(p)
}
