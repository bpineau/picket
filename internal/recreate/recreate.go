// Package recreate derives the create request of a replacement container from
// the inspect of the old one. It is a pure function of daemon data: runtime
// state and image defaults must never become settings of the replacement.
package recreate

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
)

// Healthcheck is a container health command and its timing, in nanoseconds.
type Healthcheck struct {
	Test          []string `json:",omitempty"`
	Interval      int64    `json:",omitempty"`
	Timeout       int64    `json:",omitempty"`
	StartPeriod   int64    `json:",omitempty"`
	StartInterval int64    `json:",omitempty"`
	Retries       int      `json:",omitempty"`
}

// Config is the part of a container's inspected configuration that can be
// submitted again on creation. A field missing here is dropped on purpose:
// it is either runtime state or set by the daemon.
type Config struct {
	Image           string              `json:",omitempty"`
	Hostname        string              `json:",omitempty"`
	Domainname      string              `json:",omitempty"`
	User            string              `json:",omitempty"`
	WorkingDir      string              `json:",omitempty"`
	StopSignal      string              `json:",omitempty"`
	MacAddress      string              `json:",omitempty"`
	AttachStdin     bool                `json:",omitempty"`
	AttachStdout    bool                `json:",omitempty"`
	AttachStderr    bool                `json:",omitempty"`
	Tty             bool                `json:",omitempty"`
	OpenStdin       bool                `json:",omitempty"`
	StdinOnce       bool                `json:",omitempty"`
	NetworkDisabled bool                `json:",omitempty"`
	Env             []string            `json:",omitempty"`
	Shell           []string            `json:",omitempty"`
	OnBuild         []string            `json:",omitempty"`
	Cmd             *[]string           `json:",omitempty"`
	Entrypoint      *[]string           `json:",omitempty"`
	Labels          map[string]string   `json:",omitempty"`
	ExposedPorts    map[string]struct{} `json:",omitempty"`
	Volumes         map[string]struct{} `json:",omitempty"`
	Healthcheck     *Healthcheck        `json:",omitempty"`
	StopTimeout     *int                `json:",omitempty"`
}

// HasHealthcheck reports whether the configuration defines a health command.
func (c *Config) HasHealthcheck() bool {
	h := c.Healthcheck
	return h != nil && len(h.Test) > 0 && h.Test[0] != "NONE"
}

// Endpoint is the part of a network endpoint that can be submitted again on
// creation; the daemon assigns the rest (endpoint ID, dynamic address,
// gateway, MAC address).
type Endpoint struct {
	Aliases    []string          `json:",omitempty"`
	Links      []string          `json:",omitempty"`
	DriverOpts map[string]string `json:",omitempty"`
	IPAMConfig *struct {
		IPv4Address  string   `json:",omitempty"`
		IPv6Address  string   `json:",omitempty"`
		LinkLocalIPs []string `json:",omitempty"`
	} `json:",omitempty"`
}

// Container is a container inspect: its configuration and observed state.
// HostConfig stays raw so that every host setting is submitted again as is.
type Container struct {
	ImageManifestDescriptor *struct {
		Digest   string
		Platform *Platform
	}
	ID         string
	Name       string // with Docker's leading slash
	Image      string // image ID
	Config     *Config
	HostConfig map[string]json.RawMessage
	Mounts     []struct {
		Type        string
		Name        string
		Destination string
		RW          bool
	}
	NetworkSettings struct {
		Networks map[string]Endpoint
	}
	State struct {
		Running    bool
		Paused     bool
		Restarting bool
		StartedAt  string // identifies one run of the container
		Health     *struct{ Status string }
	}
	RestartCount int
}

// Active reports whether the container runs and serves: running, neither
// paused nor restarting.
func (c *Container) Active() bool {
	return c.State.Running && !c.State.Paused && !c.State.Restarting
}

// Healthy reports whether the container is active and its healthcheck passes.
func (c *Container) Healthy() bool {
	return c.Active() && c.State.Health != nil && c.State.Health.Status == "healthy"
}

// Image is an image inspect: its ID, the defaults it gives its containers,
// and the registry digests it is known by.
type Image struct {
	ID          string
	Config      *Config
	RepoDigests []string
	Platform
	Descriptor *struct{ Digest string }
}

// ManifestID identifies the content Docker selected for this container. In
// the classic store Image is the config ID. In the containerd store Image
// may name the entire index, even when a particular variant was selected.
func (c *Container) ManifestID() string {
	if c.ImageManifestDescriptor != nil {
		return c.ImageManifestDescriptor.Digest
	}
	return c.Image
}

