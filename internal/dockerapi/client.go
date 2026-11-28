// Package dockerapi is picket's only access to the Docker Engine. Every request
// goes to one Unix socket, under one pinned API version, and only to the
// methods and paths that allowed accepts: everything picket can do to the
// host is listed in that function.
package dockerapi

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/bpineau/picket/internal/neterror"
	"github.com/bpineau/picket/internal/recreate"
)

// Version is the pinned Engine API version.
const Version = "1.44"

const (
	maxResponse = 8 << 20   // inspect documents and other JSON replies
	maxPull     = 256 << 20 // the whole progress stream of one pull
	maxMessage  = 300       // daemon error text kept in an error
)

var (
	objectName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]*$`)
	objectID   = regexp.MustCompile(`^[0-9a-f]{64}$`)
	imageID    = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
	// One path segment of an image reference: a name component, a tag or
	// digest suffix, or a bracketed IPv6 registry host.
	imageSegment = regexp.MustCompile(`^(?:[a-zA-Z0-9][a-zA-Z0-9_.:@-]*|\[[a-fA-F0-9:]+\](?::[0-9]+)?)$`)
)

// Status is the HTTP status of a refused request, so that callers can test
// for one with errors.Is(err, dockerapi.Status(404)).
type Status int

func (s Status) Error() string { return fmt.Sprintf("daemon answered HTTP %d", int(s)) }

// Client talks only to the daemon at its configured socket.
type Client struct{ http *http.Client }

// New returns a client for the socket at path. It never follows redirects and
// never uses a proxy.
func New(path string) *Client {
	transport := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", path)
		},
		MaxResponseHeaderBytes: 32 << 10,
		ResponseHeaderTimeout:  5 * time.Minute,
	}
	return &Client{&http.Client{
		Transport:     transport,
		Timeout:       30 * time.Minute, // bounds a pull, the longest call
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

// allowed is the complete list of what picket may ask of the daemon. Paths are
// matched before the version prefix is added, and every object in a mutating
// path must be a full ID, never a name the daemon would resolve.
func allowed(method, path string) bool {
	switch method + " " + path {
	case "GET /_ping", "GET /version", "GET /containers/json",
		"POST /containers/create", "POST /images/create":
		return true
	}
	if !strings.HasPrefix(path, "/") {
		return false
	}
	p := strings.Split(path[1:], "/")
	switch {
	case len(p) == 3 && p[0] == "containers" && p[2] == "json":
		return method == "GET" && objectName.MatchString(p[1])
	case len(p) == 3 && p[0] == "containers":
		action := p[2] == "stop" || p[2] == "rename" || p[2] == "start"
		return method == "POST" && action && objectID.MatchString(p[1])
	case len(p) == 2 && p[0] == "containers":
		return method == "DELETE" && objectID.MatchString(p[1])
	case len(p) == 2 && p[0] == "images":
		return method == "DELETE" && imageID.MatchString(p[1])
	case len(p) >= 3 && p[0] == "images" && p[len(p)-1] == "json":
		if method != "GET" {
			return false
		}
		for _, s := range p[1 : len(p)-1] {
			if !imageSegment.MatchString(s) {
				return false
			}
		}
		return true
	}
	return false
}

func (c *Client) request(ctx context.Context, method, path string, query url.Values,
	body []byte, auth string) (io.ReadCloser, error) {
	if !allowed(method, path) {
		return nil, fmt.Errorf("endpoint refused: %s %s", method, path)
	}
	route := path
	if path != "/_ping" && path != "/version" {
		route = "/v" + Version + path
	}
	u := url.URL{Scheme: "http", Host: "docker", Path: route, RawQuery: query.Encode()}
	req, err := http.NewRequestWithContext(ctx, method, u.String(), bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if auth != "" {
		req.Header.Set("X-Registry-Auth", auth)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%s %s: %w", method, path, neterror.Cause(err))
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		defer resp.Body.Close()
		err := fmt.Errorf("%s %s: %w", method, path, Status(resp.StatusCode))
		// A refused create can quote the submitted configuration, its
		// environment included: its message is dropped.
		var reply struct{ Message string }
		decoded := json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&reply) == nil
		if decoded && method+" "+path != "POST /containers/create" {
			if msg := loggable(reply.Message); msg != "" {
				err = fmt.Errorf("%w: %s", err, msg)
			}
		}
		return nil, err
	}
	return resp.Body, nil
}

// urlText matches a URL in free text, up to the next space or quote.
var urlText = regexp.MustCompile(`[a-zA-Z][a-zA-Z0-9+.-]*://[^\s"']*`)

