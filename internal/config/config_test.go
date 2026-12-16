package config

import (
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"testing"
)

func TestLoadMissingIsEmpty(t *testing.T) {
	c, err := Load(filepath.Join(t.TempDir(), "nope.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(c, &Config{}) {
		t.Errorf("got %+v, want an empty configuration", c)
	}
}

func TestSaveLoadRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sub", "config.json")
	want := &Config{
		Relay:       []string{"derp.example.com"},
		Broker:      "https://catdrop.example",
		Registries:  []string{"https://example.org/nodes.json#regkey:abc"},
		Private:     true,
		Hops:        []string{"a.example:8443", "b.example:8443"},
		Via:         "socks5://user:pass@127.0.0.1:9050",
		DownloadDir: "/tmp/in",
	}
	if err := want.Save(path); err != nil {
		t.Fatal(err)
	}
	got, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v, want %+v", got, want)
	}
	if runtime.GOOS != "windows" {
		fi, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if perm := fi.Mode().Perm(); perm != 0o600 {
			t.Errorf("the file is %o, want 600: it can hold proxy credentials", perm)
		}
	}
	// Nothing but the file itself is left behind.
	entries, err := os.ReadDir(filepath.Dir(path))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Errorf("found %d entries beside the config, want only it", len(entries))
	}
}

func TestLoadRejectsGarbage(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(path); err == nil {
		t.Error("a malformed file loaded without an error")
	}
}

func TestSetGet(t *testing.T) {
	c := &Config{}
	for _, tc := range []struct{ key, in, want string }{
		{"relay", " a.example , b.example ", "a.example,b.example"},
		{"relay-region", "/tmp/region.json", "/tmp/region.json"},
		{"broker", "https://catdrop.example", "https://catdrop.example"},
		{"registries", "https://x.example/n.json#regkey:k", "https://x.example/n.json#regkey:k"},
		{"node", "ams1", "ams1"},
		{"private", "true", "true"},
		{"hops", "h1.example,h2.example:8443", "h1.example,h2.example:8443"},
		{"via", "socks5://127.0.0.1:9050", "socks5://127.0.0.1:9050"},
		{"download-dir", "/tmp/in", "/tmp/in"},
		{"ca", "/tmp/ca.pem", "/tmp/ca.pem"},
	} {
		if err := c.Set(tc.key, tc.in); err != nil {
			t.Errorf("Set(%q): %v", tc.key, err)
			continue
		}
		got, err := c.Get(tc.key)
		if err != nil || got != tc.want {
			t.Errorf("Get(%q) = %q, %v; want %q", tc.key, got, err, tc.want)
		}
	}
	if len(Keys()) != 10 {
		t.Errorf("the table above covers 10 settings and Keys lists %d; test the new one", len(Keys()))
	}

	// An empty value clears.
	for _, k := range Keys() {
		if err := c.Set(k, ""); err != nil {
			t.Errorf("clearing %q: %v", k, err)
		}
	}
	if !reflect.DeepEqual(c, &Config{}) {
		t.Errorf("after clearing everything: %+v", c)
	}
}

func TestSetRejects(t *testing.T) {
	c := &Config{}
	if err := c.Set("no-such", "x"); err == nil {
		t.Error("an unknown setting was accepted")
	}
	if _, err := c.Get("no-such"); err == nil {
		t.Error("an unknown setting was read")
	}
	if err := c.Set("private", "maybe"); err == nil {
		t.Error("private accepted a value that is not a boolean")
	}
	for _, k := range Keys() {
		if Help(k) == "" {
			t.Errorf("setting %q has no description", k)
		}
	}
}
