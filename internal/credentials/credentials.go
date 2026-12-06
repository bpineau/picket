// Package credentials reads Docker credentials on demand and limits which
// token service may receive them. It never runs a credential helper.
package credentials

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net"
	"net/netip"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// Hub is Docker Hub's registry endpoint.
const Hub = "registry-1.docker.io"

// ErrHelper indicates that a watched registry needs an external program.
var ErrHelper = errors.New("credential helpers and credsStore are not supported")

// Login is the basic credential for one registry.
type Login struct {
	Username string `json:"username"`
	Password string `json:"password"`
	Server   string `json:"serveraddress"`
}

var label = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$`)

// ValidHost accepts a lower-case DNS name, an IPv4 address or a bracketed
// IPv6 address without zone, each with an optional non-zero port.
func ValidHost(s string) bool {
	host := s
	if h, p, err := net.SplitHostPort(s); err == nil {
		if port, err := strconv.ParseUint(p, 10, 16); err != nil || port == 0 {
			return false
		}
		if strings.HasPrefix(s, "[") {
			return ipv6(h)
		}
		host = h
	} else if strings.HasPrefix(s, "[") && strings.HasSuffix(s, "]") {
		return ipv6(s[1 : len(s)-1])
	}
	if len(host) > 253 {
		return false
	}
	for part := range strings.SplitSeq(host, ".") {
		if !label.MatchString(part) {
			return false
		}
	}
	return true
}

// ipv6 reports whether s is an IPv6 address without a zone.
func ipv6(s string) bool {
	ip, err := netip.ParseAddr(s)
	return err == nil && ip.Is6() && ip.Zone() == ""
}

// CanonicalHost normalizes a Docker config.json registry key to its host.
func CanonicalHost(k string) string {
	k = strings.TrimPrefix(strings.TrimPrefix(k, "https://"), "http://")
	k, _, _ = strings.Cut(k, "/")
	k = strings.ToLower(k)
	if k == "docker.io" || k == "index.docker.io" {
		return Hub
	}
	return k
}

// Realms maps operator-configured registry and realm pairs.
type Realms map[[2]string]bool

// ParseRealms validates a comma-separated list of registry=realm pairs.
func ParseRealms(s string) (Realms, error) {
	r := Realms{{Hub, "auth.docker.io"}: true}
	if s == "" {
		return r, nil
	}
	for pair := range strings.SplitSeq(s, ",") {
		reg, host, ok := strings.Cut(pair, "=")
		if !ok || !ValidHost(reg) || !ValidHost(host) {
			return nil, errors.New("invalid registry=realm pair")
		}
		r[[2]string{CanonicalHost(reg), host}] = true
	}
	return r, nil
}

// Allows permits credentials only at the exact registry or an explicit pair.
func (r Realms) Allows(reg, realm string) bool { return reg == realm || r[[2]string{reg, realm}] }

type entry struct{ Auth, Username, Password string }
type config struct {
	Auths       map[string]entry
	CredsStore  string
	CredHelpers map[string]string
}

func read(path string) (config, error) {
	var cfg config
	if path == "" {
		return cfg, nil
	}
	f, err := os.Open(path)
	if err != nil {
		return cfg, errors.New("cannot open Docker config.json")
	}
	defer f.Close()
	const limit = 1 << 20
	b, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil || len(b) > limit || !strings.HasPrefix(strings.TrimSpace(string(b)), "{") || json.Unmarshal(b, &cfg) != nil {
		return cfg, errors.New("invalid or oversized Docker config.json")
	}
	return cfg, nil
}

// Validate checks that the optional credential file can be read at startup.
func Validate(path string) error { _, err := read(path); return err }

// Lookup reads credentials for host, discarding the file after this lookup.
func Lookup(path, host string) (Login, error) {
	cfg, err := read(path)
	if err != nil {
		return Login{}, err
	}
	if cfg.CredsStore != "" {
		return Login{}, ErrHelper
	}
	for k, helper := range cfg.CredHelpers {
		if helper != "" && CanonicalHost(k) == host {
			return Login{}, ErrHelper
		}
	}
	for _, k := range slices.Sorted(maps.Keys(cfg.Auths)) {
		e := cfg.Auths[k]
		if CanonicalHost(k) != host || e == (entry{}) {
			continue
		}
		if e.Auth != "" {
			b, err := base64.StdEncoding.DecodeString(e.Auth)
			var sep bool
			e.Username, e.Password, sep = strings.Cut(string(b), ":")
			if err != nil || !sep {
				return Login{}, errors.New("invalid encoded registry credential")
			}
		}
		if e.Username == "" && e.Password != "" {
			return Login{}, errors.New("registry credential missing username")
		}
		return Login{e.Username, e.Password, host}, nil
	}
	return Login{}, nil
}
