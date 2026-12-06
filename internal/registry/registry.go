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
		var comma bool
		if rest, comma = strings.CutPrefix(rest, ","); !comma {
			return nil, "", bad
		}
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
	if service != "" {
		q.Set("service", service)
	}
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

// Resolve returns the manifest digest of a tag. When the registry answers
// with a Bearer challenge, it gets a pull token and asks once more.
func (c *Client) Resolve(ctx context.Context, r Reference, login credentials.Login) (Manifest, error) {
	u := url.URL{Scheme: "https", Host: r.Host, Path: "/v2/" + r.Repo + "/manifests/" + r.Tag}
	req, err := http.NewRequestWithContext(ctx, "HEAD", u.String(), nil)
	if err != nil {
		return Manifest{}, errors.New("invalid manifest request")
	}
	req.Header.Set("Accept", manifests)
	resp, err := c.head(req)
	if err != nil {
		return Manifest{}, err
	}
	var m Manifest
	if resp.StatusCode == http.StatusUnauthorized {
		challenges := resp.Header.Values("WWW-Authenticate")
		if len(challenges) != 1 {
			return Manifest{}, errors.New("expected one Bearer challenge")
		}
		if m.token, err = c.token(ctx, r, challenges[0], login); err != nil {
			return Manifest{}, err
		}
		req.Header.Set("Authorization", "Bearer "+m.token)
		if resp, err = c.head(req); err != nil {
			return Manifest{}, err
		}
	}
	if resp.StatusCode != http.StatusOK {
		return Manifest{}, fmt.Errorf("manifest HTTP %d", resp.StatusCode)
	}
	digests := resp.Header.Values("Docker-Content-Digest")
	if len(digests) != 1 || !digest.MatchString(digests[0]) {
		return Manifest{}, errors.New("missing or invalid manifest digest")
	}
	m.Digest = digests[0]
	return m, nil
}

// head sends a manifest HEAD request and closes the body it does not have.
func (c *Client) head(req *http.Request) (*http.Response, error) {
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("manifest request: %w", neterror.Cause(err))
	}
	resp.Body.Close()
	return resp, nil
}
