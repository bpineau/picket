package registry

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/bpineau/picket/internal/credentials"
	"github.com/bpineau/picket/internal/neterror"
)

// manifests is the Accept header of a manifest HEAD: indexes first, so that a
// multi-platform tag resolves to the digest Docker records when it pulls it.
const manifests = "application/vnd.oci.image.index.v1+json, " +
	"application/vnd.docker.distribution.manifest.list.v2+json, " +
	"application/vnd.docker.distribution.manifest.v2+json, " +
	"application/vnd.oci.image.manifest.v1+json"

var (
	// bearerToken is the b64token alphabet of RFC 6750.
	bearerToken = regexp.MustCompile(`^[A-Za-z0-9._~+/-]+=*$`)
	// authParam is the name of one parameter of a WWW-Authenticate challenge.
	authParam = regexp.MustCompile(`^[a-z][a-z0-9_-]*$`)
)

// Client makes bounded registry requests and never follows redirects.
type Client struct {
	http   *http.Client
	realms credentials.Realms
}

// New returns a client that trusts only roots and sends credentials only where
// realms allows. It uses no proxy and never follows redirects.
func New(roots *x509.CertPool, realms credentials.Realms) *Client {
	transport := &http.Transport{
		TLSClientConfig:        &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12},
		MaxResponseHeaderBytes: 16 << 10,
		DisableCompression:     true,
		// net/http can log unsolicited bytes received on an idle connection.
		DisableKeepAlives: true,
	}
	return &Client{
		http: &http.Client{
			Transport:     transport,
			Timeout:       30 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		realms: realms,
	}
}

// challenge parses a WWW-Authenticate Bearer challenge, a list of quoted
// key="value" parameters, and returns its realm and service. The realm must
// be an HTTPS URL without user information.
func challenge(s string) (*url.URL, string, error) {
	bad := errors.New("invalid Bearer challenge")
	scheme, rest, ok := strings.Cut(s, " ")
	if !ok || !strings.EqualFold(scheme, "bearer") || len(s) > 8192 {
		return nil, "", bad
	}
	params := map[string]string{}
	for {
		rest = strings.TrimSpace(rest)
		k, v, ok := strings.Cut(rest, "=")
		k = strings.ToLower(strings.TrimSpace(k))
		v = strings.TrimSpace(v)
		if !ok || !authParam.MatchString(k) || len(v) == 0 || v[0] != '"' {
			return nil, "", bad
		}
		var value strings.Builder
		i := 1
		for ; i < len(v) && v[i] != '"'; i++ {
			if v[i] == '\\' {
				i++
				if i == len(v) {
					return nil, "", bad
				}
			}
			if v[i] < 32 || v[i] > 126 {
				return nil, "", bad
			}
			value.WriteByte(v[i])
		}
		if i == len(v) {
			return nil, "", bad
		}
		if _, dup := params[k]; dup {
			return nil, "", bad
		}
		params[k] = value.String()
		rest = strings.TrimSpace(v[i+1:])
		if rest == "" {
			break
		}
		if rest[0] != ',' {
			return nil, "", bad
		}
		rest = rest[1:]
	}
	u, err := url.Parse(params["realm"])
	if err != nil || u.Scheme != "https" || !credentials.ValidHost(u.Host) || u.User != nil || u.Fragment != "" {
		return nil, "", bad
	}
	return u, params["service"], nil
}

func (c *Client) token(ctx context.Context, r Reference, auth string, login credentials.Login) (string, error) {
	realm, service, err := challenge(auth)
	if err != nil {
		return "", err
	}
	q := realm.Query()
	q.Set("scope", "repository:"+r.Repo+":pull")
	q.Set("service", service)
	realm.RawQuery = q.Encode()
	req, err := http.NewRequestWithContext(ctx, "GET", realm.String(), nil)
	if err != nil {
		return "", errors.New("invalid token request")
	}
	if login.Username != "" && login.Server == r.Host && c.realms.Allows(r.Host, realm.Host) {
		req.SetBasicAuth(login.Username, login.Password)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return "", fmt.Errorf("token request: %w", neterror.Cause(err))
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return "", fmt.Errorf("token service HTTP %d", resp.StatusCode)
	}
	const limit = 64 << 10
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	var t struct {
		Token  string
		Access string `json:"access_token"`
	}
	if err != nil || len(data) > limit || json.Unmarshal(data, &t) != nil {
		return "", errors.New("invalid or oversized token response")
	}
	if t.Token == "" {
		t.Token = t.Access
	}
	if !bearerToken.MatchString(t.Token) {
		return "", errors.New("invalid registry token")
	}
	return t.Token, nil
}

// Manifest holds the observed digest and short-lived credential for a pull.
type Manifest struct {
	Digest string
	token  string
}

// PullAuth gives the daemon only the scoped registry token. Passing a password
// would let the daemon apply its own realm credential policy.
func (m Manifest) PullAuth(host string) string {
	if m.token == "" {
		return ""
	}
	b, _ := json.Marshal(struct {
		Token string `json:"registrytoken"`
		Host  string `json:"serveraddress"`
	}{m.token, host})
	return base64.URLEncoding.EncodeToString(b)
}

// Resolve checks a tag, authenticating once if the manifest requires a token.
func (c *Client) Resolve(ctx context.Context, r Reference, login credentials.Login) (Manifest, error) {
	var m Manifest
	u := url.URL{Scheme: "https", Host: r.Host, Path: "/v2/" + r.Repo + "/manifests/" + r.Tag}
	req, err := http.NewRequestWithContext(ctx, "HEAD", u.String(), nil)
	if err != nil {
		return Manifest{}, errors.New("invalid manifest request")
	}
	req.Header.Set("Accept", manifests)
	for attempt := 0; attempt < 2; attempt++ {
		resp, err := c.http.Do(req)
		if err != nil {
			return Manifest{}, fmt.Errorf("manifest request: %w", neterror.Cause(err))
		}
		resp.Body.Close()
		if resp.StatusCode == 401 && attempt == 0 {
			h := resp.Header.Values("WWW-Authenticate")
			if len(h) != 1 {
				return Manifest{}, errors.New("expected one Bearer challenge")
			}
			tok, err := c.token(ctx, r, h[0], login)
			if err != nil {
				return Manifest{}, err
			}
			m.token = tok
			req.Header.Set("Authorization", "Bearer "+tok)
			continue
		}
		if resp.StatusCode != 200 {
			return Manifest{}, fmt.Errorf("manifest HTTP %d", resp.StatusCode)
		}
		ds := resp.Header.Values("Docker-Content-Digest")
		if len(ds) != 1 || !digest.MatchString(ds[0]) {
			return Manifest{}, errors.New("missing or invalid manifest digest")
		}
		m.Digest = ds[0]
		return m, nil
	}
	return Manifest{}, errors.New("registry authentication failed")
}
