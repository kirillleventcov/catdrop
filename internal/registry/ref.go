package registry

import (
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"strings"
)

// Ref names a registry: where to fetch its document and which keys to
// trust it under. Its text form is the URL with the keys in the fragment,
// comma-separated:
//
//	https://example.org/nodes.json#regkey:AbC...
//	https://example.org/nodes.json#regkey:Old...,regkey:New...
//
// The keys are what a client trusts; the URL is only where it looks. So a
// Ref is safe to publish, and whoever hosts the file cannot change what the
// client accepts.
type Ref struct {
	// URL is where the document is fetched from, in canonical form, with no
	// fragment. It is an https:// URL, an http:// URL on a loopback IP
	// address (local development only), or a file:/// URL.
	URL string

	// Keys are the registry keys the client trusts, at least one.
	Keys []PublicKey
}

// ParseRef parses a Ref's text form.
//
// Besides https:// it accepts, for offline use and development, http:// on
// a loopback IP address, file:///absolute/path, and a bare local path that
// is absolute or starts with ./ or ../ (a bare relative name like
// "example.org/nodes.json" is refused, because it is far more likely a URL
// missing its https:// than a file). A bare path is made absolute and
// stored as a file:/// URL, so String returns that form. A local path
// containing '#' cannot be expressed.
func ParseRef(s string) (Ref, error) {
	s = strings.TrimSpace(s)
	loc, frag, ok := strings.Cut(s, "#")
	if !ok || strings.TrimSpace(frag) == "" {
		return Ref{}, fmt.Errorf("registry: %q names no key: add #%s... after the URL", s, publicPrefix)
	}
	var keys []PublicKey
	for _, f := range strings.Split(frag, ",") {
		f = strings.TrimSpace(f)
		if f == "" {
			continue
		}
		k, err := ParsePublicKey(f)
		if err != nil {
			return Ref{}, err
		}
		if !isTrusted(k, keys) {
			keys = append(keys, k)
		}
	}
	if len(keys) == 0 {
		return Ref{}, fmt.Errorf("registry: %q names no key", s)
	}
	u, err := canonLocation(loc)
	if err != nil {
		return Ref{}, err
	}
	return Ref{URL: u, Keys: keys}, nil
}

// String returns the Ref's text form, which ParseRef reads back.
func (r Ref) String() string {
	ks := make([]string, len(r.Keys))
	for i, k := range r.Keys {
		ks[i] = k.String()
	}
	return r.URL + "#" + strings.Join(ks, ",")
}

// canonLocation checks a registry location and returns it in canonical form.
func canonLocation(loc string) (string, error) {
	if loc == "" {
		return "", errors.New("registry: no registry URL")
	}
	lower := strings.ToLower(loc)
	switch {
	case strings.HasPrefix(lower, "https://"), strings.HasPrefix(lower, "http://"):
		return canonWebURL(loc)
	case strings.HasPrefix(lower, "file://"):
		u, err := url.Parse(loc)
		if err != nil {
			return "", fmt.Errorf("registry: bad file URL %q: %w", loc, err)
		}
		if u.Host != "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || !strings.HasPrefix(u.Path, "/") {
			return "", fmt.Errorf("registry: %q is not a file:///absolute/path URL", loc)
		}
		return (&url.URL{Scheme: "file", Path: u.Path}).String(), nil
	case strings.Contains(loc, "://"):
		return "", fmt.Errorf("registry: %q: only https:// URLs and local files are supported", loc)
	}
	rel := strings.HasPrefix(loc, "./") || strings.HasPrefix(loc, "../") ||
		strings.HasPrefix(loc, "."+string(filepath.Separator)) ||
		strings.HasPrefix(loc, ".."+string(filepath.Separator))
	if !filepath.IsAbs(loc) && !rel {
		return "", fmt.Errorf("registry: %q is neither an https:// URL nor a local path "+
			"(start a relative path with ./)", loc)
	}
	abs, err := filepath.Abs(loc)
	if err != nil {
		return "", fmt.Errorf("registry: %w", err)
	}
	p := filepath.ToSlash(abs)
	if !strings.HasPrefix(p, "/") {
		p = "/" + p // a Windows path, C:/...
	}
	return (&url.URL{Scheme: "file", Path: p}).String(), nil
}

func canonWebURL(loc string) (string, error) {
	u, err := url.Parse(loc)
	if err != nil {
		return "", fmt.Errorf("registry: bad URL %q: %w", loc, err)
	}
	if u.Opaque != "" || u.Host == "" {
		return "", fmt.Errorf("registry: %q has no host", loc)
	}
	if u.User != nil {
		return "", fmt.Errorf("registry: %q carries user info; registries are public", u.Redacted())
	}
	host := strings.ToLower(u.Hostname())
	bracketed := strings.HasPrefix(u.Host, "[")
	if err := checkHost(host, bracketed); err != nil {
		return "", fmt.Errorf("registry: %q: %v", loc, err)
	}
	if p := u.Port(); p != "" {
		if _, err := parsePort(p); err != nil {
			return "", fmt.Errorf("registry: %q: %v", loc, err)
		}
	}
	if u.Scheme == "http" && !isLoopbackIP(host) {
		return "", fmt.Errorf("registry: %q: http:// is allowed only for a loopback IP address; use https://", loc)
	}
	u.Host = strings.ToLower(u.Host)
	u.Fragment, u.RawFragment = "", ""
	return u.String(), nil
}

// isLocal reports whether the Ref names a local file.
func (r Ref) isLocal() bool { return strings.HasPrefix(r.URL, "file:") }
