package main

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestOptions(t *testing.T) {
	env := map[string]string{"PICKET_CONTAINERS": "web", "PICKET_INTERVAL": "1h"}
	get := func(k string) (string, bool) { v, ok := env[k]; return v, ok }
	o, err := parse([]string{"--interval", "1s"}, get, io.Discard)
	if err != nil || o.interval != time.Second || o.containers[0] != "web" {
		t.Fatal(o, err)
	}
	for _, args := range [][]string{{"--containers", "a,a"}, {"--containers", "x/stop"}, {"--containers", "web-picket-old"}, {"--docker-host", "tcp://example.com"}, {"--settle", "0s"}, {"extra"}} {
		if _, err := parse(args, get, io.Discard); err == nil {
			t.Fatal(args)
		}
	}
}

func TestFlagOverridesInvalidEnvironmentDefault(t *testing.T) {
	get := func(k string) (string, bool) { return "invalid", k == "PICKET_INTERVAL" }
	if _, err := parse([]string{"--containers", "web", "--interval", "5m"}, get, io.Discard); err != nil {
		t.Fatal(err)
	}
}

func TestRun(t *testing.T) {
	noEnv := func(string) (string, bool) { return "", false }
	dir := t.TempDir()
	badConfig := filepath.Join(dir, "config.json")
	if err := os.WriteFile(badConfig, []byte("not json"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		args []string
		code int
	}{
		{"help", []string{"--help"}, 0},
		{"unknown flag", []string{"--nope"}, 2},
		{"bad realm", []string{"--containers", "web", "--auth-realm-host", "nope"}, 2},
		{"bad config", []string{"--containers", "web", "--docker-config", badConfig}, 2},
		// A full start, against a socket where no daemon answers.
		{"no daemon", []string{"--containers", "web", "--once", "--docker-host", "unix://" + filepath.Join(dir, "none.sock")}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var stdout strings.Builder
			if code := run(tc.args, noEnv, &stdout, io.Discard); code != tc.code {
				t.Fatal(code, stdout.String())
			}
			if tc.code == 1 && !strings.Contains(stdout.String(), "msg=start") {
				t.Fatal("no start line:", stdout.String())
			}
		})
	}
}

func TestEnvironmentErrors(t *testing.T) {
	for _, env := range []map[string]string{
		{"PICKET_CONTAINERS": "web", "PICKET_INTERVAL": "soon"},
		{"PICKET_CONTAINERS": "web", "PICKET_ONCE": "maybe"},
	} {
		get := func(k string) (string, bool) { v, ok := env[k]; return v, ok }
		if _, err := parse(nil, get, io.Discard); err == nil {
			t.Error("accepted", env)
		}
	}
	if _, err := parse([]string{"--containers", "web", "--docker-host", "unix://%zz"}, func(string) (string, bool) { return "", false }, io.Discard); err == nil {
		t.Error("accepted an unparsable socket URL")
	}
}
