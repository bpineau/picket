package dockerapi

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestAllowList(t *testing.T) {
	id := strings.Repeat("a", 64)
	for _, tc := range []struct {
		method, path string
		ok           bool
	}{
		{"GET", "/_ping", true},
		{"GET", "/version", true},
		{"GET", "/info", true},
		{"GET", "/containers/json", true},
		{"GET", "/containers/web/json", true},
		{"GET", "/images/example.com/api/web:latest/json", true},
		{"POST", "/images/create", true},
		{"POST", "/containers/create", true},
		{"POST", "/containers/" + id + "/rename", true},
		{"POST", "/containers/" + id + "/stop", true},
		{"POST", "/containers/" + id + "/start", true},
		{"DELETE", "/containers/" + id, true},
		{"DELETE", "/images/sha256:" + id, true},

		{"GET", "/containers/web/logs", false},
		{"POST", "/containers/web/stop", false}, // mutations need a full ID
		{"DELETE", "/containers/web", false},
		{"POST", "/containers/" + id + "/exec", false},
		{"POST", "/containers/" + id + "/json", false},
		{"GET", "/images/../containers/web/json", false},
		{"GET", "/images/a%2fb/json", false},
		{"GET", "/v1.44/version", false},
		{"POST", "/images/prune", false},
		{"GET", "//version", false},
		{"GET", "version", false},                      // relative
		{"GET", "/images/web latest/json", false},      // invalid segment
		{"PUT", "/images/example.com/web/json", false}, // read only
	} {
		if allowed(tc.method, tc.path) != tc.ok {
			t.Error(tc)
		}
	}
}

// serve runs handler on a Unix socket, like the Docker daemon.
func serve(t *testing.T, handler http.HandlerFunc) *Client {
	t.Helper()
	dir, err := os.MkdirTemp("", "pk") // short: Unix socket paths are limited
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	path := filepath.Join(dir, "s")
	s := httptest.NewUnstartedServer(handler)
	s.Listener.Close()
	if s.Listener, err = net.Listen("unix", path); err != nil {
		t.Fatal(err)
	}
	s.Start()
	t.Cleanup(s.Close)
	return New(path)
}

// daemon serves one fixed reply to every request.
func daemon(t *testing.T, status int, body string) *Client {
	t.Helper()
	return serve(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		fmt.Fprint(w, body)
	})
}

type reply struct {
	status int
	body   string
}

// routes serves a reply per "METHOD /path", the path without its API version
// prefix (or prefixed "1.49:" when requested under API 1.49), and fails the
// test on any other request.
func routes(t *testing.T, table map[string]reply) *Client {
	t.Helper()
	return serve(t, func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		if p, ok := strings.CutPrefix(path, "/v1.44"); ok {
			path = p
		} else if p, ok := strings.CutPrefix(path, "/v1.49"); ok {
			path = "1.49:" + p
		}
		rep, ok := table[r.Method+" "+path]
		if !ok {
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			w.WriteHeader(500)
			return
		}
		w.WriteHeader(rep.status)
		fmt.Fprint(w, rep.body)
	})
}

func TestErrorsKeepRecognizedDaemonReasons(t *testing.T) {
	id := strings.Repeat("a", 64)
	err := daemon(t, 409, `{"message":"cannot stop container: it is restarting"}`).Stop(t.Context(), id)
	if !errors.Is(err, Status(409)) || !strings.Contains(err.Error(), "it is restarting") {
		t.Fatal(err)
	}

	// A create refusal can quote the submitted environment.
	_, err = daemon(t, 400, `{"message":"invalid env SECRET=value"}`).Create(t.Context(), "web", "linux/amd64", []byte(`{}`))
	if !errors.Is(err, Status(400)) || strings.Contains(err.Error(), "SECRET") {
		t.Fatal(err)
	}
}

func TestPullErrorsDiscardUntrustedDetails(t *testing.T) {
	for _, tc := range []struct {
		status     int
		body, want string
	}{
		{403, `{"message":"denied: requested access to the resource is denied"}`, "denied"},
		{502, `{"message":"download failed https://example.com/blob?sig=SECRET"}`, "HTTP 502"},
		{200, `{"error":"Get \"https://example.com/v2/web?sig=SECRET\": dial tcp: no such host"}`, "daemon reported a failure"},
		{200, `{"errorDetail":{"message":"https://example.com/SECRET"}}`, "daemon reported a failure"},
		{403, `{"message":"denied: SECRET"}`, "denied"},
		{200, `{"errorDetail":{"message":"registry response SECRET"}}`, "daemon reported a failure"},
		{200, `{"error":"write /SECRET: no space left on device"}`, "no space left on device"},
		{200, `{"error":"toomanyrequests: You have reached your pull rate limit"}`, "toomanyrequests"},
	} {
		_, err := daemon(t, tc.status, tc.body).Pull(t.Context(), "example.com/web", "latest", "", "")
		if err == nil || strings.Contains(err.Error(), "SECRET") || !strings.Contains(err.Error(), tc.want) {
			t.Error(tc.body, err)
		}
	}
}

func TestStartTreatsAlreadyRunningAsStarted(t *testing.T) {
	if err := daemon(t, 304, "").Start(t.Context(), strings.Repeat("a", 64)); err != nil {
		t.Fatal(err)
	}
}

func TestPullRequiresAConsistentDigest(t *testing.T) {
	a := "sha256:" + strings.Repeat("a", 64)
	b := "sha256:" + strings.Repeat("b", 64)
	progress := func(d string) string { return fmt.Sprintf(`{"status":"Digest: %s"}`+"\n", d) }
	for _, tc := range []struct{ name, stream, want string }{
		{"complete", progress(a) + `{"status":"up to date"}`, a},
		{"missing", `{"status":"done"}`, ""},
		{"malformed", progress("bad"), ""},
		{"conflicting", progress(a) + progress(b), ""},
		{"late error", progress(a) + `{"error":"manifest unknown"}`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := daemon(t, 200, tc.stream).Pull(t.Context(), "example.com/web", "latest", "", "")
			if got != tc.want || (err != nil) != (tc.want == "") {
				t.Fatal(got, err)
			}
		})
	}
}

func jsonUnmarshal(s string, v any) error { return json.Unmarshal([]byte(s), v) }