// ManifestID returns the corresponding identity from an image inspect.
func (i *Image) ManifestID() string {
	if i.Descriptor != nil {
		return i.Descriptor.Digest
	}
	return i.ID
}

// Platform identifies a Linux image variant in an OCI index.
type Platform struct {
	Os           string `json:"os"`
	Architecture string `json:"architecture"`
	Variant      string `json:"variant,omitempty"`
}

// PlatformName formats a platform for Docker pull and create requests.
func (p Platform) PlatformName() string {
	if p.Os == "" || p.Architecture == "" {
		return ""
	}
	s := p.Os + "/" + p.Architecture
	if p.Variant != "" {
		s += "/" + p.Variant
	}
	return s
}

// Derive returns the create request for a replacement of old, running its
// image reference again: old's configuration minus the defaults of its image
// (so that the new image's defaults apply), its host configuration as is, its
// volumes, and its network endpoints without runtime fields. Neither argument
// is modified.
func Derive(old Container, image Image) ([]byte, error) {
	if old.Config == nil || image.Config == nil || old.HostConfig == nil {
		return nil, errors.New("incomplete inspect configuration")
	}
	autoRemove, err := hostField[bool](old.HostConfig, "AutoRemove")
	if err != nil {
		return nil, err
	}
	if autoRemove {
		// Stopping it would delete it, and with it the rollback copy.
		return nil, errors.New("cannot replace an auto-remove container safely")
	}
	config := withoutDefaults(*old.Config, *image.Config)
	mode, err := hostField[string](old.HostConfig, "NetworkMode")
	if err != nil {
		return nil, err
	}
	switch {
	case strings.HasPrefix(mode, "container:"):
		// The names come from the namespace's owner, and Docker refuses
		// them on a container that joins it.
		config.Hostname, config.Domainname = "", ""
	case len(old.ID) >= 12 && config.Hostname == old.ID[:12]:
		config.Hostname = "" // Docker's default; the replacement gets its own
	}
	host := maps.Clone(old.HostConfig)
	if err := preserveVolumes(old, host); err != nil {
		return nil, err
	}
	networking := endpoints(old, mode)
	return json.Marshal(struct {
		Config
		HostConfig       map[string]json.RawMessage
		NetworkingConfig *networkingConfig `json:",omitempty"`
	}{config, host, networking})
}

// withoutDefaults removes from c every value equal to its image's default d.
// An operator value that happens to equal the default is removed too: the two
// cannot be told apart.
func withoutDefaults(c, d Config) Config {
	inherited := make(map[string]bool, len(d.Env))
	for _, v := range d.Env {
		inherited[v] = true
	}
	c.Env = slices.DeleteFunc(slices.Clone(c.Env), func(v string) bool { return inherited[v] })
	c.Labels = overrides(c.Labels, d.Labels)
	c.Volumes = overrides(c.Volumes, d.Volumes)
	c.ExposedPorts = overrides(c.ExposedPorts, d.ExposedPorts)
	clearIfEqual(&c.Cmd, d.Cmd)
	clearIfEqual(&c.Entrypoint, d.Entrypoint)
	c.Healthcheck = healthOverrides(c.Healthcheck, d.Healthcheck)
	clearIfEqual(&c.Shell, d.Shell)
	clearIfEqual(&c.OnBuild, d.OnBuild)
	clearIfEqual(&c.User, d.User)
	clearIfEqual(&c.StopSignal, d.StopSignal)
	clearIfEqual(&c.WorkingDir, d.WorkingDir)
	return c
}

// overrides returns the entries of effective that are not the image's own.
func overrides[V comparable](effective, defaults map[string]V) map[string]V {
	out := maps.Clone(effective)
	maps.DeleteFunc(out, func(k string, v V) bool {
		d, ok := defaults[k]
		return ok && d == v
	})
	return out
}

