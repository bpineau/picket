package registry

import (
	"context"
	"crypto/x509"
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/bpineau/picket/internal/credentials"
)

func TestReferences(t *testing.T) {
	for in, want := range map[string]string{"nginx": "docker.io/library/nginx:latest", "docker.io/nginx:stable": "docker.io/library/nginx:stable", "example/api": "docker.io/example/api:latest", "localhost:5000/app": "localhost:5000/app:latest", "ghcr.io/example/web": "ghcr.io/example/web:latest"} {
		r, e := Parse(in)
		if e != nil || r.Repository()+":"+r.Tag != want {
			t.Error(in, r, e)
		}
	}
	for _, in := range []string{"../app", "example.com/a/../b", "https://example.com/x", "a@sha256:bad", "a/%2f", "a:", "/bad", "bad.example:zero/web"} {
		if _, e := Parse(in); e == nil {
			t.Error(in)
		}
	}
}
func TestRealmCredentialBoundary(t *testing.T) {
	for _, allowed := range []bool{true, false} {
		t.Run(fmt.Sprint(allowed), func(t *testing.T) {
			token := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				u, p, ok := r.BasicAuth()
				if ok != allowed || (ok && (u != "example" || p != "secret")) {
					t.Error("unexpected credentials")
				}
				if r.URL.Query().Get("scope") != "repository:web:pull" || r.URL.Query().Get("service") != "test,service" {
					t.Error("unexpected token query")
				}
				fmt.Fprint(w, `{"access_token":"scoped"}`)
			}))
			defer token.Close()
			d := "sha256:" + strings.Repeat("a", 64)
			reg := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != "HEAD" || r.URL.Path != "/v2/web/manifests/latest" || r.Header.Get("Accept") != manifests {
					t.Error("unexpected manifest request")
				}
				if r.Header.Get("Authorization") == "" {
					w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer realm="%s",service="test,service",scope="wrong"`, token.URL))
					w.WriteHeader(401)
					return
				}
				if r.Header.Get("Authorization") != "Bearer scoped" {
					t.Error("unexpected manifest credential")
				}
				w.Header().Set("Docker-Content-Digest", d)
			}))
			defer reg.Close()
			host := strings.TrimPrefix(reg.URL, "https://")
			pair := ""
			if allowed {
				pair = host + "=" + strings.TrimPrefix(token.URL, "https://")
			}
			policy, err := credentials.ParseRealms(pair)
			if err != nil {
				t.Fatal(err)
			}
			pool := x509.NewCertPool()
			pool.AddCert(reg.Certificate())
			pool.AddCert(token.Certificate())
			r, _ := Parse(host + "/web")
			m, err := New(pool, policy).Resolve(t.Context(), r, credentials.Login{Username: "example", Password: "secret", Server: host})
			if err != nil || m.Digest != d {
				t.Fatal(err)
			}
			header, err := base64.URLEncoding.DecodeString(m.PullAuth(host))
			if err != nil || strings.Contains(string(header), "secret") || !strings.Contains(string(header), "scoped") {
				t.Fatal("unsafe pull credential")
			}
		})
	}
}
func TestChallengeRefusals(t *testing.T) {
	for _, s := range []string{
		`Basic realm="x"`,
		`Bearer realm="http://auth.example.com"`,
		`Bearer realm="https://u@auth.example.com"`,
		`Bearer realm="https://a",realm="https://b"`,
		`Bearer realm="https://a",`,
		`Bearer realm="https://a`,
		`Bearer realm="https://auth.example.com\`,             // escape at the end
		"Bearer realm=\"https://auth.example.com\x01\"",       // control character
		`Bearer service="registry"`,                           // no realm
		`Bearer realm="https://auth.example.com" service="x"`, // no comma
		`Bearer realm="https://auth.example.com#frag"`,
	} {
		if _, _, e := challenge(s); e == nil {
			t.Error(s)
		}
	}
}

func TestChallengeUnescapesValues(t *testing.T) {
	realm, service, err := challenge(`bearer Realm="https://auth.example.com/token" , service="a\"b"`)
	if err != nil || realm.String() != "https://auth.example.com/token" || service != `a"b` {
		t.Fatal(realm, service, err)
	}
}

