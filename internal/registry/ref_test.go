package registry

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseRef(t *testing.T) {
	k1, k2 := mustKey(t).Public(), mustKey(t).Public()
	ks1 := k1.String()
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}

	good := []struct {
		in   string
		url  string
		keys []PublicKey
	}{
		{"https://example.org/nodes.json#" + ks1, "https://example.org/nodes.json", []PublicKey{k1}},
		{"  https://Example.ORG:8443/a/b.json?x=1#" + ks1 + "  ", "https://example.org:8443/a/b.json?x=1", []PublicKey{k1}},
		{"HTTPS://example.org/#" + ks1, "https://example.org/", []PublicKey{k1}},
		{"https://example.org/n.json#" + ks1 + "," + k2.String(), "https://example.org/n.json", []PublicKey{k1, k2}},
		{"https://example.org/n.json#" + ks1 + " , " + ks1 + ",", "https://example.org/n.json", []PublicKey{k1}},
		{"https://203.0.113.5/n.json#" + ks1, "https://203.0.113.5/n.json", []PublicKey{k1}},
		{"https://[2001:db8::1]:8443/n.json#" + ks1, "https://[2001:db8::1]:8443/n.json", []PublicKey{k1}},
		{"http://127.0.0.1:8080/n.json#" + ks1, "http://127.0.0.1:8080/n.json", []PublicKey{k1}},
		{"http://[::1]/n.json#" + ks1, "http://[::1]/n.json", []PublicKey{k1}},
		{"file:///etc/catdrop/nodes.json#" + ks1, "file:///etc/catdrop/nodes.json", []PublicKey{k1}},
		{"/etc/catdrop/nodes.json#" + ks1, "file:///etc/catdrop/nodes.json", []PublicKey{k1}},
		{"./nodes.json#" + ks1, "file://" + filepath.ToSlash(filepath.Join(cwd, "nodes.json")), []PublicKey{k1}},
		{"../x/nodes.json#" + ks1, "file://" + filepath.ToSlash(filepath.Join(filepath.Dir(cwd), "x", "nodes.json")), []PublicKey{k1}},
	}
	for _, tt := range good {
		r, err := ParseRef(tt.in)
		if err != nil {
			t.Errorf("ParseRef(%q): %v", tt.in, err)
			continue
		}
		if r.URL != tt.url || len(r.Keys) != len(tt.keys) {
			t.Errorf("ParseRef(%q) = %q %v, want %q %v", tt.in, r.URL, r.Keys, tt.url, tt.keys)
			continue
		}
		for i := range tt.keys {
			if r.Keys[i] != tt.keys[i] {
				t.Errorf("ParseRef(%q): key %d differs", tt.in, i)
			}
		}
		// String round-trips.
		r2, err := ParseRef(r.String())
		if err != nil || r2.String() != r.String() {
			t.Errorf("String round trip of %q: %q, %v", r.String(), r2.String(), err)
		}
	}

	bad := map[string]string{
		"https://example.org/nodes.json":                  "names no key",
		"https://example.org/nodes.json#":                 "names no key",
		"https://example.org/nodes.json# , ":              "names no key",
		"https://example.org/nodes.json#abc":              "not a registry key",
		"https://example.org/n.json#" + ks1 + ",regkey:x": "malformed",
		"#" + ks1:                                   "no registry URL",
		"http://example.org/n.json#" + ks1:          "loopback",
		"http://localhost/n.json#" + ks1:            "needs a dot",
		"ftp://example.org/n.json#" + ks1:           "only https",
		"https:///n.json#" + ks1:                    "no host",
		"https://user:pw@example.org/n.json#" + ks1: "user info",
		"https://example/n.json#" + ks1:             "needs a dot",
		"https://exa_mple.org/n.json#" + ks1:        "may contain only",
		"https://example.org:0/n.json#" + ks1:       "port",
		"https://example.org:99999/n.json#" + ks1:   "port",
		"file://host/etc/n.json#" + ks1:             "file:///absolute",
		"file:relative.json#" + ks1:                 "neither",
		"example.org/nodes.json#" + ks1:             "neither",
		"nodes.json#" + ks1:                         "neither",
	}
	for in, msg := range bad {
		_, err := ParseRef(in)
		if err == nil || !strings.Contains(err.Error(), msg) {
			t.Errorf("ParseRef(%q): got %v, want an error mentioning %q", in, err, msg)
		}
	}
}