// loggable returns a daemon error message fit for the log: every URL in it is
// replaced by <url>, since a registry can redirect a pull to a signed URL
// whose query is a credential, and it is cut to maxMessage bytes. The rest is
// the daemon's or the registry's own wording, which the structured logger
// quotes and escapes.
func loggable(message string) string {
	s := urlText.ReplaceAllString(message, "<url>")
	if len(s) <= maxMessage {
		return s
	}
	for i := maxMessage; i > 0; i-- {
		if utf8.RuneStart(s[i]) {
			return s[:i] + "..."
		}
	}
	return ""
}

func (c *Client) call(ctx context.Context, method, path string, query url.Values, body []byte, out any) error {
	r, err := c.request(ctx, method, path, query, body, "")
	if err != nil {
		return err
	}
	defer r.Close()
	data, err := io.ReadAll(io.LimitReader(r, maxResponse+1))
	if err != nil {
		return fmt.Errorf("%s %s: %w", method, path, neterror.Cause(err))
	}
	if len(data) > maxResponse {
		return fmt.Errorf("%s %s: response too large", method, path)
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("%s %s: invalid JSON response", method, path)
	}
	return nil
}

// Check verifies that the daemon answers and supports the pinned API version.
func (c *Client) Check(ctx context.Context) error {
	if err := c.call(ctx, "GET", "/_ping", nil, nil, nil); err != nil {
		return err
	}
	var v struct {
		APIVersion    string `json:"ApiVersion"`
		MinAPIVersion string
	}
	if err := c.call(ctx, "GET", "/version", nil, nil, &v); err != nil {
		return err
	}
	lo, err1 := minorVersion(v.MinAPIVersion)
	hi, err2 := minorVersion(v.APIVersion)
	pinned, _ := minorVersion(Version)
	if err1 != nil || err2 != nil || lo > pinned || hi < pinned {
		return fmt.Errorf("daemon supports Engine API %s to %s, not %s", v.MinAPIVersion, v.APIVersion, Version)
	}
	return nil
}

func minorVersion(s string) (int, error) {
	major, minor, ok := strings.Cut(s, ".")
	n, err := strconv.Atoi(minor)
	if !ok || major != "1" || err != nil || n < 0 {
		return 0, errors.New("invalid Engine API version")
	}
	return n, nil
}

// Leftovers returns the IDs of containers, stopped ones included, whose name
// is exactly name.
func (c *Client) Leftovers(ctx context.Context, name string) ([]string, error) {
	filters, _ := json.Marshal(map[string][]string{"name": {"^/" + regexp.QuoteMeta(name) + "$"}})
	query := url.Values{"all": {"1"}, "filters": {string(filters)}}
	var list []struct {
		ID    string
		Names []string
	}
	if err := c.call(ctx, "GET", "/containers/json", query, nil, &list); err != nil {
		return nil, err
	}
	var ids []string
	for _, v := range list {
		for _, n := range v.Names {
			if n != "/"+name {
				continue
			}
			if !objectID.MatchString(v.ID) {
				return nil, errors.New("invalid container ID in list")
			}
			ids = append(ids, v.ID)
		}
	}
	return ids, nil
}

// Inspect reads one container by name or ID.
func (c *Client) Inspect(ctx context.Context, nameOrID string) (recreate.Container, error) {
	var o recreate.Container
	if err := c.call(ctx, "GET", "/containers/"+nameOrID+"/json", nil, nil, &o); err != nil {
		return o, err
	}
	if !objectID.MatchString(o.ID) || o.Config == nil || !imageID.MatchString(o.Image) {
		return o, fmt.Errorf("incomplete inspect of container %s", nameOrID)
	}
	return o, nil
}

