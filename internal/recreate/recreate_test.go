package recreate

import (
	"encoding/json"
	"reflect"
	"testing"
)

func TestDerive(t *testing.T) {
	const inspect = `{"Id":"aaaaaaaaaaaa123","Config":{"Image":"example/web:latest","Hostname":"aaaaaaaaaaaa","Env":["A=1","B=override"],"Cmd":["serve"],"Entrypoint":["custom"],"Labels":{"image":"old","com.docker.compose.service":"web"},"Healthcheck":{"Test":["CMD","check"]},"ExposedPorts":{"80/tcp":{},"443/tcp":{}},"Volumes":{"/data":{}},"StopSignal":"SIGQUIT","WorkingDir":"/app","User":"123","Shell":["sh"],"StopTimeout":42,"Tty":true},"HostConfig":{"NetworkMode":"front","ReadonlyRootfs":true,"Binds":["named:/keep:ro"],"Mounts":[{"Type":"bind","Target":"/src","Source":"/srv/web","ReadOnly":true}]},"Mounts":[{"Type":"volume","Destination":"/data","Name":"abc","RW":true},{"Type":"volume","Destination":"/keep","Name":"named"}],"NetworkSettings":{"Networks":{"front":{"IPAddress":"192.0.2.1","EndpointID":"runtime","Aliases":["web"],"IPAMConfig":{"IPv4Address":"192.0.2.2"},"Links":["api"],"DriverOpts":{"key":"value"}},"back":{}}}}`
	const img = `{"Config":{"Env":["A=1","B=old"],"Cmd":["serve"],"Entrypoint":["old"],"Labels":{"image":"old"},"Healthcheck":{"Test":["CMD","check"]},"ExposedPorts":{"80/tcp":{}},"Volumes":{"/data":{}},"StopSignal":"SIGQUIT","WorkingDir":"/app","User":"123","Shell":["sh"]}}`
	for _, mode := range []string{"front", "host", "none", "container:abc"} {
		t.Run(mode, func(t *testing.T) {
			var c Container
			var i Image
			if err := json.Unmarshal([]byte(inspect), &c); err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal([]byte(img), &i); err != nil {
				t.Fatal(err)
			}
			c.HostConfig["NetworkMode"], _ = json.Marshal(mode)
			before, _ := json.Marshal(c)
			b, err := Derive(c, i)
			if err != nil {
				t.Fatal(err)
			}
			after, _ := json.Marshal(c)
			if string(before) != string(after) {
				t.Fatal("mutated inspect")
			}
			var got map[string]any
			if err = json.Unmarshal(b, &got); err != nil {
				t.Fatal(err)
			}
			want := `{"Image":"example/web:latest","Env":["B=override"],"Entrypoint":["custom"],"Labels":{"com.docker.compose.service":"web"},"ExposedPorts":{"443/tcp":{}},"Tty":true,"StopTimeout":42,"HostConfig":{"ReadonlyRootfs":true,"Binds":["named:/keep:ro"],"Mounts":[{"Type":"bind","Target":"/src","Source":"/srv/web","ReadOnly":true},{"Type":"volume","Target":"/data","Source":"abc","ReadOnly":false}]}}`
			var expected map[string]any
			_ = json.Unmarshal([]byte(want), &expected)
			expected["HostConfig"].(map[string]any)["NetworkMode"] = mode
			if mode == "front" {
				var nw any
				_ = json.Unmarshal([]byte(`{"EndpointsConfig":{"front":{"Aliases":["web"],"IPAMConfig":{"IPv4Address":"192.0.2.2"},"Links":["api"],"DriverOpts":{"key":"value"}},"back":{}}}`), &nw)
				expected["NetworkingConfig"] = nw
			}
			if !reflect.DeepEqual(got, expected) {
				t.Fatalf("got %s\nwant %v", b, expected)
			}
		})
	}
}

