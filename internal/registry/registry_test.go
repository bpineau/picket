package registry

import (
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
	for _, s := range []string{`Basic realm="x"`, `Bearer realm="http://auth.example.com"`, `Bearer realm="https://u@auth.example.com"`, `Bearer realm="https://a",realm="https://b"`, `Bearer realm="https://a",`, `Bearer realm="https://a`} {
		if _, _, e := challenge(s); e == nil {
			t.Error(s)
		}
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
