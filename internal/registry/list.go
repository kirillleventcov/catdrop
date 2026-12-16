package registry

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// Version is the list format version this package reads and writes.
const Version = 1

const (
	// MaxDocSize caps a signed registry document. Fetch and the cache refuse
	// anything larger, so a hostile server cannot make a client buffer an
	// unbounded body.
	MaxDocSize = 1 << 20

	// MaxNodes caps the nodes in one list.
	MaxNodes = 4096

	// DefaultRelayPort is the port a relay is reached on when Relay names
	// none: DERP runs over HTTPS.
	DefaultRelayPort = 443

	// DefaultSTUNPort is the STUN port a node offers when STUNPort is 0.
	DefaultSTUNPort = 3478

	// MaxClockSkew is how far in the future a list's Issued time may be
	// before Verify refuses it. It forgives a client clock that runs a little
	// slow, without letting a list issued for next month in.
	MaxClockSkew = 24 * time.Hour

	// MaxValidity is the longest a list may be valid for, from Issued to
	// Expires. A registry that could sign a list good for years would let
	// anyone who can interfere with a client's connection keep serving it
	// that list long after nodes in it have gone, or gone bad: rollback
	// protection only compares against what a client has already seen.
	MaxValidity = 90 * 24 * time.Hour

	// RefreshAfter is the age after which a caller should try to fetch a
	// fresh copy of a cached list. See Cache.Stale.
	RefreshAfter = 6 * time.Hour

	maxNodeName = 32
	maxText     = 64
)

var (
	// ErrInvalid wraps every error that says a list breaks a format rule.
	ErrInvalid = errors.New("registry: invalid node list")

	// ErrVersion means the list is in a format version this build does not
	// read. A newer catdrop may.
	ErrVersion = errors.New("registry: unsupported node list version")
)

// Node is one public node, run by one operator.
//
// Every field a client acts on is a bare host, a host:port or a URL origin:
// nothing in a node can carry a path, a query or credentials to a client.
type Node struct {
	// Name identifies the node within its list: 1 to 32 of a-z, 0-9 and
	// '-', not starting with '-' (it is typed as a command-line argument).
	Name string `json:"name"`

	// Operator says who runs the node, in free text of 1 to 64 printable
	// bytes. Two nodes with the same operator, compared without regard to
	// case or surrounding space, are treated as one party when hops are
	// chosen. It is the registry maintainer's word, not something software
	// can check.
	Operator string `json:"operator"`

	// Country is where the node is, as an upper-case ISO 3166-1 alpha-2 code.
	// It is optional and, like Operator, self-declared.
	Country string `json:"country,omitempty"`

	// Relay is the node's DERP relay over TLS: "host" or "host:port", the
	// port defaulting to DefaultRelayPort.
	Relay string `json:"relay"`

	// STUNPort is the relay's STUN port: 0 means DefaultSTUNPort and -1
	// means the node offers no STUN.
	STUNPort int `json:"stun_port,omitempty"`

	// Hop is the node's hop forwarder as "host:port", the port required
	// because a hop beside a relay cannot have 443. Empty if the node runs
	// no hop.
	Hop string `json:"hop,omitempty"`

	// Broker is the base URL of the node's invitation broker, an https://
	// origin with at most a trailing '/'. Empty if the node runs none.
	// http:// is accepted only for a loopback IP address, for local
	// development.
	Broker string `json:"broker,omitempty"`
}

// List is the signed content of a registry document.
type List struct {
	// V is the format version, Version.
	V int `json:"v"`

	// Name is a human label for the registry, 1 to 64 printable bytes.
	Name string `json:"name"`

	// Issued is when the list was signed. A client never accepts a list
	// issued earlier than one it already holds from the same registry.
	Issued time.Time `json:"issued"`

	// Expires is when the list stops being valid. It bounds how long
	// whoever serves the file can keep feeding clients a stale list.
	Expires time.Time `json:"expires"`

	// Nodes are the nodes, 1 to MaxNodes of them, with unique names.
	Nodes []Node `json:"nodes"`
}

