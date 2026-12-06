package updater

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bpineau/picket/internal/recreate"
)

func decode(t *testing.T, s string) recreate.Container {
	t.Helper()
	var c recreate.Container
	if err := json.Unmarshal([]byte(s), &c); err != nil {
		t.Fatal(err)
	}
	return c
}

// outside makes findSelf see a host, not a container.
func outside(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	at(t, filepath.Join(dir, "no-mountinfo"), filepath.Join(dir, "no-dockerenv"))
}

func at(t *testing.T, mountinfo, dockerenv string) {
	t.Helper()
	savedMounts, savedEnv := mountinfoPath, dockerenvPath
	mountinfoPath, dockerenvPath = mountinfo, dockerenv
	t.Cleanup(func() { mountinfoPath, dockerenvPath = savedMounts, savedEnv })
}

func TestFindSelf(t *testing.T) {
	dir := t.TempDir()
	mounts := filepath.Join(dir, "mountinfo")
	env := filepath.Join(dir, "dockerenv")
	write := func(path, content string) {
		if err := os.WriteFile(path, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	line := "31 25 8:1 /var/lib/docker/containers/" + oldID + "/hostname /etc/hostname rw - ext4 /dev/root rw\n"

	write(mounts, "short line\n"+line)
	at(t, mounts, env)
	u := &Updater{}
	if err := u.findSelf(); err != nil || u.SelfID != oldID {
		t.Fatal("in a container:", u.SelfID, err)
	}

	write(mounts, "31 25 8:1 / / rw - ext4 /dev/root rw\n")
	u = &Updater{}
	if err := u.findSelf(); err != nil || u.SelfID != "" {
		t.Fatal("on a host:", u.SelfID, err)
	}
	write(env, "")
	if err := u.findSelf(); err == nil {
		t.Fatal("a container without an ID in its mounts must not run")
	}

	at(t, dir, env) // a directory: open succeeds, reading fails
	if err := (&Updater{}).findSelf(); err == nil {
		t.Fatal("unreadable mountinfo accepted")
	}
	if _, err := ContainerID(strings.NewReader(strings.Repeat("x", 4<<20+1))); err == nil {
		t.Fatal("oversized mountinfo accepted")
	}
}

func TestPrepare(t *testing.T) {
	f := setup(t)
	dir := t.TempDir()
	env := filepath.Join(dir, "dockerenv")
	if err := os.WriteFile(env, nil, 0600); err != nil {
		t.Fatal(err)
	}
	at(t, filepath.Join(dir, "no-mountinfo"), env) // in a container, ID unknown
	if err := f.u.prepare(t.Context()); err == nil {
		t.Fatal("started without knowing its own container")
	}

	f = setup(t)
	outside(t)
	f.calls = []call{{"GET /_ping", "", 500}}
	if err := f.u.prepare(t.Context()); err == nil {
		t.Fatal("no daemon")
	}

	f = setup(t)
	outside(t)
	f.u.Names = []string{"gone", "pinned"}
	pinned := strings.Replace(f.container(oldID, "pinned", true, ""), f.ref, f.ref+"@"+prevDigest, 1)
	f.calls = []call{
		get("/_ping", "OK"), get("/version", `{"ApiVersion":"1.52","MinAPIVersion":"1.44"}`),
		{"GET /containers/gone/json", "", 404}, // reported by the cycle
		get("/containers/pinned/json", pinned), // no credentials needed
	}
	if err := f.u.prepare(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func TestCredentialHelperStopsPicket(t *testing.T) {
	f := setup(t)
	outside(t)
	config := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(config, []byte(`{"credsStore":"desktop"}`), 0600); err != nil {
		t.Fatal(err)
	}
	f.u.CredentialsFile = config
	f.calls = []call{
		get("/_ping", "OK"), get("/version", `{"ApiVersion":"1.52","MinAPIVersion":"1.44"}`),
		get("/containers/web/json", f.container(oldID, "web", true, "")),
	}
	if code := f.u.Run(t.Context(), nil); code != 2 {
		t.Fatal(code)
	}
}

func TestCompleteSelfUpdateRefusals(t *testing.T) {
	ping := []call{get("/_ping", "OK"), get("/version", `{"ApiVersion":"1.52","MinAPIVersion":"1.44"}`), {"GET /containers/web/json", "", 404}}
	for _, tc := range []struct {
		name string
		self call
		more []call
		ok   bool
	}{
		{"self not found", call{"GET /containers/" + newID + "/json", "", 500}, nil, false},
		{"another container", get("/containers/"+newID+"/json", ""), nil, false},
		{"restarted under the recovery name", get("/containers/"+newID+"/json", "web-picket-old"), nil, false},
		{"not watched", get("/containers/"+newID+"/json", "other"), nil, true},
		{"leftover list fails", get("/containers/"+newID+"/json", "web"), []call{{"GET /containers/json", "", 500}}, false},
		{"no predecessor", get("/containers/"+newID+"/json", "web"), []call{get("/containers/json", "[]")}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := setup(t)
			outside(t)
			f.u.SelfID = newID
			switch tc.self.body {
			case "":
			default:
				tc.self.body = f.container(newID, tc.self.body, true, "")
			}
			if tc.name == "another container" {
				tc.self.body = f.container(oldID, "web", true, "")
			}
			f.calls = append(append(append([]call{}, ping...), tc.self), tc.more...)
			if err := f.u.prepare(t.Context()); (err == nil) != tc.ok {
				t.Fatal(err)
			}
		})
	}
}

func TestTakeoverRefusals(t *testing.T) {
	for _, step := range []string{"inspect", "ambiguous", "reference", "previous image", "successor image", "no digest", "proof", "predecessor changed", "replacement changed", "remove"} {
		t.Run(step, func(t *testing.T) {
			f := setup(t)
			self := decode(t, f.container(newID, "web", true, ""))
			predecessor := f.container(oldID, "web-picket-old", true, "")
			if step == "reference" {
				self.Config.Image = "Not A Reference"
				predecessor = strings.Replace(predecessor, f.ref, "Not A Reference", 1)
			}
			script := []call{get("/containers/"+oldID+"/json", predecessor)}
			calls := map[string][]call{
				"inspect":   {{"GET /containers/" + oldID + "/json", "", 500}},
				"ambiguous": {get("/containers/"+oldID+"/json", f.container(oldID, "other", true, ""))},
				"reference": script,
			}
			script = append(script, get("/images/"+oldImage+"/json", f.image(oldImage, prevDigest)))
			calls["previous image"] = append(script[:1:1], call{"GET /images/" + oldImage + "/json", "", 500})
			calls["successor image"] = append(append([]call{}, script...), call{"GET /images/" + newImage + "/json", "", 500})
			calls["no digest"] = append(append([]call{}, script...), get("/images/"+newImage+"/json", f.image(newImage)))
			script = append(script, get("/images/"+newImage+"/json", f.image(newImage, nextDigest)))
			calls["proof"] = append(append([]call{}, script...), get("/containers/"+newID+"/json", f.container(newID, "web", false, "")))
			running := get("/containers/"+newID+"/json", f.container(newID, "web", true, ""))
			script = append(script, running, running)
			calls["predecessor changed"] = append(append([]call{}, script...), get("/containers/"+oldID+"/json", f.container(oldID, "web", true, "")))
			script = append(script, get("/containers/"+oldID+"/json", predecessor))
			calls["replacement changed"] = append(append([]call{}, script...), get("/containers/web/json", f.container(oldID, "web", true, "")))
			script = append(script, get("/containers/web/json", f.container(newID, "web", true, "")))
			calls["remove"] = append(append([]call{}, script...), call{"DELETE /containers/" + oldID + "?force=true&v=false", "", 500})
			f.calls = calls[step]
			if err := f.u.takeover(t.Context(), "web", self, oldID); err == nil {
				t.Fatal("took over")
			}
		})
	}
}
