// Package credentials reads Docker credentials on demand and limits which
// token service may receive them. It never runs a credential helper.
package credentials

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/netip"
	"os"
	"regexp"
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

// ValidHost accepts a DNS name, IPv4 or bracketed IPv6, with optional port.
func ValidHost(s string) bool {
	host := s
	if strings.HasPrefix(s, "[") && strings.HasSuffix(s, "]") {
		host = s[1 : len(s)-1]
		ip, err := netip.ParseAddr(host)
		return err == nil && ip.Is6() && ip.Zone() == ""
	}
	if strings.Contains(s, ":") {
		h, p, err := net.SplitHostPort(s)
		if err != nil {
			return false
		}
		port, err := strconv.ParseUint(p, 10, 16)
		if err != nil || port == 0 {
			return false
		}
		host = h
		if strings.HasPrefix(s, "[") {
			ip, err := netip.ParseAddr(h)
			return err == nil && ip.Is6() && ip.Zone() == ""
		}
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

// Realms maps operator-configured registry and realm pairs.
type Realms map[[2]string]bool

// ParseRealms validates a comma-separated list of registry=realm pairs.
func ParseRealms(s string) (Realms, error) {
	r := Realms{{Hub, "auth.docker.io"}: true}
	if s != "" {
		for pair := range strings.SplitSeq(s, ",") {
			reg, host, ok := strings.Cut(pair, "=")
			if !ok || !ValidHost(reg) || !ValidHost(host) {
				return nil, errors.New("invalid registry=realm pair")
			}
			r[[2]string{reg, host}] = true
		}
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
	object := strings.HasPrefix(strings.TrimSpace(string(b)), "{")
	if err != nil || len(b) > limit || !object || json.Unmarshal(b, &cfg) != nil {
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
	keys := []string{host}
	if host == Hub {
		keys = append(keys, "https://index.docker.io/v1/", "docker.io", "index.docker.io")
	}
	if cfg.CredsStore != "" {
		return Login{}, ErrHelper
	}
	for _, k := range keys {
		if cfg.CredHelpers[k] != "" {
			return Login{}, ErrHelper
		}
	}
	for _, k := range keys {
		e, ok := cfg.Auths[k]
		if !ok {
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
