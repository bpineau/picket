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
