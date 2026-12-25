package ui

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/kirillleventcov/catdrop/internal/config"
	"github.com/kirillleventcov/catdrop/internal/engine"
	"github.com/kirillleventcov/catdrop/internal/hop"
	"github.com/kirillleventcov/catdrop/internal/registry"
	"github.com/kirillleventcov/catdrop/internal/via"
)

// settingsView is the saved settings as the page shows them.
type settingsView struct {
	ConfigPath  string         `json:"config_path"`
	Relay       string         `json:"relay"`
	RelayRegion string         `json:"relay_region"`
	Broker      string         `json:"broker"`
	CA          string         `json:"ca"`
	DownloadDir string         `json:"download_dir"`
	Private     bool           `json:"private"`
	Registries  []registryView `json:"registries"`

	Node string `json:"node"`
	Hops string `json:"hops"`
	Via  string `json:"via"`

	// EffectiveDownloadDir is where a download goes when nobody says.
	EffectiveDownloadDir string `json:"effective_download_dir"`
	Home                 string `json:"home"`
	// Ready says there is somewhere to meet: a relay or a registry.
	Ready bool `json:"ready"`
	// Dialogs says the system's file dialogs may be used.
	Dialogs bool `json:"dialogs"`
}

type registryView struct {
	URL     string `json:"url"`
	Address string `json:"address"`
}

// registries returns the registries in force: the saved ones, or the ones
// this build came with when none are saved.
func (s *Server) registries(cfg *config.Config) []string {
	if len(cfg.Registries) > 0 {
		return cfg.Registries
	}
	return s.opts.DefaultRegistries
}

func (s *Server) loadSettings() (*config.Config, error) {
	return config.Load(s.opts.ConfigPath)
}

func (s *Server) view(cfg *config.Config) settingsView {
	home, _ := os.UserHomeDir()
	v := settingsView{
		ConfigPath:  s.opts.ConfigPath,
		Relay:       strings.Join(cfg.Relay, ", "),
		RelayRegion: cfg.RelayRegion,
		Broker:      cfg.Broker,
		CA:          cfg.CA,
		DownloadDir: cfg.DownloadDir,
		Private:     cfg.Private,
		Registries:  []registryView{},
		Node:        cfg.Node,
		Hops:        strings.Join(cfg.Hops, ", "),
		Via:         cfg.Via,
		Home:        home,
		Ready:       len(cfg.Relay) > 0 || cfg.RelayRegion != "" || len(s.registries(cfg)) > 0,
		Dialogs:     !s.opts.NoDialogs,
	}
	for _, r := range s.registries(cfg) {
		rv := registryView{URL: r, Address: r}
		if ref, err := registry.ParseRef(r); err == nil {
			rv.URL = ref.URL
		}
		v.Registries = append(v.Registries, rv)
	}
	v.EffectiveDownloadDir = defaultDownloadDir(cfg)
	return v
}