func TestAnonymousMountOptionsAndAutoRemoval(t *testing.T) {
	var c Container
	var i Image
	if err := json.Unmarshal([]byte(`{"Config":{"Image":"web"},"HostConfig":{"Mounts":[{"Type":"volume","Target":"/data","VolumeOptions":{"NoCopy":true}}]},"Mounts":[{"Type":"volume","Destination":"/data","Name":"existing","RW":true}]}`), &c); err != nil {
		t.Fatal(err)
	}
	i.Config = &Config{}
	b, err := Derive(c, i)
	if err != nil {
		t.Fatal(err)
	}
	var out struct {
		HostConfig struct {
			Mounts []struct {
				Source        string
				VolumeOptions struct{ NoCopy bool }
			}
		}
	}
	if err = json.Unmarshal(b, &out); err != nil {
		t.Fatal(err)
	}
	if len(out.HostConfig.Mounts) != 1 || out.HostConfig.Mounts[0].Source != "existing" || !out.HostConfig.Mounts[0].VolumeOptions.NoCopy {
		t.Fatal("lost mount options")
	}
	c.HostConfig["AutoRemove"] = json.RawMessage("true")
	if _, err = Derive(c, i); err == nil {
		t.Fatal("cannot roll back auto-removal")
	}
}

func TestAnonymousBindModes(t *testing.T) {
	var old Container
	err := json.Unmarshal([]byte(`{"Config":{"Image":"web"},"HostConfig":{"Binds":["/data:ro","/cache"]},"Mounts":[{"Type":"volume","Name":"saved","Destination":"/data"},{"Type":"volume","Name":"cache","Destination":"/cache"}]}`), &old)
	if err != nil {
		t.Fatal(err)
	}
	b, err := Derive(old, Image{Config: &Config{}})
	if err != nil {
		t.Fatal(err)
	}
	var out struct {
		HostConfig struct {
			Binds  []string
			Mounts []json.RawMessage
		}
	}
	if err = json.Unmarshal(b, &out); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(out.HostConfig.Binds, []string{"saved:/data:ro", "cache:/cache"}) || len(out.HostConfig.Mounts) != 0 {
		t.Fatal(string(b))
	}
}

func derive(t *testing.T, container, image string) map[string]any {
	t.Helper()
	var c Container
	var i Image
	if err := json.Unmarshal([]byte(container), &c); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(image), &i); err != nil {
		t.Fatal(err)
	}
	b, err := Derive(c, i)
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatal(err)
	}
	return got
}

func TestHealthcheckKeepsOnlyOverriddenFields(t *testing.T) {
	// The operator changed only the retries; Docker filled the rest from the image.
	got := derive(t,
		`{"Config":{"Image":"web","Healthcheck":{"Test":["CMD","old-check"],"Interval":5,"Retries":4}},"HostConfig":{}}`,
		`{"Config":{"Healthcheck":{"Test":["CMD","old-check"],"Interval":5,"Retries":2}}}`)
	want := map[string]any{"Retries": float64(4)}
	if !reflect.DeepEqual(got["Healthcheck"], want) {
		t.Fatalf("got %v, want %v", got["Healthcheck"], want)
	}

	got = derive(t,
		`{"Config":{"Image":"web","Healthcheck":{"Test":["NONE"]}},"HostConfig":{}}`,
		`{"Config":{"Healthcheck":{"Test":["CMD","check"]}}}`)
	if !reflect.DeepEqual(got["Healthcheck"], map[string]any{"Test": []any{"NONE"}}) {
		t.Fatal("disabled healthcheck lost:", got["Healthcheck"])
	}
}

func TestSharedNetworkNamespaceDropsInheritedNames(t *testing.T) {
	got := derive(t,
		`{"Id":"aaaaaaaaaaaa1","Config":{"Image":"web","Hostname":"owner","Domainname":"example.com"},"HostConfig":{"NetworkMode":"container:owner"}}`,
		`{"Config":{}}`)
	if got["Hostname"] != nil || got["Domainname"] != nil {
		t.Fatal("inherited names kept:", got)
	}
}