// Validate checks every format rule a list has to meet. Sign and Verify
// both apply it, so a list that fails it can be neither published nor
// accepted.
func (l *List) Validate() error {
	if l == nil {
		return fmt.Errorf("%w: no list", ErrInvalid)
	}
	if l.V != Version {
		return fmt.Errorf("%w: version %d, this build reads %d", ErrVersion, l.V, Version)
	}
	if err := checkText(l.Name); err != nil {
		return fmt.Errorf("%w: name %q: %v", ErrInvalid, l.Name, err)
	}
	if l.Issued.IsZero() || l.Expires.IsZero() {
		return fmt.Errorf("%w: issued and expires are both required", ErrInvalid)
	}
	if !l.Expires.After(l.Issued) {
		return fmt.Errorf("%w: expires (%s) is not after issued (%s)", ErrInvalid,
			l.Expires.Format(time.RFC3339), l.Issued.Format(time.RFC3339))
	}
	if l.Expires.Sub(l.Issued) > MaxValidity {
		return fmt.Errorf("%w: valid for %s, the most a list may be is %d days", ErrInvalid,
			l.Expires.Sub(l.Issued).Round(time.Hour), int(MaxValidity.Hours()/24))
	}
	if len(l.Nodes) == 0 {
		return fmt.Errorf("%w: no nodes", ErrInvalid)
	}
	if len(l.Nodes) > MaxNodes {
		return fmt.Errorf("%w: %d nodes, the cap is %d", ErrInvalid, len(l.Nodes), MaxNodes)
	}

	names := make(map[string]bool, len(l.Nodes))
	// owner maps each relay or hop host to the node that claims it. Two
	// nodes sharing a machine would look like two parties when hops are
	// chosen, so a host belongs to one node. Brokers are exempt: several
	// nodes may well point at one shared broker. So are loopback addresses,
	// which only ever name a test network on the machine reading the list,
	// where every node is necessarily on the one host.
	owner := make(map[string]string, len(l.Nodes))
	for i, n := range l.Nodes {
		if err := n.validate(); err != nil {
			return fmt.Errorf("%w: node %d (%q): %v", ErrInvalid, i, n.Name, err)
		}
		if names[n.Name] {
			return fmt.Errorf("%w: node name %q appears twice", ErrInvalid, n.Name)
		}
		names[n.Name] = true

		hosts := []string{mustHost(n.Relay)}
		if n.Hop != "" {
			hosts = append(hosts, mustHost(n.Hop))
		}
		for _, h := range hosts {
			if isLoopbackIP(h) {
				continue
			}
			if o, ok := owner[h]; ok && o != n.Name {
				return fmt.Errorf("%w: host %q is claimed by both node %q and node %q",
					ErrInvalid, h, o, n.Name)
			}
			owner[h] = n.Name
		}
	}
	return nil
}

// Validate reports whether n could be an entry in a list: what a node
// operator checks before sending an entry to a registry's maintainer.
func (n Node) Validate() error {
	if err := n.validate(); err != nil {
		return fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	return nil
}

// NameFromHost makes a node name out of a hostname: lower case, with
// everything that is not a letter or a digit turned into '-', cut to the
// longest a name may be. "relay.example.org" becomes "relay-example-org". It
// returns "" for a host nothing can be made of.
func NameFromHost(host string) string {
	var b strings.Builder
	for _, c := range strings.ToLower(host) {
		switch {
		case c >= 'a' && c <= 'z', c >= '0' && c <= '9':
			b.WriteRune(c)
		case b.Len() > 0 && !strings.HasSuffix(b.String(), "-"):
			b.WriteByte('-')
		}
	}
	name := b.String()
	if len(name) > maxNodeName {
		name = name[:maxNodeName]
	}
	return strings.TrimRight(name, "-")
}

func (n Node) validate() error {
	if !validNodeName(n.Name) {
		return errors.New("name must be 1 to 32 of a-z, 0-9 and '-', not starting with '-'")
	}
	if err := checkText(n.Operator); err != nil {
		return fmt.Errorf("operator %q: %v", n.Operator, err)
	}
	if n.Country != "" && !validCountry(n.Country) {
		return fmt.Errorf("country %q is not an upper-case two-letter code", n.Country)
	}
	if _, _, err := parseAddr(n.Relay, false); err != nil {
		return fmt.Errorf("relay %q: %v", n.Relay, err)
	}
	if n.STUNPort < -1 || n.STUNPort > 65535 {
		return fmt.Errorf("stun_port %d is out of range", n.STUNPort)
	}
	if n.Hop != "" {
		if _, _, err := parseAddr(n.Hop, true); err != nil {
			return fmt.Errorf("hop %q: %v", n.Hop, err)
		}
	}
	if n.Broker != "" {
		if _, _, err := parseBroker(n.Broker); err != nil {
			return fmt.Errorf("broker %q: %v", n.Broker, err)
		}
	}
	return nil
}

// ValidName reports whether s can be a node's name: 1 to 32 of a-z, 0-9 and
// '-', not starting with '-'.
func ValidName(s string) bool { return validNodeName(s) }

func validNodeName(s string) bool {
	if len(s) == 0 || len(s) > maxNodeName || s[0] == '-' {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-') {
			return false
		}
	}
	return true
}

