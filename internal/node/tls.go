package node

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/acme"
	"golang.org/x/crypto/acme/autocert"
	"tailscale.com/atomicfile"
)

// Files in the data directory.
const (
	relayKeyFile = "relay.key"    // the relay's node key, derper's format
	devCertFile  = "dev-cert.pem" // dev mode's self-signed certificate
	devKeyFile   = "dev-key.pem"  // and its key
	regionFile   = "region.json"  // dev mode's region, pinning the certificate
	acmeDir      = "acme"         // autocert's cache
	devHost      = "127.0.0.1"    // the only name a dev node answers to
	devLifetime  = 365 * 24 * time.Hour
	// devRenewBefore regenerates a dev certificate this long before it
	// expires, so a dev node never starts on one about to lapse.
	devRenewBefore = 30 * 24 * time.Hour
)

// certSource is where a node's certificate comes from.
type certSource struct {
	// get returns the certificate for a handshake.
	get func(*tls.ClientHelloInfo) (*tls.Certificate, error)
	// acme is set in ACME mode, for its HTTP challenge handler.
	acme *autocert.Manager
	// pin is the dev certificate's "sha256-raw:<hex>" CertName, which
	// native clients check instead of a chain.
	pin string
	// devCert is the dev certificate's path.
	devCert string
}

// newCertSource sets up the certificate for cfg's TLS mode.
func newCertSource(cfg *Config, logf func(string, ...any)) (*certSource, error) {
	switch {
	case cfg.Dev:
		return devCertSource(cfg.DataDir)
	case cfg.ACME:
		m := &autocert.Manager{
			Prompt: autocert.AcceptTOS,
			// Only the node's own name: without this, anyone pointing a
			// name at the node could make it request certificates, and
			// burn its rate limit at the CA.
			HostPolicy: autocert.HostWhitelist(cfg.Hostname),
			Cache:      autocert.DirCache(filepath.Join(cfg.DataDir, acmeDir)),
			Email:      cfg.ACMEEmail,
		}
		if cfg.ACMEDirectoryURL != "" {
			m.Client = &acme.Client{DirectoryURL: cfg.ACMEDirectoryURL}
		}
		return &certSource{get: logCertErrors(m.GetCertificate, cfg.Hostname, logf), acme: m}, nil
	default:
		cf := &certFiles{certPath: cfg.CertFile, keyPath: cfg.KeyFile, host: cfg.Hostname, logf: logf}
		if err := cf.load(); err != nil {
			return nil, err
		}
		return &certSource{get: cf.getCertificate}, nil
	}
}

// certErrorEvery is how often a certificate that cannot be had is logged:
// autocert fails every handshake until its next try, a minute later.
const certErrorEvery = time.Minute

// logCertErrors logs why there is no certificate for host. Otherwise that
// reaches only the HTTP server's error log, which is dropped because it names
// clients, and an operator whose port 443 is firewalled off is told nothing.
//
// Handshakes for other names are not the node's trouble, and what they ask
// for came from a client, so they are left out.
func logCertErrors(get func(*tls.ClientHelloInfo) (*tls.Certificate, error), host string, logf func(string, ...any)) func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	var mu sync.Mutex
	var last time.Time
	return func(hi *tls.ClientHelloInfo) (*tls.Certificate, error) {
		cert, err := get(hi)
		if err == nil || !strings.EqualFold(strings.TrimSuffix(hi.ServerName, "."), host) ||
			slices.Contains(hi.SupportedProtos, acme.ALPNProto) {
			return cert, err
		}
		mu.Lock()
		due := last.IsZero() || time.Since(last) >= certErrorEvery
		if due {
			last = time.Now()
		}
		mu.Unlock()
		if due {
			logf("WARNING: no certificate for %s, so nothing can connect: %v", host, err)
		}
		return nil, err
	}
}

// certFiles serves a certificate from files, rereading them when they
// change, so that a renewal by certbot or the like takes effect without a
// restart.
type certFiles struct {
	certPath, keyPath string
	host              string
	logf              func(string, ...any)

	mu      sync.Mutex
	cert    *tls.Certificate
	stamp   [2]time.Time // modification times of what cert was read from
	checked time.Time
}

// certCheckEvery is how often the files are checked for a change.
var certCheckEvery = time.Minute

