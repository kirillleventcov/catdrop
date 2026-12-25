package engine

import (
	"context"
	"encoding/pem"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kirillleventcov/catdrop/internal/registry"
	"github.com/kirillleventcov/catdrop/internal/via/viatest"
)

// listServer serves a signed list of one node, over TLS and under a name that
// only the CA file it returns vouches for. port is where both it and the
// node's relay listen.
func listServer(t *testing.T) (ref, caFile, port string) {
	t.Helper()
	priv, err := registry.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	var doc []byte
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write(doc) }))
	t.Cleanup(srv.Close)
	_, port, _ = net.SplitHostPort(srv.Listener.Addr().String())

	now := time.Now()
	doc, err = registry.Sign(&registry.List{
		V: registry.Version, Name: "test", Issued: now, Expires: now.Add(24 * time.Hour),
		Nodes: []registry.Node{{Name: "alpha", Operator: "Alpha", Relay: "example.com:" + port}},
	}, priv)
	if err != nil {
		t.Fatal(err)
	}
	caFile = filepath.Join(t.TempDir(), "ca.pem")
	b := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
	if err := os.WriteFile(caFile, b, 0o600); err != nil {
		t.Fatal(err)
	}
	return "https://example.com:" + port + "/nodes.json#" + priv.Public().String(), caFile, port
}

// TestNodesGoThroughTheProxy: looking at the lists and timing their relays
// takes the proxy that is set, names and all, and trusts the CA file. Both
// used to go straight out, and to give away the address the proxy hides.
func TestNodesGoThroughTheProxy(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	ref, ca, port := listServer(t)
	// Nobody but the proxy knows this name for the test's server.
	socks := viatest.NewSOCKS5(t, map[string]netip.Addr{"example.com": netip.MustParseAddr("127.0.0.1")})
	n := Network{Registries: []string{ref}, Via: socks.URL(), CA: ca}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	nodes, err := n.Nodes(ctx, true, t.Logf)
	if err != nil {
		t.Fatal(err)
	}
	if len(nodes) != 1 || nodes[0].Name != "alpha" {
		t.Fatalf("nodes are %+v", nodes)
	}
	fetched := len(socks.Resolved())
	if fetched == 0 {
		t.Fatal("the list was fetched past the proxy")
	}

	res, err := n.TimeNodes(ctx, nodes)
	if err != nil {
		t.Fatal(err)
	}
	if len(res) != 1 || res[0].Err != nil {
		t.Errorf("timing gave %+v", res)
	}
	if len(socks.Resolved()) == fetched {
		t.Errorf("the relay at port %s was timed past the proxy", port)
	}
}

// TestNodesProxyMistake: a proxy that makes no sense stops the request. It
// must not fall back to one from this machine's own address.
func TestNodesProxyMistake(t *testing.T) {
	n := Network{Registries: []string{"https://example.com/n#x"}, Via: "carrier-pigeon://coop"}
	if _, err := n.Nodes(context.Background(), true, t.Logf); err == nil || strings.Contains(err.Error(), "registry") {
		t.Errorf("Nodes with a bad proxy: %v", err)
	}
	if _, err := n.TimeNodes(context.Background(), nil); err == nil {
		t.Error("TimeNodes with a bad proxy did not fail")
	}
}