func TestTokenOmitsEmptyService(t *testing.T) {
	d := "sha256:" + strings.Repeat("a", 64)
	s := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			if r.URL.Query().Has("service") {
				t.Error("sent empty service:", r.URL.RawQuery)
			}
			fmt.Fprint(w, `{"token":"scoped"}`)
			return
		}
		if r.Header.Get("Authorization") == "" {
			w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer realm="https://%s/token"`, r.Host))
			w.WriteHeader(401)
			return
		}
		w.Header().Set("Docker-Content-Digest", d)
	}))
	defer s.Close()
	pool := x509.NewCertPool()
	pool.AddCert(s.Certificate())
	r, _ := Parse(strings.TrimPrefix(s.URL, "https://") + "/web")
	if m, err := New(pool, nil).Resolve(t.Context(), r, credentials.Login{}); err != nil || m.Digest != d {
		t.Fatal(m, err)
	}
}

func TestRejectMalformedRegistryResponses(t *testing.T) {
	for _, kind := range []string{"missing digest", "duplicate digest", "bad digest", "redirect", "oversized token", "trailing token JSON", "redirected token", "bad token alphabet"} {
		t.Run(kind, func(t *testing.T) {
			var origin string
			s := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/unexpected" {
					t.Error("followed redirect")
					return
				}
				if r.URL.Path == "/token" {
					switch kind {
					case "oversized token":
						fmt.Fprint(w, strings.Repeat(" ", 64<<10), `{"token":"ok"}`)
					case "trailing token JSON":
						fmt.Fprint(w, `{"token":"ok"}{}`)
					case "redirected token":
						http.Redirect(w, r, "/unexpected", http.StatusTemporaryRedirect)
					case "bad token alphabet":
						fmt.Fprint(w, `{"token":"user:secret"}`)
					}
					return
				}
				if r.Header.Get("Authorization") != "" {
					t.Error("accepted invalid token")
					return
				}
				d := "sha256:" + strings.Repeat("a", 64)
				switch kind {
				case "missing digest":
				case "duplicate digest":
					w.Header().Add("Docker-Content-Digest", d)
					w.Header().Add("Docker-Content-Digest", d)
				case "bad digest":
					w.Header().Set("Docker-Content-Digest", strings.ToUpper(d))
				case "redirect":
					http.Redirect(w, r, "/unexpected", http.StatusTemporaryRedirect)
				default:
					w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer realm="%s/token"`, origin))
					w.WriteHeader(401)
				}
			}))
			defer s.Close()
			origin = s.URL
			pool := x509.NewCertPool()
			pool.AddCert(s.Certificate())
			ref, _ := Parse(strings.TrimPrefix(origin, "https://") + "/web")
			if _, err := New(pool, nil).Resolve(t.Context(), ref, credentials.Login{}); err == nil {
				t.Fatal("expected rejection")
			}
		})
	}
}

func TestRequestErrorsDiscardRegistryText(t *testing.T) {
	for _, stage := range []string{"token", "manifest"} {
		t.Run(stage, func(t *testing.T) {
			reg := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if stage == "token" && r.Method == "HEAD" {
					w.Header().Set("WWW-Authenticate", `Bearer realm="https://`+r.Host+`/SECRET?signature=SECRET"`)
					w.WriteHeader(401)
					return
				}
				// net/http quotes a malformed redirect target in its error.
				w.Header().Set("Location", "https://example.com/SECRET%ZZ")
				w.WriteHeader(302)
			}))
			defer reg.Close()
			pool := x509.NewCertPool()
			pool.AddCert(reg.Certificate())
			ref, _ := Parse(strings.TrimPrefix(reg.URL, "https://") + "/web")
			_, err := New(pool, nil).Resolve(t.Context(), ref, credentials.Login{})
			if err == nil || err.Error() != stage+" request: HTTP exchange failed" {
				t.Fatal(err)
			}
		})
	}
}