// defaultDownloadDir is the saved download folder, or else the user's
// Downloads folder, or else their home folder.
func defaultDownloadDir(cfg *config.Config) string {
	if cfg.DownloadDir != "" {
		return cfg.DownloadDir
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	if fi, err := os.Stat(filepath.Join(home, "Downloads")); err == nil && fi.IsDir() {
		return filepath.Join(home, "Downloads")
	}
	return home
}

func (s *Server) handleGetSettings(w http.ResponseWriter, r *http.Request) {
	s.settingsMu.Lock()
	defer s.settingsMu.Unlock()
	cfg, err := s.loadSettings()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not read the settings: "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, s.view(cfg))
}

// settingsRequest changes the settings it names and leaves the rest.
type settingsRequest struct {
	Relay       *string `json:"relay"`
	RelayRegion *string `json:"relay_region"`
	Broker      *string `json:"broker"`
	CA          *string `json:"ca"`
	DownloadDir *string `json:"download_dir"`
	Private     *bool   `json:"private"`
	Node        *string `json:"node"`
	Hops        *string `json:"hops"`
	Via         *string `json:"via"`
}

// fieldError names the setting a problem is with, so the page can show it
// beside that field.
type fieldError struct {
	field, msg string
}

func (e *fieldError) Error() string { return e.msg }

func (s *Server) handleSetSettings(w http.ResponseWriter, r *http.Request) {
	var req settingsRequest
	if !readJSON(w, r, &req) {
		return
	}
	s.settingsMu.Lock()
	defer s.settingsMu.Unlock()
	cfg, err := s.loadSettings()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not read the settings: "+err.Error())
		return
	}
	if err := applySettings(cfg, req); err != nil {
		var fe *fieldError
		if errors.As(err, &fe) {
			writeField(w, fe.field, fe.msg)
			return
		}
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := cfg.Save(s.opts.ConfigPath); err != nil {
		writeError(w, http.StatusInternalServerError, "could not save the settings: "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, s.view(cfg))
}

// writeField refuses a request because of one field, and names it.
func writeField(w http.ResponseWriter, field, msg string) {
	writeJSON(w, http.StatusBadRequest, map[string]string{"error": sentence(msg), "field": field})
}

func applySettings(cfg *config.Config, req settingsRequest) error {
	if req.Relay != nil {
		v := strings.TrimSpace(*req.Relay)
		for _, h := range strings.Split(v, ",") {
			h = strings.TrimSpace(h)
			if h == "" {
				continue
			}
			if strings.Contains(h, "://") || strings.ContainsAny(h, "/ \t") {
				return &fieldError{"relay", "give just the relay's hostname, such as derp.example.com"}
			}
		}
		cfg.Set("relay", v)
	}
	if req.RelayRegion != nil {
		v := strings.TrimSpace(*req.RelayRegion)
		if v != "" {
			p, err := expandPath(v)
			if err != nil {
				return &fieldError{"relay_region", err.Error()}
			}
			b, err := os.ReadFile(p)
			if err != nil {
				return &fieldError{"relay_region", "could not read " + p + ": " + describeStatError(err)}
			}
			if !json.Valid(b) {
				return &fieldError{"relay_region", p + " is not a relay region file: it is not JSON"}
			}
			v = p
		}
		cfg.Set("relay-region", v)
	}
	if len(cfg.Relay) > 0 && cfg.RelayRegion != "" {
		return &fieldError{"relay", "use either a relay's hostname or a relay region file, not both; clear one of them"}
	}
	if req.Broker != nil {
		v := strings.TrimSpace(*req.Broker)
		if v != "" && v != "none" {
			if err := checkBroker(v); err != nil {
				return &fieldError{"broker", err.Error()}
			}
			v = strings.TrimSuffix(v, "/")
		}
		cfg.Set("broker", v)
	}
	if req.CA != nil {
		v := strings.TrimSpace(*req.CA)
		if v != "" {
			p, err := expandPath(v)
			if err != nil {
				return &fieldError{"ca", err.Error()}
			}
			b, err := os.ReadFile(p)
			if err != nil {
				return &fieldError{"ca", "could not read " + p + ": " + describeStatError(err)}
			}
			if !x509.NewCertPool().AppendCertsFromPEM(b) {
				return &fieldError{"ca", p + " holds no certificate"}
			}
			v = p
		}
		cfg.Set("ca", v)
	}
	if req.DownloadDir != nil {
		v := strings.TrimSpace(*req.DownloadDir)
		if v != "" {
			p, err := expandPath(v)
			if err != nil {
				return &fieldError{"download_dir", err.Error()}
			}
			fi, err := os.Stat(p)
			if err != nil {
				return &fieldError{"download_dir", p + ": " + describeStatError(err)}
			}
			if !fi.IsDir() {
				return &fieldError{"download_dir", p + " is a file, not a folder"}
			}
			v = p
		}
		cfg.Set("download-dir", v)
	}
	if req.Private != nil {
		cfg.Private = *req.Private
	}
	if req.Node != nil {
		cfg.Set("node", *req.Node)
	}
	if req.Hops != nil {
		v := strings.TrimSpace(*req.Hops)
		if v != "" {
			if _, err := hop.ParseList(v); err != nil {
				return &fieldError{"hops", "give the hops' hostnames in order, with commas between them, such as hop1.example, hop2.example"}
			}
		}
		cfg.Set("hops", v)
	}
	if req.Via != nil {
		v := strings.TrimSpace(*req.Via)
		if v != "" {
			if _, err := via.Parse(v); err != nil {
				return &fieldError{"via", "give the proxy's address, such as socks5://127.0.0.1:9050 for Tor"}
			}
		}
		cfg.Set("via", v)
	}
	return nil
}

func checkBroker(v string) error {
	u, err := url.Parse(v)
	if err != nil || u.Host == "" || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" || u.User != nil {
		return errors.New("give the address where short links are kept, such as https://catdrop.example")
	}
	switch u.Scheme {
	case "https":
		return nil
	case "http":
		if ip := net.ParseIP(u.Hostname()); ip != nil && ip.IsLoopback() {
			return nil
		}
	}
	return errors.New("the address must start with https://")
}

type registryRequest struct {
	Address string `json:"address"`
}

// handleAddRegistry trusts a registry, after fetching and verifying it, as
// 'catdrop nodes add' does, so a mistyped key is caught now rather than as a
// warning on every later transfer.
func (s *Server) handleAddRegistry(w http.ResponseWriter, r *http.Request) {
	var req registryRequest
	if !readJSON(w, r, &req) {
		return
	}
	address := strings.TrimSpace(req.Address)
	ref, err := registry.ParseRef(address)
	if err != nil {
		msg := "that is not the address of a list of relays: " + trimPrefix(err.Error())
		if !strings.Contains(address, "#") || strings.Contains(err.Error(), "names no key") {
			msg = "that address is missing its key. A list's address ends with #regkey: and a key; copy all of it"
		}
		writeError(w, http.StatusBadRequest, msg)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	var warnings []string
	have, err := s.loadSettings()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not read the settings: "+err.Error())
		return
	}
	n := engine.Network{Registries: []string{ref.String()}, Via: have.Via, CA: have.CA}
	nodes, err := n.Nodes(ctx, true, func(format string, a ...any) {
		warnings = append(warnings, fmt.Sprintf(format, a...))
	})
	if err != nil {
		msg := trimPrefix(err.Error())
		if len(warnings) > 0 {
			msg = warnings[len(warnings)-1]
		}
		writeError(w, http.StatusBadGateway, "could not use that registry: "+msg)
		return
	}

	s.settingsMu.Lock()
	defer s.settingsMu.Unlock()
	cfg, err := s.loadSettings()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not read the settings: "+err.Error())
		return
	}
	// Adding to the registries the build came with keeps them: they are
	// written out with the new one, where they can be seen and removed.
	cfg.Registries = append([]string(nil), s.registries(cfg)...)
	for i, have := range cfg.Registries {
		if old, err := registry.ParseRef(have); err == nil && old.URL == ref.URL {
			cfg.Registries = append(cfg.Registries[:i], cfg.Registries[i+1:]...)
			break
		}
	}
	cfg.Registries = append(cfg.Registries, ref.String())
	if err := cfg.Save(s.opts.ConfigPath); err != nil {
		writeError(w, http.StatusInternalServerError, "could not save the settings: "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"settings": s.view(cfg), "nodes": len(nodes)})
}