func (cf *certFiles) stat() ([2]time.Time, error) {
	var st [2]time.Time
	for i, p := range []string{cf.certPath, cf.keyPath} {
		fi, err := os.Stat(p)
		if err != nil {
			return st, err
		}
		st[i] = fi.ModTime()
	}
	return st, nil
}

// load reads the files and checks the certificate names the node.
func (cf *certFiles) load() error {
	st, err := cf.stat()
	if err != nil {
		return fmt.Errorf("node: %w", err)
	}
	cert, err := tls.LoadX509KeyPair(cf.certPath, cf.keyPath)
	if err != nil {
		return fmt.Errorf("node: loading the certificate: %w", err)
	}
	leaf, err := x509.ParseCertificate(cert.Certificate[0])
	if err != nil {
		return fmt.Errorf("node: parsing the certificate: %w", err)
	}
	if err := leaf.VerifyHostname(cf.host); err != nil {
		return fmt.Errorf("node: the certificate in %s does not name %s: %w", cf.certPath, cf.host, err)
	}
	cert.Leaf = leaf
	cf.mu.Lock()
	cf.cert, cf.stamp, cf.checked = &cert, st, time.Now()
	cf.mu.Unlock()
	return nil
}

func (cf *certFiles) getCertificate(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	cf.mu.Lock()
	due := time.Since(cf.checked) >= certCheckEvery
	if due {
		cf.checked = time.Now()
	}
	stamp := cf.stamp
	cf.mu.Unlock()
	if due {
		if st, err := cf.stat(); err == nil && st != stamp {
			// A renewal may be caught half written; the old certificate
			// keeps serving until both files load and match.
			if err := cf.load(); err != nil {
				cf.logf("keeping the current certificate: %v", err)
			} else {
				cf.logf("reloaded the certificate from %s", cf.certPath)
			}
		}
	}
	cf.mu.Lock()
	defer cf.mu.Unlock()
	return cf.cert, nil
}

// devCertSource loads the dev certificate from dataDir, or makes one. It is
// kept rather than made fresh on every start so that a region file pinning
// it stays valid across restarts.
func devCertSource(dataDir string) (*certSource, error) {
	certPath, keyPath := filepath.Join(dataDir, devCertFile), filepath.Join(dataDir, devKeyFile)
	cert, err := tls.LoadX509KeyPair(certPath, keyPath)
	if err == nil {
		cert.Leaf, err = x509.ParseCertificate(cert.Certificate[0])
	}
	if err == nil && (cert.Leaf.VerifyHostname(devHost) != nil ||
		time.Until(cert.Leaf.NotAfter) < devRenewBefore) {
		err = errors.New("stale")
	}
	if err != nil {
		if cert, err = makeDevCert(certPath, keyPath); err != nil {
			return nil, err
		}
	}
	sum := sha256.Sum256(cert.Leaf.Raw)
	return &certSource{
		get:     func(*tls.ClientHelloInfo) (*tls.Certificate, error) { return &cert, nil },
		pin:     "sha256-raw:" + hex.EncodeToString(sum[:]),
		devCert: certPath,
	}, nil
}

// makeDevCert writes a self-signed certificate for 127.0.0.1, as
// scripts/local-relay.sh mints with openssl.
func makeDevCert(certPath, keyPath string) (tls.Certificate, error) {
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return tls.Certificate{}, err
	}
	now := time.Now()
	tmpl := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: devHost},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(devLifetime),
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IPAddresses:           []net.IP{net.ParseIP(devHost)},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		return tls.Certificate{}, err
	}
	keyDER, err := x509.MarshalECPrivateKey(priv)
	if err != nil {
		return tls.Certificate{}, err
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	// The key first: a certificate on disk without its key would be
	// reloaded next time and fail.
	if err := atomicfile.WriteFile(keyPath, keyPEM, 0o600); err != nil {
		return tls.Certificate{}, fmt.Errorf("node: writing the dev key: %w", err)
	}
	if err := atomicfile.WriteFile(certPath, certPEM, 0o644); err != nil {
		return tls.Certificate{}, fmt.Errorf("node: writing the dev certificate: %w", err)
	}
	cert, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return tls.Certificate{}, err
	}
	cert.Leaf, err = x509.ParseCertificate(der)
	return cert, err
}
