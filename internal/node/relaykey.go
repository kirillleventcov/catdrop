package node

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"

	"tailscale.com/atomicfile"
	"tailscale.com/types/key"
)

// relayConfig is the relay key file, in the format derper keeps in its -c
// file, so an operator moving from derper can bring the relay's key along.
type relayConfig struct {
	PrivateKey key.NodePrivate
}

// loadRelayKey reads the relay's key from path, or makes one and writes it
// there. The key is the relay's identity in the DERP handshake, which every
// client encrypts its first frame to; keeping it, as derper does, means a
// restart does not turn the relay into a stranger.
func loadRelayKey(path string, logf func(string, ...any)) (key.NodePrivate, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		cfg := relayConfig{PrivateKey: key.NewNode()}
		b, err := json.MarshalIndent(cfg, "", "\t")
		if err != nil {
			return key.NodePrivate{}, err
		}
		if err := atomicfile.WriteFile(path, b, 0o600); err != nil {
			return key.NodePrivate{}, fmt.Errorf("node: writing the relay key: %w", err)
		}
		return cfg.PrivateKey, nil
	}
	if err != nil {
		return key.NodePrivate{}, fmt.Errorf("node: reading the relay key: %w", err)
	}
	var cfg relayConfig
	if err := json.Unmarshal(b, &cfg); err != nil {
		return key.NodePrivate{}, fmt.Errorf("node: parsing the relay key %s: %w", path, err)
	}
	if cfg.PrivateKey.IsZero() {
		return key.NodePrivate{}, fmt.Errorf("node: the relay key file %s holds no key", path)
	}
	if fi, err := os.Stat(path); err == nil && fi.Mode().Perm()&0o077 != 0 {
		logf("WARNING: %s is readable by other users (mode %v); chmod 600 it", path, fi.Mode().Perm())
	}
	return cfg.PrivateKey, nil
}
