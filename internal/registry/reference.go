// Package registry resolves tags over HTTPS. Registry input can supply a
// manifest digest or a scoped token, never a Docker operation.
package registry

import (
	"errors"
	"regexp"
	"strings"

	"github.com/bpineau/picket/internal/credentials"
)

var digest = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
var component = regexp.MustCompile(`^[a-z0-9]+(?:(?:[.]|_{1,2}|-+)[a-z0-9]+)*$`)
var tag = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}$`)

// Reference identifies a repository and tag on a canonical registry.
type Reference struct{ Host, Repo, Tag, Digest string }

// Parse separates a Docker image reference into validated components.
func Parse(s string) (Reference, error) {
	var r Reference
	invalid := errors.New("invalid image reference")
	if len(s) > 512 {
		return r, invalid
	}
	if digest.MatchString(s) {
		r.Digest = s
		return r, nil
	}
	name, d, pin := strings.Cut(s, "@")
	if pin {
		if !digest.MatchString(d) {
			return r, invalid
		}
		r.Digest = d
	}
	r.Tag = "latest"
	if i := strings.LastIndex(name, ":"); i > strings.LastIndex(name, "/") {
		r.Tag = name[i+1:]
		name = name[:i]
	}
	if !tag.MatchString(r.Tag) {
		return r, invalid
	}
	first, rest, slash := strings.Cut(name, "/")
	r.Host = credentials.Hub
	if slash && (strings.ContainsAny(first, ".:") || first == "localhost") {
		r.Host = strings.ToLower(first)
		name = rest
		if !credentials.ValidHost(r.Host) {
			return r, invalid
		}
		if r.Host == "docker.io" || r.Host == "index.docker.io" {
			r.Host = credentials.Hub
		}
	}
	if r.Host == credentials.Hub && !strings.Contains(name, "/") {
		name = "library/" + name
	}
	if len(name) > 255 {
		return r, invalid
	}
	for part := range strings.SplitSeq(name, "/") {
		if !component.MatchString(part) {
			return r, invalid
		}
	}
	r.Repo = name
	return r, nil
}

// Repository returns the pull name understood by Docker Engine.
func (r Reference) Repository() string {
	if r.Host == credentials.Hub {
		return "docker.io/" + r.Repo
	}
	return r.Host + "/" + r.Repo
}

// LocalDigest returns the sole digest for this repository, or "" if unknown.
func (r Reference) LocalDigest(entries []string) string {
	var found string
	for _, s := range entries {
		v, err := Parse(s)
		if err == nil && v.Host == r.Host && v.Repo == r.Repo && v.Digest != "" {
			if found != "" && found != v.Digest {
				return ""
			}
			found = v.Digest
		}
	}
	return found
}

// ContainsDigest compares immutable manifest identities across local aliases.
func ContainsDigest(entries []string, d string) bool {
	if !digest.MatchString(d) {
		return false
	}
	for _, s := range entries {
		if strings.HasSuffix(s, "@"+d) {
			return true
		}
	}
	return false
}