func TestReferenceLimits(t *testing.T) {
	d := "sha256:" + strings.Repeat("a", 64)
	if r, err := Parse(d); err != nil || r.Digest != d || r.Repo != "" {
		t.Fatal("an image ID reference is a pin:", r, err)
	}
	for _, in := range []string{strings.Repeat("a", 513), "example.com/" + strings.Repeat("a", 256)} {
		if _, err := Parse(in); err == nil {
			t.Error("accepted", len(in), "bytes")
		}
	}
	if ContainsDigest([]string{"web@" + d}, "sha256:short") {
		t.Fatal("matched an invalid digest")
	}
	if (Manifest{}).PullAuth("example.com") != "" {
		t.Fatal("an anonymous pull needs no auth header")
	}
}

func TestResolveRefusals(t *testing.T) {
	var noContext context.Context // only an invalid context fails to build a request
	r, _ := Parse("example.com/web")
	if _, err := New(nil, nil).Resolve(noContext, r, credentials.Login{}); err == nil {
		t.Fatal("built a request without a context")
	}
	if _, err := New(nil, nil).token(noContext, r, `Bearer realm="https://auth.example.com"`, credentials.Login{}); err == nil {
		t.Fatal("built a token request without a context")
	}
	for name, challenge := range map[string][]string{
		"two challenges": {`Bearer realm="https://a.example.com"`, `Bearer realm="https://b.example.com"`},
		"bad challenge":  {`Basic realm="x"`},
	} {
		t.Run(name, func(t *testing.T) {
			s := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				for _, c := range challenge {
					w.Header().Add("WWW-Authenticate", c)
				}
				w.WriteHeader(http.StatusUnauthorized)
			}))
			defer s.Close()
			pool := x509.NewCertPool()
			pool.AddCert(s.Certificate())
			ref, _ := Parse(strings.TrimPrefix(s.URL, "https://") + "/web")
			if _, err := New(pool, nil).Resolve(t.Context(), ref, credentials.Login{}); err == nil {
				t.Fatal("accepted")
			}
		})
	}
}

func TestLocalDigests(t *testing.T) {
	a := "sha256:" + strings.Repeat("a", 64)
	b := "sha256:" + strings.Repeat("b", 64)
	r, err := Parse("example.com/web:latest@" + a)
	if err != nil || r.Digest != a || r.Tag != "latest" {
		t.Fatal("a tag pinned by digest:", r, err)
	}
	r, _ = Parse("example.com/web")
	for _, tc := range []struct {
		entries []string
		want    string
	}{
		{[]string{"example.com/web@" + a}, a},
		{[]string{"example.com/web@" + a, "example.com/web@" + a}, a},
		{[]string{"example.com/web@" + a, "example.com/web@" + b}, ""}, // ambiguous
		{[]string{"example.com/other@" + a}, ""},
		{[]string{"not a reference"}, ""},
	} {
		if got := r.LocalDigest(tc.entries); got != tc.want {
			t.Error(tc.entries, got)
		}
	}
	if !ContainsDigest([]string{"nginx@" + a, "example.com/web@" + b}, b) || ContainsDigest([]string{"nginx@" + a}, b) {
		t.Fatal("ContainsDigest compares digests across repository spellings")
	}
}

func TestResolveFailsWhenTheAuthenticatedRequestFails(t *testing.T) {
	var s *httptest.Server
	s = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/token":
			fmt.Fprint(w, `{"token":"scoped"}`)
		case r.Header.Get("Authorization") == "":
			w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer realm="%s/token"`, s.URL))
			w.WriteHeader(http.StatusUnauthorized)
		default:
			panic(http.ErrAbortHandler) // the connection drops
		}
	}))
	defer s.Close()
	pool := x509.NewCertPool()
	pool.AddCert(s.Certificate())
	ref, _ := Parse(strings.TrimPrefix(s.URL, "https://") + "/web")
	if _, err := New(pool, nil).Resolve(t.Context(), ref, credentials.Login{}); err == nil {
		t.Fatal("accepted a dropped connection")
	}
}
