// Package recreate derives Docker create requests from inspect data.
// Runtime addresses and image defaults must not become operator settings.
package recreate

import (
	"encoding/json"
	"errors"
	"maps"
	"reflect"
	"slices"
	"strings"
)

// Healthcheck is the image health command and its Docker timing options.
type Healthcheck struct {
	Test                                          []string `json:",omitempty"`
	Interval, Timeout, StartPeriod, StartInterval int64    `json:",omitempty"`
	Retries                                       int      `json:",omitempty"`
}

// Config contains the portable container configuration in an Engine inspect.
type Config struct {
	Image                                                                               string              `json:",omitempty"`
	Hostname, Domainname, User, WorkingDir, StopSignal, MacAddress                      string              `json:",omitempty"`
	AttachStdin, AttachStdout, AttachStderr, Tty, OpenStdin, StdinOnce, NetworkDisabled bool                `json:",omitempty"`
	Env, Shell, OnBuild                                                                 []string            `json:",omitempty"`
	Cmd, Entrypoint                                                                     *[]string           `json:",omitempty"`
	Labels                                                                              map[string]string   `json:",omitempty"`
	ExposedPorts, Volumes                                                               map[string]struct{} `json:",omitempty"`
	Healthcheck                                                                         *Healthcheck        `json:",omitempty"`
	StopTimeout                                                                         *int                `json:",omitempty"`
}

// Endpoint contains only the network settings accepted on creation.
type Endpoint struct {
	Aliases, Links []string          `json:",omitempty"`
	DriverOpts     map[string]string `json:",omitempty"`
	IPAMConfig     *struct {
		IPv4Address, IPv6Address string   `json:",omitempty"`
		LinkLocalIPs             []string `json:",omitempty"`
	} `json:",omitempty"`
}

// Container holds the daemon's effective configuration and observed state.
type Container struct {
	ID, Name, Image string
	Config          *Config
	HostConfig      map[string]json.RawMessage
	Mounts          []struct {
		Type, Name, Destination string
		RW                      bool
	}
	NetworkSettings struct{ Networks map[string]Endpoint }
	State           struct {
		Running bool
		Health  *struct{ Status string }
	}
	RestartCount int
}

// Image holds image defaults, identity and local registry digests.
type Image struct {
	ID          string
	Config      *Config
	RepoDigests []string
}

func overrides[V comparable](effective, defaults map[string]V) map[string]V {
	out := maps.Clone(effective)
	maps.DeleteFunc(out, func(k string, v V) bool { d, ok := defaults[k]; return ok && d == v })
	return out
}

// Derive builds the request without changing either inspected object.
func Derive(old Container, image Image) ([]byte, error) {
	if old.Config == nil || image.Config == nil || old.HostConfig == nil {
		return nil, errors.New("incomplete inspect configuration")
	}
	var autoRemove bool
	if raw := old.HostConfig["AutoRemove"]; raw != nil {
		if err := json.Unmarshal(raw, &autoRemove); err != nil {
			return nil, err
		}
	}
	if autoRemove {
		return nil, errors.New("cannot stop an auto-remove container safely")
	}
	c, d := *old.Config, image.Config
	defaults := make(map[string]bool, len(d.Env))
	for _, v := range d.Env {
		defaults[v] = true
	}
	c.Env = slices.DeleteFunc(slices.Clone(c.Env), func(s string) bool { return defaults[s] })
	c.Labels = overrides(c.Labels, d.Labels)
	c.Volumes = overrides(c.Volumes, d.Volumes)
	c.ExposedPorts = overrides(c.ExposedPorts, d.ExposedPorts)
	if reflect.DeepEqual(c.Cmd, d.Cmd) {
		c.Cmd = nil
	}
	if reflect.DeepEqual(c.Entrypoint, d.Entrypoint) {
		c.Entrypoint = nil
	}
	if reflect.DeepEqual(c.Healthcheck, d.Healthcheck) {
		c.Healthcheck = nil
	}
	if slices.Equal(c.Shell, d.Shell) {
		c.Shell = nil
	}
	if slices.Equal(c.OnBuild, d.OnBuild) {
		c.OnBuild = nil
	}
	if c.User == d.User {
		c.User = ""
	}
	if c.StopSignal == d.StopSignal {
		c.StopSignal = ""
	}
	if c.WorkingDir == d.WorkingDir {
		c.WorkingDir = ""
	}
	if len(old.ID) >= 12 && c.Hostname == old.ID[:12] {
		c.Hostname = ""
	}
	host := maps.Clone(old.HostConfig)
	if err := preserveVolumes(old, host); err != nil {
		return nil, err
	}
	var mode string
	if raw := host["NetworkMode"]; raw != nil {
		if err := json.Unmarshal(raw, &mode); err != nil {
			return nil, err
		}
	}
	type networks struct{ EndpointsConfig map[string]Endpoint }
	var network *networks
	if len(old.NetworkSettings.Networks) > 0 && mode != "host" && mode != "none" && !strings.HasPrefix(mode, "container:") {
		network = &networks{old.NetworkSettings.Networks}
	}
	return json.Marshal(struct {
		Config
		HostConfig       map[string]json.RawMessage
		NetworkingConfig *networks `json:",omitempty"`
	}{c, host, network})
}

func preserveVolumes(old Container, host map[string]json.RawMessage) error {
	volumes := map[string]string{}
	for _, v := range old.Mounts {
		if v.Type == "volume" {
			if v.Name == "" || v.Destination == "" {
				return errors.New("incomplete volume inspect")
			}
			volumes[v.Destination] = v.Name
		}
	}
	covered := map[string]bool{}
	var binds []string
	if raw := host["Binds"]; raw != nil {
		if err := json.Unmarshal(raw, &binds); err != nil {
			return err
		}
	}
	for i, b := range binds {
		first, rest, split := strings.Cut(b, ":")
		if source := volumes[first]; source != "" && (!split || !strings.HasPrefix(rest, "/")) {
			// A destination alone, optionally with modes, allocates a fresh volume.
			binds[i] = source + ":" + b
			covered[first] = true
		} else if split {
			dest, _, _ := strings.Cut(rest, ":")
			covered[dest] = true
		}
	}
	if len(binds) > 0 {
		host["Binds"], _ = json.Marshal(binds)
	}
	var mounts []json.RawMessage
	if raw := host["Mounts"]; raw != nil {
		if err := json.Unmarshal(raw, &mounts); err != nil {
			return err
		}
	}
	for i, raw := range mounts {
		var m struct{ Type, Source, Target string }
		if err := json.Unmarshal(raw, &m); err != nil {
			return err
		}
		if m.Type == "volume" && m.Source == "" {
			source := volumes[m.Target]
			if source == "" {
				return errors.New("missing source for anonymous mount")
			}
			var opts map[string]json.RawMessage
			if err := json.Unmarshal(raw, &opts); err != nil {
				return err
			}
			opts["Source"], _ = json.Marshal(source)
			mounts[i], _ = json.Marshal(opts)
		}
		covered[m.Target] = true
	}
	for _, v := range old.Mounts {
		if v.Type != "volume" || covered[v.Destination] {
			continue
		}
		raw, _ := json.Marshal(struct {
			Type, Source, Target string
			ReadOnly             bool
		}{"volume", v.Name, v.Destination, !v.RW})
		mounts = append(mounts, raw)
	}
	if len(mounts) > 0 {
		host["Mounts"], _ = json.Marshal(mounts)
	}
	return nil
}