// healthOverrides keeps the healthcheck fields the operator set. Docker fills
// each field left unset from the image, one by one, so a single override (the
// retries, say) leaves the image's command in the inspect: kept whole, it
// would freeze the old image's command into the replacement.
func healthOverrides(c, d *Healthcheck) *Healthcheck {
	if c == nil || d == nil {
		return c
	}
	h := *c
	if slices.Equal(h.Test, d.Test) {
		h.Test = nil
	}
	clearIfEqual(&h.Interval, d.Interval)
	clearIfEqual(&h.Timeout, d.Timeout)
	clearIfEqual(&h.StartPeriod, d.StartPeriod)
	clearIfEqual(&h.StartInterval, d.StartInterval)
	clearIfEqual(&h.Retries, d.Retries)
	if reflect.DeepEqual(h, Healthcheck{}) {
		return nil
	}
	return &h
}

// clearIfEqual resets *field to its zero value when it equals the default.
func clearIfEqual[T any](field *T, def T) {
	if reflect.DeepEqual(*field, def) {
		var zero T
		*field = zero
	}
}

// hostField decodes one HostConfig field, the zero value when it is absent.
func hostField[T any](host map[string]json.RawMessage, key string) (T, error) {
	var v T
	raw := host[key]
	if raw == nil {
		return v, nil
	}
	if err := json.Unmarshal(raw, &v); err != nil {
		return v, fmt.Errorf("HostConfig.%s: %w", key, err)
	}
	return v, nil
}

type networkingConfig struct {
	EndpointsConfig map[string]Endpoint
}

// endpoints returns the network endpoints to create, or nil when the network
// mode shares another namespace (host, none, container:<id>) and so accepts
// none.
func endpoints(old Container, mode string) *networkingConfig {
	shared := mode == "host" || mode == "none" || strings.HasPrefix(mode, "container:")
	if shared || len(old.NetworkSettings.Networks) == 0 {
		return nil
	}
	return &networkingConfig{old.NetworkSettings.Networks}
}

// preserveVolumes makes every volume of old explicit in host, so that the
// replacement mounts the same volumes instead of fresh anonymous ones: Docker
// allocates a new anonymous volume for a mount that names no source. It
// rewrites destination-only Binds and source-less volume Mounts, and adds a
// volume Mount for each remaining volume of old, such as one declared by the
// image.
func preserveVolumes(old Container, host map[string]json.RawMessage) error {
	volumes := map[string]string{} // destination -> volume name
	for _, m := range old.Mounts {
		if m.Type != "volume" {
			continue
		}
		if m.Name == "" || m.Destination == "" {
			return errors.New("incomplete volume inspect")
		}
		volumes[m.Destination] = m.Name
	}
	covered := map[string]bool{}

	binds, err := hostField[[]string](host, "Binds")
	if err != nil {
		return err
	}
	for i, b := range binds {
		first, rest, hasColon := strings.Cut(b, ":")
		// "/dst" and "/dst:ro" name no source; "src:/dst[:mode]" does.
		destinationOnly := !hasColon || !strings.HasPrefix(rest, "/")
		if name := volumes[first]; name != "" && destinationOnly {
			binds[i] = name + ":" + b
			covered[first] = true
		} else if hasColon {
			destination, _, _ := strings.Cut(rest, ":")
			covered[destination] = true
		}
	}
	if len(binds) > 0 {
		host["Binds"] = rawJSON(binds)
	}

	mounts, err := hostField[[]json.RawMessage](host, "Mounts")
	if err != nil {
		return err
	}
	for i, raw := range mounts {
		var m struct{ Type, Source, Target string }
		if err := json.Unmarshal(raw, &m); err != nil {
			return fmt.Errorf("HostConfig.Mounts: %w", err)
		}
		covered[m.Target] = true
		if m.Type != "volume" || m.Source != "" {
			continue
		}
		name := volumes[m.Target]
		if name == "" {
			return errors.New("missing source for anonymous mount")
		}
		if mounts[i], err = setField(raw, "Source", name); err != nil {
			return err
		}
	}
	for _, v := range old.Mounts {
		if v.Type == "volume" && !covered[v.Destination] {
			mounts = append(mounts, rawJSON(struct {
				Type, Source, Target string
				ReadOnly             bool
			}{"volume", v.Name, v.Destination, !v.RW}))
		}
	}
	if len(mounts) > 0 {
		host["Mounts"] = rawJSON(mounts)
	}
	return nil
}

// setField returns the JSON object raw with key set to value, keeping every
// other field byte for byte.
func setField(raw json.RawMessage, key string, value any) (json.RawMessage, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, err
	}
	fields[key] = rawJSON(value)
	return rawJSON(fields), nil
}

// rawJSON encodes values that cannot fail to encode (strings, bools, and
// structures of them).
func rawJSON(v any) json.RawMessage {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return b
}
