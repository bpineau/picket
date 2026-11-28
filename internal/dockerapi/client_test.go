package dockerapi

import (
	"strings"
	"testing"
)

func TestAllowList(t *testing.T) {
	id := strings.Repeat("a", 64)
	for _, tc := range []struct {
		m, p string
		ok   bool
	}{
		{"GET", "/_ping", true}, {"GET", "/version", true}, {"GET", "/containers/json", true}, {"GET", "/containers/web/json", true}, {"GET", "/images/example.com/api/web:latest/json", true}, {"POST", "/images/create", true}, {"POST", "/containers/create", true}, {"POST", "/containers/" + id + "/rename", true}, {"POST", "/containers/" + id + "/stop", true}, {"POST", "/containers/" + id + "/start", true}, {"DELETE", "/containers/" + id, true}, {"DELETE", "/images/sha256:" + id, true},
		{"GET", "/containers/web/logs", false}, {"DELETE", "/containers/web", false}, {"POST", "/containers/" + id + "/exec", false}, {"GET", "/images/../containers/web/json", false}, {"GET", "/images/a%2fb/json", false}, {"GET", "/v1.44/version", false}, {"POST", "/images/prune", false}, {"GET", "//version", false},
	} {
		if allowed(tc.m, tc.p) != tc.ok {
			t.Error(tc)
		}
	}
}