type removeRegistryRequest struct {
	URL string `json:"url"`
}

func (s *Server) handleRemoveRegistry(w http.ResponseWriter, r *http.Request) {
	var req removeRegistryRequest
	if !readJSON(w, r, &req) {
		return
	}
	s.settingsMu.Lock()
	defer s.settingsMu.Unlock()
	cfg, err := s.loadSettings()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not read the settings: "+err.Error())
		return
	}
	kept := cfg.Registries[:0]
	for _, have := range cfg.Registries {
		u := have
		if ref, err := registry.ParseRef(have); err == nil {
			u = ref.URL
		}
		if u != req.URL && have != req.URL {
			kept = append(kept, have)
		}
	}
	if len(kept) == len(cfg.Registries) {
		writeError(w, http.StatusNotFound, "that registry is not in the settings")
		return
	}
	cfg.Registries = kept
	if err := cfg.Save(s.opts.ConfigPath); err != nil {
		writeError(w, http.StatusInternalServerError, "could not save the settings: "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, s.view(cfg))
}

type nodeView struct {
	Name       string `json:"name"`
	Operator   string `json:"operator"`
	Country    string `json:"country,omitempty"`
	Relay      string `json:"relay"`
	Hop        bool   `json:"hop"`
	ShortLinks bool   `json:"short_links"`
	// LatencyMS is how long the relay took to answer, when that was asked
	// for; Silent says it did not.
	LatencyMS int64 `json:"latency_ms,omitempty"`
	Silent    bool  `json:"silent,omitempty"`
}

