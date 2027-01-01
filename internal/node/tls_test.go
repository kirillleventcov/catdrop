package node

import (
	"crypto/tls"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/acme"
)

// TestCertFilesReload replaces the certificate files under a running source,
// as a renewal does, and checks the new one is served, and that a broken
// replacement leaves the old one serving.
func TestCertFilesReload(t *testing.T) {
	old := certCheckEvery
	certCheckEvery = 0
	t.Cleanup(func() { certCheckEvery = old })

	// Dev certificates name 127.0.0.1, which will do as the host here.
	dir := t.TempDir()
	certPath, keyPath := filepath.Join(dir, "c.pem"), filepath.Join(dir, "k.pem")
	first, err := makeDevCert(certPath, keyPath)
	if err != nil {
		t.Fatal(err)
	}
	var logged []string
	cf := &certFiles{certPath: certPath, keyPath: keyPath, host: devHost,
		logf: func(f string, a ...any) { logged = append(logged, f) }}
	if err := cf.load(); err != nil {
		t.Fatal(err)
	}
	serial := func() string {
		c, err := cf.getCertificate(nil)
		if err != nil {
			t.Fatal(err)
		}
		return c.Leaf.SerialNumber.String()
	}
	if serial() != first.Leaf.SerialNumber.String() {
		t.Fatal("not serving the first certificate")
	}

	second, err := makeDevCert(certPath, keyPath)
	if err != nil {
		t.Fatal(err)
	}
	// File systems with coarse timestamps could leave the times equal.
	later := time.Now().Add(time.Minute)
	os.Chtimes(certPath, later, later)
	os.Chtimes(keyPath, later, later)
	if serial() != second.Leaf.SerialNumber.String() {
		t.Fatal("a renewed certificate was not picked up")
	}

	// A half-written renewal: the old certificate keeps serving.
	os.WriteFile(certPath, []byte("-----BEGIN CERTIFICATE-----\ngarbage"), 0o644)
	evenLater := later.Add(time.Minute)
	os.Chtimes(certPath, evenLater, evenLater)
	if serial() != second.Leaf.SerialNumber.String() {
		t.Fatal("a broken renewal replaced the working certificate")
	}
	if len(logged) == 0 || !strings.Contains(logged[len(logged)-1], "keeping") {
		t.Errorf("logged %q", logged)
	}
}

func TestDevCertRenewedWhenStale(t *testing.T) {
	dir := t.TempDir()
	a, err := devCertSource(dir)
	if err != nil {
		t.Fatal(err)
	}
	b, err := devCertSource(dir)
	if err != nil {
		t.Fatal(err)
	}
	if a.pin != b.pin {
		t.Error("a fresh dev certificate was replaced")
	}
	// Garbage in place of the key: regenerate rather than fail.
	os.WriteFile(filepath.Join(dir, devKeyFile), []byte("x"), 0o600)
	c, err := devCertSource(dir)
	if err != nil {
		t.Fatal(err)
	}
	if c.pin == a.pin {
		t.Error("an unreadable dev certificate was kept")
	}
}

// TestLogCertErrors: a certificate the node cannot get is said once, not for
// every handshake, and a handshake for another name says nothing.
func TestLogCertErrors(t *testing.T) {
	var lines []string
	get := logCertErrors(func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
		return nil, errors.New("acme: connection refused")
	}, "node.example", func(f string, a ...any) { lines = append(lines, fmt.Sprintf(f, a...)) })

	for _, hi := range []*tls.ClientHelloInfo{
		{ServerName: "scanner.example"},
		{},
		{ServerName: "node.example", SupportedProtos: []string{acme.ALPNProto}},
	} {
		if _, err := get(hi); err == nil {
			t.Error("the error was swallowed")
		}
	}
	if len(lines) != 0 {
		t.Errorf("logged %q for handshakes that are not the node's trouble", lines)
	}
	for range 3 {
		if _, err := get(&tls.ClientHelloInfo{ServerName: "Node.Example."}); err == nil {
			t.Error("the error was swallowed")
		}
	}
	if len(lines) != 1 || !strings.Contains(lines[0], "connection refused") {
		t.Errorf("logged %q, want the reason once", lines)
	}
}
