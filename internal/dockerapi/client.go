// Package dockerapi limits all Engine requests to a fixed Unix socket,
// API version and set of methods and paths.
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

	"github.com/bpineau/picket/internal/recreate"
)

// Version is the pinned Engine API version.
const Version = "1.44"
const maxInspect = 8 << 20
const maxPull = 256 << 20

var object = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]*$`)
var id = regexp.MustCompile(`^[0-9a-f]{64}$`)
var imageID = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
var imagePart = regexp.MustCompile(`^(?:[a-zA-Z0-9][a-zA-Z0-9_.:@-]*|\[[a-fA-F0-9:]+\](?::[0-9]+)?)$`)

// Status is an unsuccessful HTTP response. Its body may contain secrets.
type Status int

// Error reports only the status code from the daemon.
func (s Status) Error() string { return fmt.Sprintf("Docker HTTP %d", s) }

// Client talks only to the daemon at its configured socket.
type Client struct{ http *http.Client }

// New connects all requests to path, without redirects or proxies.
func New(path string) *Client {
	t := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "unix", path)
	}, MaxResponseHeaderBytes: 32768, ResponseHeaderTimeout: 5 * time.Minute}
	return &Client{&http.Client{Transport: t, Timeout: 30 * time.Minute, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
}

func allowed(method, path string) bool {
	switch method + " " + path {
	case "GET /_ping", "GET /version", "GET /containers/json", "POST /containers/create", "POST /images/create":
		return true
	}
	p := strings.Split(strings.TrimPrefix(path, "/"), "/")
	if !strings.HasPrefix(path, "/") || len(p) < 2 {
		return false
	}
	switch p[0] {
	case "containers":
		if len(p) == 2 {
			return method == "DELETE" && id.MatchString(p[1])
		}
		if len(p) != 3 {
			return false
		}
		if method == "GET" {
			return p[2] == "json" && object.MatchString(p[1])
		}
		return method == "POST" && id.MatchString(p[1]) && (p[2] == "stop" || p[2] == "rename" || p[2] == "start")
	case "images":
		if method == "DELETE" {
			return len(p) == 2 && imageID.MatchString(p[1])
		}
		if method != "GET" || len(p) < 3 || p[len(p)-1] != "json" {
			return false
		}
		for _, s := range p[1 : len(p)-1] {
			if !imagePart.MatchString(s) {
				return false
			}
		}
		return true
	}
	return false
}

func (c *Client) request(ctx context.Context, method, path string, q url.Values, body []byte, auth string) (io.ReadCloser, error) {
	if !allowed(method, path) {
		return nil, errors.New("Docker endpoint refused")
	}
	if path != "/_ping" && path != "/version" {
		path = "/v" + Version + path
	}
	u := url.URL{Scheme: "http", Host: "docker", Path: path, RawQuery: q.Encode()}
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
	r, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("Docker %s request failed: %w", method, errors.Unwrap(err))
	}
	if r.StatusCode < 200 || r.StatusCode >= 300 {
		r.Body.Close()
		return nil, fmt.Errorf("%s %s: %w", method, path, Status(r.StatusCode))
	}
	return r.Body, nil
}

func (c *Client) call(ctx context.Context, method, path string, q url.Values, body []byte, out any) error {
	r, err := c.request(ctx, method, path, q, body, "")
	if err != nil {
		return err
	}
	defer r.Close()
	data, err := io.ReadAll(io.LimitReader(r, maxInspect+1))
	if err != nil {
		return err
	}
	if len(data) > maxInspect {
		return errors.New("Docker response too large")
	}
	if out == nil {
		return nil
	}
	if err = json.Unmarshal(data, out); err != nil {
		return errors.New("invalid Docker JSON response")
	}
	return nil
}

func apiMinor(s string) (int, error) {
	a, b, ok := strings.Cut(s, ".")
	minor, err := strconv.Atoi(b)
	if !ok || a != "1" || err != nil || minor < 0 {
		return 0, errors.New("invalid Engine API version")
	}
	return minor, nil
}

// Check verifies daemon connectivity and the supported API interval.
func (c *Client) Check(ctx context.Context) error {
	if err := c.call(ctx, "GET", "/_ping", nil, nil, nil); err != nil {
		return err
	}
	var v struct{ ApiVersion, MinAPIVersion string }
	if err := c.call(ctx, "GET", "/version", nil, nil, &v); err != nil {
		return err
	}
	lo, e1 := apiMinor(v.MinAPIVersion)
	hi, e2 := apiMinor(v.ApiVersion)
	if e1 != nil || e2 != nil || lo > 44 || hi < 44 {
		return errors.New("daemon does not support Engine API " + Version)
	}
	return nil
}

// Leftovers lists exact names, including stopped containers, matching the filter.
func (c *Client) Leftovers(ctx context.Context, name string) ([]string, error) {
	filters, _ := json.Marshal(map[string][]string{"name": {"^/" + regexp.QuoteMeta(name) + "$"}})
	var list []struct {
		ID    string
		Names []string
	}
	err := c.call(ctx, "GET", "/containers/json", url.Values{"all": {"1"}, "filters": {string(filters)}}, nil, &list)
	if err != nil {
		return nil, err
	}
	var ids []string
	for _, v := range list {
		for _, n := range v.Names {
			if n == "/"+name {
				if !id.MatchString(v.ID) {
					return nil, errors.New("invalid leftover ID")
				}
				ids = append(ids, v.ID)
			}
		}
	}
	return ids, nil
}

// Inspect reads one container, including its full ID for subsequent mutations.
func (c *Client) Inspect(ctx context.Context, name string) (recreate.Container, error) {
	var o recreate.Container
	err := c.call(ctx, "GET", "/containers/"+name+"/json", nil, nil, &o)
	if err == nil && (!id.MatchString(o.ID) || o.Config == nil || !imageID.MatchString(o.Image)) {
		err = errors.New("incomplete container inspect")
	}
	return o, err
}

// Image reads an image by local ID or repository reference.
func (c *Client) Image(ctx context.Context, ref string) (recreate.Image, error) {
	var o recreate.Image
	err := c.call(ctx, "GET", "/images/"+ref+"/json", nil, nil, &o)
	if err == nil && (!imageID.MatchString(o.ID) || o.Config == nil) {
		err = errors.New("incomplete image inspect")
	}
	return o, err
}

// Pull drains progress messages, including errors delivered after HTTP success.
func (c *Client) Pull(ctx context.Context, repo, tag, auth string) error {
	r, err := c.request(ctx, "POST", "/images/create", url.Values{"fromImage": {repo}, "tag": {tag}}, nil, auth)
	if err != nil {
		return err
	}
	defer r.Close()
	limit := &io.LimitedReader{R: r, N: maxPull + 1}
	scan := bufio.NewScanner(limit)
	scan.Buffer(make([]byte, 4096), 1<<20)
	var result error
	seen := false
	for scan.Scan() {
		var msg struct {
			Error       string
			ErrorDetail *struct{ Message string }
		}
		if err := json.Unmarshal(scan.Bytes(), &msg); err != nil {
			return errors.New("invalid Docker pull progress")
		}
		seen = true
		if msg.Error != "" || msg.ErrorDetail != nil {
			result = errors.New("daemon reported a pull failure")
		}
	}
	if err := scan.Err(); err != nil {
		return err
	}
	if !seen || limit.N == 0 {
		return errors.New("empty or oversized Docker pull response")
	}
	return result
}

// Stop uses the stop timeout and signal already configured on the container.
func (c *Client) Stop(ctx context.Context, id string) error {
	return c.call(ctx, "POST", "/containers/"+id+"/stop", nil, nil, nil)
}

// Rename assigns an operator-derived container name.
func (c *Client) Rename(ctx context.Context, id, name string) error {
	return c.call(ctx, "POST", "/containers/"+id+"/rename", url.Values{"name": {name}}, nil, nil)
}

// Create returns the full ID of the new container.
func (c *Client) Create(ctx context.Context, name string, body []byte) (string, error) {
	var v struct{ ID string }
	if err := c.call(ctx, "POST", "/containers/create", url.Values{"name": {name}}, body, &v); err != nil {
		return "", err
	}
	if !id.MatchString(v.ID) {
		return "", errors.New("invalid created container ID")
	}
	return v.ID, nil
}

// Start starts the specified container.
func (c *Client) Start(ctx context.Context, id string) error {
	return c.call(ctx, "POST", "/containers/"+id+"/start", nil, nil, nil)
}

// Remove deletes a container, always preserving its volumes.
func (c *Client) Remove(ctx context.Context, id string, force bool) error {
	return c.call(ctx, "DELETE", "/containers/"+id, url.Values{"v": {"false"}, "force": {strconv.FormatBool(force)}}, nil, nil)
}

// RemoveImage asks the daemon to delete an unused image without force.
func (c *Client) RemoveImage(ctx context.Context, id string) error {
	return c.call(ctx, "DELETE", "/images/"+id, nil, nil, nil)
}
