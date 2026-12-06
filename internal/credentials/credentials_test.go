package credentials

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestFile(t *testing.T) {
	p := filepath.Join(t.TempDir(), "config.json")
	for _, tc := range []struct {
		data, host, user string
		bad              bool
	}{
		{`{"auths":{"https://index.docker.io/v1/":{"auth":"dTpw"}}}`, Hub, "u", false},
		{`{"auths":{"registry-1.docker.io":{},"https://index.docker.io/v1/":{"auth":"dTpw"}}}`, Hub, "u", false},
		{`{"auths":{"https://ghcr.io/v2/":{"auth":"dTpw"}}}`, "ghcr.io", "u", false},
		{`{"credHelpers":{"https://ghcr.io":"pass"}}`, "ghcr.io", "", true},
		{`{"credHelpers":{"other":"example"},"auths":{"example.com":{"username":"u","password":"p"}}}`, "example.com", "u", false},
		{`{"auths":{"example.com":{"auth":"invalid"}}}`, "example.com", "", true},
		{`{"credsStore":"keychain"}`, Hub, "", true},
		{`{"credHelpers":{"example.com":"pass"}}`, "example.com", "", true},
		{`{}{}`, "example.com", "", true}, {strings.Repeat(" ", 1<<20) + "{}", "example.com", "", true},
	} {
		if err := os.WriteFile(p, []byte(tc.data), 0600); err != nil {
			t.Fatal(err)
		}
		l, err := Lookup(p, tc.host)
		if (err != nil) != tc.bad || l.Username != tc.user {
			t.Fatal(err)
		}
		if tc.bad && strings.Contains(tc.data, "red") && !errors.Is(err, ErrHelper) {
			t.Error(err)
		}
	}
}

func TestValidHost(t *testing.T) {
	for host, want := range map[string]bool{
		"example.com":      true,
		"registry:5000":    true,
		"192.0.2.1":        true,
		"192.0.2.1:443":    true,
		"[2001:db8::1]":    true,
		"[2001:db8::1]:80": true,
		"localhost":        true,

		"Example.com":                    false, // lower case only
		"example.com:0":                  false,
		"example.com:65536":              false,
		"example.com:":                   false,
		"[192.0.2.1]":                    false, // brackets are for IPv6
		"[fe80::1%eth0]":                 false, // no zone
		"[fe80::1%eth0]:80":              false,
		"[2001:db8::1]:x":                false,
		"2001:db8::1":                    false, // IPv6 needs brackets
		"-bad.example.com":               false,
		"bad..example.com":               false,
		"user@example.com":               false,
		strings.Repeat("a.", 127) + "aa": false, // 256 bytes
	} {
		if ValidHost(host) != want {
			t.Errorf("ValidHost(%q) = %v", host, !want)
		}
	}
}

func TestRealms(t *testing.T) {
	if r, err := ParseRealms(""); err != nil || !r.Allows(Hub, "auth.docker.io") {
		t.Fatal(r, err)
	}
	r, err := ParseRealms("registry.example.com=auth.example.com,docker.io=hub.auth.example")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		registry, realm string
		want            bool
	}{
		{"registry.example.com", "registry.example.com", true}, // its own token service
		{"registry.example.com", "auth.example.com", true},
		{Hub, "auth.docker.io", true}, // built in
		{Hub, "hub.auth.example", true},
		{"registry.example.com", "evil.example.com", false},
		{"other.example.com", "auth.example.com", false},
	} {
		if r.Allows(tc.registry, tc.realm) != tc.want {
			t.Error(tc)
		}
	}
	for _, bad := range []string{"registry.example.com", "a=b=c", "UPPER=auth.example.com", "registry.example.com=", ","} {
		if _, err := ParseRealms(bad); err == nil {
			t.Errorf("ParseRealms(%q) accepted", bad)
		}
	}
}

func TestValidate(t *testing.T) {
	if err := Validate(""); err != nil {
		t.Fatal("no file means anonymous pulls:", err)
	}
	if err := Validate(filepath.Join(t.TempDir(), "missing.json")); err == nil {
		t.Fatal("missing file accepted")
	}
	p := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(p, []byte(`{"auths":{}}`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := Validate(p); err != nil {
		t.Fatal(err)
	}
}

func TestLookupRejectsPasswordWithoutUsername(t *testing.T) {
	p := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(p, []byte(`{"auths":{"example.com":{"password":"p"}}}`), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := Lookup(p, "example.com"); err == nil {
		t.Fatal("password without username accepted")
	}
	if l, err := Lookup(p, "other.example.com"); err != nil || l.Username != "" {
		t.Fatal("registry without entry should be anonymous:", l, err)
	}
}