func validCountry(s string) bool {
	return len(s) == 2 && s[0] >= 'A' && s[0] <= 'Z' && s[1] >= 'A' && s[1] <= 'Z'
}

// checkText accepts 1 to 64 bytes of valid UTF-8 made only of printable
// characters, with no space at either end.
//
// These strings are printed to terminals. unicode.IsPrint rules out control
// characters (terminal escapes), bidi overrides and other format characters
// (text that displays reordered, or two operators that look the same but
// differ by an invisible character), and every space but U+0020.
func checkText(s string) error {
	if s == "" {
		return errors.New("is empty")
	}
	if len(s) > maxText {
		return fmt.Errorf("is %d bytes, the cap is %d", len(s), maxText)
	}
	if !utf8.ValidString(s) {
		return errors.New("is not valid UTF-8")
	}
	for _, r := range s {
		if !unicode.IsPrint(r) {
			return fmt.Errorf("contains the non-printable character %U", r)
		}
	}
	if strings.TrimSpace(s) != s {
		return errors.New("has leading or trailing space")
	}
	return nil
}

// parseAddr parses "host", "host:port", "[v6]" or "[v6]:port", strictly: the
// text has to be the canonical form, because it is compared as text (for
// duplicates, and by a hop matching its allowlist). port is 0 when the text
// has none. needPort makes a missing port an error.
func parseAddr(s string, needPort bool) (host string, port int, err error) {
	if s == "" {
		return "", 0, errors.New("is empty")
	}
	if s != strings.ToLower(s) {
		return "", 0, errors.New("must be lower case")
	}
	var rest string
	bracketed := strings.HasPrefix(s, "[")
	switch {
	case bracketed:
		i := strings.IndexByte(s, ']')
		if i < 0 {
			return "", 0, errors.New("has an unclosed '['")
		}
		host, rest = s[1:i], s[i+1:]
	case strings.Count(s, ":") > 1:
		return "", 0, errors.New("an IPv6 address must be in brackets")
	default:
		host, rest = s, ""
		if i := strings.IndexByte(s, ':'); i >= 0 {
			host, rest = s[:i], s[i:]
		}
	}
	if err := checkHost(host, bracketed); err != nil {
		return "", 0, err
	}
	switch {
	case rest == "" && needPort:
		return "", 0, errors.New("needs a port")
	case rest == "":
	case rest[0] != ':':
		return "", 0, errors.New("is not host or host:port")
	default:
		if port, err = parsePort(rest[1:]); err != nil {
			return "", 0, err
		}
	}
	return host, port, nil
}

// checkHost accepts a lower-case DNS name with at least one dot, or a
// canonical IP address (an IPv6 one only inside brackets).
func checkHost(h string, bracketed bool) error {
	if a, err := netip.ParseAddr(h); err == nil {
		switch {
		case a.Zone() != "":
			return errors.New("an address with a zone is not allowed")
		case a.Is4In6():
			return errors.New("an IPv4-mapped IPv6 address is not allowed; give the IPv4 address")
		case a.IsUnspecified(), a.IsMulticast():
			return fmt.Errorf("%s is not a unicast address", a)
		case a.String() != h:
			return fmt.Errorf("write the address as %s", a)
		case a.Is6() != bracketed:
			if bracketed {
				return errors.New("only an IPv6 address goes in brackets")
			}
			return errors.New("an IPv6 address must be in brackets")
		}
		return nil
	}
	if bracketed {
		return errors.New("only an IPv6 address goes in brackets")
	}
	return checkHostname(h)
}