// Image reads an image by ID or reference.
func (c *Client) Image(ctx context.Context, ref string) (recreate.Image, error) {
	var o recreate.Image
	if err := c.call(ctx, "GET", "/images/"+ref+"/json", nil, nil, &o); err != nil {
		return o, err
	}
	if !imageID.MatchString(o.ID) || o.Config == nil {
		return o, fmt.Errorf("incomplete inspect of image %s", ref)
	}
	return o, nil
}

// Pull returns the manifest digest reported by the daemon for repo:tag.
// The daemon can report an error after answering 200, so read to the end.
func (c *Client) Pull(ctx context.Context, repo, tag, auth string) (string, error) {
	query := url.Values{"fromImage": {repo}, "tag": {tag}}
	r, err := c.request(ctx, "POST", "/images/create", query, nil, auth)
	if err != nil {
		return "", err
	}
	defer r.Close()
	limited := &io.LimitedReader{R: r, N: maxPull + 1}
	lines := bufio.NewScanner(limited)
	lines.Buffer(make([]byte, 4096), 1<<20)
	var pulled string
	var failure error
	for lines.Scan() {
		var msg struct {
			Status      string
			Error       string
			ErrorDetail *struct{ Message string }
		}
		if err := json.Unmarshal(lines.Bytes(), &msg); err != nil {
			return "", errors.New("pull: invalid progress message")
		}
		if d, ok := strings.CutPrefix(msg.Status, "Digest: "); ok {
			if !imageID.MatchString(d) || (pulled != "" && pulled != d) {
				return "", errors.New("pull: invalid or conflicting manifest digest")
			}
			pulled = d
		}
		if msg.ErrorDetail != nil && msg.Error == "" {
			msg.Error = msg.ErrorDetail.Message
		}
		if msg.Error != "" || msg.ErrorDetail != nil {
			failure = errors.New("pull: daemon reported a failure")
			if text := loggable(msg.Error); text != "" {
				failure = fmt.Errorf("pull: %s", text)
			}
		}
	}
	if err := lines.Err(); err != nil {
		return "", fmt.Errorf("pull: %w", neterror.Cause(err))
	}
	if limited.N == 0 {
		return "", errors.New("pull: oversized progress stream")
	}
	if failure != nil {
		return "", failure
	}
	if pulled == "" {
		return "", errors.New("pull: missing manifest digest")
	}
	return pulled, nil
}

// Stop stops a container with the signal and timeout configured on it.
func (c *Client) Stop(ctx context.Context, id string) error {
	return c.call(ctx, "POST", "/containers/"+id+"/stop", nil, nil, nil)
}

// Rename gives a container a new name.
func (c *Client) Rename(ctx context.Context, id, name string) error {
	return c.call(ctx, "POST", "/containers/"+id+"/rename", url.Values{"name": {name}}, nil, nil)
}

// Create creates a container from a request body and returns its full ID.
func (c *Client) Create(ctx context.Context, name string, body []byte) (string, error) {
	var v struct{ ID string }
	if err := c.call(ctx, "POST", "/containers/create", url.Values{"name": {name}}, body, &v); err != nil {
		return "", err
	}
	if !objectID.MatchString(v.ID) {
		return "", errors.New("create: invalid container ID in reply")
	}
	return v.ID, nil
}

// Start starts a container. A container that is already running counts as
// started (the daemon answers 304).
func (c *Client) Start(ctx context.Context, id string) error {
	err := c.call(ctx, "POST", "/containers/"+id+"/start", nil, nil, nil)
	if errors.Is(err, Status(http.StatusNotModified)) {
		return nil
	}
	return err
}

// Remove deletes a container. Its volumes are always kept: a replacement
// reuses them.
func (c *Client) Remove(ctx context.Context, id string, force bool) error {
	query := url.Values{"v": {"false"}, "force": {strconv.FormatBool(force)}}
	return c.call(ctx, "DELETE", "/containers/"+id, query, nil, nil)
}

// RemoveImage deletes an image without force: the daemon refuses (409) while
// a container still uses it.
func (c *Client) RemoveImage(ctx context.Context, id string) error {
	return c.call(ctx, "DELETE", "/images/"+id, nil, nil, nil)
}