// handleNodes lists the public nodes the registries offer. ?refresh=1
// fetches every registry again instead of using what is kept, and measures how
// long each relay takes to answer.
func (s *Server) handleNodes(w http.ResponseWriter, r *http.Request) {
	s.settingsMu.Lock()
	cfg, err := s.loadSettings()
	s.settingsMu.Unlock()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not read the settings: "+err.Error())
		return
	}
	out := struct {
		Nodes []nodeView `json:"nodes"`
		// Untimed says the relays were not asked to answer, because that
		// would show them the address that Private is set to hide.
		Untimed  bool     `json:"untimed,omitempty"`
		Warnings []string `json:"warnings,omitempty"`
		Error    string   `json:"error,omitempty"`
	}{Nodes: []nodeView{}}
	refs := s.registries(cfg)
	if len(refs) == 0 {
		writeJSON(w, http.StatusOK, out)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	refresh := r.URL.Query().Get("refresh") == "1"
	n := engine.Network{Registries: refs, Via: cfg.Via, CA: cfg.CA}
	nodes, err := n.Nodes(ctx, refresh, func(format string, a ...any) {
		out.Warnings = append(out.Warnings, fmt.Sprintf(format, a...))
	})
	if err != nil {
		out.Error = trimPrefix(err.Error())
	}
	sort.Slice(nodes, func(i, j int) bool { return nodes[i].Name < nodes[j].Name })
	for _, node := range nodes {
		out.Nodes = append(out.Nodes, nodeView{Name: node.Name, Operator: node.Operator, Country: node.Country,
			Relay: node.RelayAddr(), Hop: node.Hop != "", ShortLinks: node.Broker != ""})
	}
	out.Untimed = refresh && cfg.Private && cfg.Via == ""
	if refresh && !out.Untimed {
		results, _ := n.TimeNodes(ctx, nodes) // a proxy it cannot use has failed Nodes already
		for i, res := range results {
			if res.Err != nil {
				out.Nodes[i].Silent = true
			} else {
				out.Nodes[i].LatencyMS = max(1, res.Latency.Round(time.Millisecond).Milliseconds())
			}
		}
	}
	writeJSON(w, http.StatusOK, out)
}

// handleKey returns this machine's public key, for giving to somebody who
// wants to send to nobody else. As with 'catdrop key', it is made on first use.
func (s *Server) handleKey(w http.ResponseWriter, r *http.Request) {
	id, _, err := engine.LoadOrCreateIdentity(s.opts.IdentityPath)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not read this computer's key: "+trimPrefix(err.Error()))
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"key": string(id.PeerKey())})
}

// trimPrefix drops the "package: " the lower layers start errors with.
func trimPrefix(msg string) string {
	for _, p := range []string{"engine: ", "registry: "} {
		msg = strings.TrimPrefix(msg, p)
	}
	return msg
}