// checkHostname applies the LDH rule to every label and asks for a dot, so a
// single-label name cannot reach a resolver's search list.
//
// The last label has to start with a letter, as every real top-level domain
// does. That rejects "127.1" and "0x7f.1", which some resolvers would read as
// IP addresses in shorthand and the address checks above would never see.
func checkHostname(h string) error {
	if h == "" {
		return errors.New("has no host")
	}
	if len(h) > 253 {
		return errors.New("host name is too long")
	}
	labels := strings.Split(h, ".")
	if len(labels) < 2 {
		return fmt.Errorf("host %q needs a dot: give a fully qualified name or an IP address", h)
	}
	for _, l := range labels {
		if l == "" || len(l) > 63 {
			return fmt.Errorf("host %q has an empty or over-long label", h)
		}
		if l[0] == '-' || l[len(l)-1] == '-' {
			return fmt.Errorf("host %q has a label that starts or ends with '-'", h)
		}
		for i := 0; i < len(l); i++ {
			c := l[i]
			if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-') {
				return fmt.Errorf("host %q may contain only a-z, 0-9, '-' and '.'", h)
			}
		}
	}
	if tld := labels[len(labels)-1]; tld[0] < 'a' || tld[0] > 'z' {
		return fmt.Errorf("host %q is neither an IP address nor a name whose last label starts with a letter", h)
	}
	return nil
}

func parsePort(s string) (int, error) {
	if s == "" || len(s) > 5 || s[0] == '0' {
		return 0, fmt.Errorf("port %q is not 1 to 65535", s)
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return 0, fmt.Errorf("port %q is not 1 to 65535", s)
		}
	}
	n, _ := strconv.Atoi(s)
	if n < 1 || n > 65535 {
		return 0, fmt.Errorf("port %q is not 1 to 65535", s)
	}
	return n, nil
}

// parseBroker parses a broker base URL into the host and port a client
// connects to.
//
// It accepts exactly scheme://host[:port] with an optional trailing '/',
// and rejects anything with other characters after the host rather than
// handing it to a URL parser: a broker URL with a path, query or userinfo
// has no legitimate use here, and refusing them avoids every question of how
// two parsers might read one odd URL differently.
func parseBroker(s string) (host string, port int, err error) {
	var rest string
	plain := false
	switch {
	case strings.HasPrefix(s, "https://"):
		rest = s[len("https://"):]
	case strings.HasPrefix(s, "http://"):
		rest, plain = s[len("http://"):], true
	default:
		return "", 0, errors.New("must be an https:// URL")
	}
	rest = strings.TrimSuffix(rest, "/")
	if strings.ContainsAny(rest, "/?#@\\%") {
		return "", 0, errors.New("must be just scheme://host[:port], with no path, query, fragment or user info")
	}
	host, port, err = parseAddr(rest, false)
	if err != nil {
		return "", 0, err
	}
	if plain && !isLoopbackIP(host) {
		return "", 0, errors.New("http:// is allowed only for a loopback IP address; use https://")
	}
	if port == 0 {
		port = 443
		if plain {
			port = 80
		}
	}
	return host, port, nil
}

func isLoopbackIP(h string) bool {
	a, err := netip.ParseAddr(h)
	return err == nil && a.IsLoopback()
}

// mustHost returns the host of an address that already passed parseAddr.
func mustHost(s string) string {
	h, _, _ := parseAddr(s, false)
	return h
}

// RelayHostPort returns the relay's host and port, the port defaulting to
// DefaultRelayPort. An IPv6 host comes without brackets. It returns "" and 0
// for a Relay that is not valid.
func (n Node) RelayHostPort() (host string, port int) {
	host, port, err := parseAddr(n.Relay, false)
	if err != nil {
		return "", 0
	}
	if port == 0 {
		port = DefaultRelayPort
	}
	return host, port
}

// RelayAddr returns the relay as a host:port string ready to dial, or "" for
// a Relay that is not valid.
func (n Node) RelayAddr() string {
	host, port := n.RelayHostPort()
	if host == "" {
		return ""
	}
	return net.JoinHostPort(host, strconv.Itoa(port))
}

// STUN returns the node's STUN port, or -1 if it offers none.
func (n Node) STUN() int {
	switch {
	case n.STUNPort == 0:
		return DefaultSTUNPort
	case n.STUNPort < 0:
		return -1
	}
	return n.STUNPort
}

// Lookup returns the node named name.
func Lookup(nodes []Node, name string) (Node, bool) {
	for _, n := range nodes {
		if n.Name == name {
			return n, true
		}
	}
	return Node{}, false
}
