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
