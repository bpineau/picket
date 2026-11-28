package main

import (
	"io"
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
