package updater

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/bpineau/picket/internal/dockerapi"
	"github.com/bpineau/picket/internal/recreate"
	"github.com/bpineau/picket/internal/registry"
)

var oldID = strings.Repeat("a", 64)
var newID = strings.Repeat("b", 64)
var oldImage = "sha256:" + strings.Repeat("c", 64)
var newImage = "sha256:" + strings.Repeat("d", 64)
var movedDigest = "sha256:" + strings.Repeat("1", 64)
var prevDigest = "sha256:" + strings.Repeat("e", 64)
var nextDigest = "sha256:" + strings.Repeat("f", 64)

type call struct {
	request, body string
	status        int
}

func get(path, body string) call { return call{"GET " + path, body, 200} }
func post(path string) call      { return call{"POST " + path, "", 204} }
func remove(id string, force bool) call {
	return call{fmt.Sprintf("DELETE /containers/%s?force=%t&v=false", id, force), "", 204}
}

type fixture struct {
	u      *Updater
	logs   bytes.Buffer
	ref    string
	calls  []call
	cursor int
	delay  atomic.Int64 // nanoseconds before each daemon reply

	mu      sync.Mutex
	created string // body of the last create request
}

func setup(t *testing.T) *fixture {
	t.Helper()
	f := new(fixture)
	reg := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v2/web/manifests/latest" {
			t.Error(r.URL.Path)
		}
		w.Header().Set("Docker-Content-Digest", nextDigest)
	}))
	t.Cleanup(reg.Close)
	f.ref = strings.TrimPrefix(reg.URL, "https://") + "/web"
	pool := x509.NewCertPool()
	pool.AddCert(reg.Certificate())
	dir, err := os.MkdirTemp("/tmp", "pk")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	path := filepath.Join(dir, "s")
	s := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		full := strings.TrimPrefix(strings.TrimPrefix(r.URL.Path, "/v1.44"), "/v1.49")
		if full != "/_ping" && full != "/version" && full == r.URL.Path {
			t.Error("missing API version", full)
		}
		if full == "/containers/json" {
			if r.URL.Query().Get("all") != "1" || !strings.Contains(r.URL.Query().Get("filters"), "^/web-picket-old$") {
				t.Error("bad leftover filter")
			}
		} else if r.URL.RawQuery != "" {
			full += "?" + r.URL.RawQuery
		}
		actual := r.Method + " " + full
		if actual == "POST /containers/create?name=web&platform=linux%2Farm64" {
			body, _ := io.ReadAll(r.Body)
			f.mu.Lock()
			f.created = string(body)
			f.mu.Unlock()
		}
		if f.cursor >= len(f.calls) {
			t.Errorf("unexpected %s", actual)
			w.WriteHeader(500)
			return
		}
		c := f.calls[f.cursor]
		f.cursor++
		if c.request != actual {
			t.Errorf("call %d: got %s want %s", f.cursor, actual, c.request)
			w.WriteHeader(500)
			return
		}
		time.Sleep(time.Duration(f.delay.Load()))
		if c.status == 0 {
			panic(http.ErrAbortHandler) // disconnect without a reply
		}
		w.WriteHeader(c.status)
		fmt.Fprint(w, c.body)
	}))
	s.Listener.Close()
	s.Listener, err = net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	s.Start()
	t.Cleanup(func() {
		s.Close()
		if f.cursor != len(f.calls) {
			t.Errorf("consumed %d of %d calls", f.cursor, len(f.calls))
		}
	})
	f.u = New(Options{Names: []string{"web"}, Interval: time.Hour, HealthTimeout: 2 * time.Second, Settle: time.Nanosecond, Once: true}, dockerapi.New(path), registry.New(pool, nil), slog.New(slog.NewTextHandler(&f.logs, nil)))
	return f
}

func (f *fixture) container(id, name string, running bool, health string) string {
	image := oldImage
	if id == newID {
		image = newImage
	}
	config := map[string]any{"Image": f.ref}
	state := map[string]any{"Running": running}
	if health != "" {
		config["Healthcheck"] = map[string]any{"Test": []string{"CMD", "check"}}
		state["Health"] = map[string]string{"Status": health}
	}
	b, _ := json.Marshal(map[string]any{"Id": id, "Name": "/" + name, "Image": image, "State": state, "Config": config, "HostConfig": map[string]any{}})
	return string(b)
}

func (f *fixture) image(id string, digests ...string) string {
	var refs []string
	for _, d := range digests {
		refs = append(refs, f.ref+"@"+d)
	}
	b, _ := json.Marshal(refs)
	return fmt.Sprintf(`{"Id":%q,"Os":"linux","Architecture":"arm64","RepoDigests":%s,"Config":{"Labels":{"org.opencontainers.image.revision":"sample"}}}`, id, b)
}
func (f *fixture) initial() []call {
	return []call{
		get("/containers/json", "[]"), get("/containers/web/json", f.container(oldID, "web", true, "")),
		get("/images/"+oldImage+"/json", f.image(oldImage, prevDigest)),
	}
}
func (f *fixture) pull() []call {
	return []call{
		{"POST /images/create?fromImage=" + strings.ReplaceAll(strings.ReplaceAll(f.ref, ":", "%3A"), "/", "%2F") + "&platform=linux%2Farm64&tag=latest", `{"status":"Digest: ` + nextDigest + `"}`, 200},
		get("/images/"+f.ref+"/json", f.image(newImage, nextDigest)), get("/containers/"+oldID+"/json", f.container(oldID, "web", true, "")),
	}
}

func TestTransactions(t *testing.T) {
	failures := []string{
		"", // success
		"tag moved",
		"pull",
		"stop", "lost stop reply", "stopped by another client",
		"rename", "lost rename reply", "rename unknown", "third name",
		"create", "original ID", "wrong image", "start", "health",
		"restore name", "restart old", "remove replacement",
		"self start", "self exits",
		"dry run",
	}
	for _, failure := range failures {
		t.Run(failure, func(t *testing.T) {
			f := setup(t)
			self := strings.HasPrefix(failure, "self")
			if self {
				f.u.SelfID = oldID
			}
			script := f.initial()
			rollback := func(created, renamed bool) {
				if created {
					c := remove(newID, !self)
					if failure == "remove replacement" {
						c.status = 500
						script = append(script, c)
						return
					}
					script = append(script, c)
				}
				if renamed {
					c := post("/containers/" + oldID + "/rename?name=web")
					if failure == "restore name" {
						c.status = 500
						script = append(script, c, get("/containers/"+oldID+"/json", f.container(oldID, "web-picket-old", false, "")))
						return
					}
					script = append(script, c)
				}
				if !self {
					c := post("/containers/" + oldID + "/start")
					if failure == "restart old" {
						c.status = 500
					}
					script = append(script, c)
				}
			}
			build := func() {
				if failure == "dry run" {
					f.u.DryRun = true
					return
				}
				pull := f.pull()
				if failure == "tag moved" {
					pull[0].body = `{"status":"Digest: ` + movedDigest + `"}`
					pull[1].body = f.image(newImage, nextDigest, movedDigest)
				}
				if failure == "pull" {
					pull[0].body = `{"error":"manifest unknown"}`
					script = append(script, pull[0])
					return
				}
				script = append(script, pull...)
				if !self {
					c := post("/containers/" + oldID + "/stop")
					switch failure {
					case "stop":
						c.status = 409
						script = append(script, c)
						return
					case "lost stop reply":
						c.status = 0
						script = append(script, c, get("/containers/"+oldID+"/json", f.container(oldID, "web", false, "")))
					case "stopped by another client":
						c.status = 304
						script = append(script, c)
						return
					default:
						script = append(script, c)
					}
				}
				c := post("/containers/" + oldID + "/rename?name=web-picket-old")
				if failure == "rename" || failure == "lost rename reply" {
					c.status = 500
					name := "web"
					if failure == "lost rename reply" {
						name += "-picket-old"
					}
					script = append(script, c, get("/containers/"+oldID+"/json", f.container(oldID, name, false, "")))
					rollback(false, failure == "lost rename reply")
					return
				}
				if failure == "third name" {
					c.status = 500
					script = append(script, c, get("/containers/"+oldID+"/json", f.container(oldID, "other", false, "")))
					return
				}
				if failure == "rename unknown" {
					// Neither the rename nor the inspect answers: picket renames
					// back anyway, which fails if the rename never happened.
					c.status = 500
					script = append(script, c, call{"GET /containers/" + oldID + "/json", "", 500})
					back := post("/containers/" + oldID + "/rename?name=web")
					back.status = 500
					script = append(script, back, call{"GET /containers/" + oldID + "/json", "", 500})
					return
				}
				script = append(script, c)
				create := call{"POST /containers/create?name=web&platform=linux%2Farm64", fmt.Sprintf(`{"Id":%q}`, newID), 201}
				if failure == "original ID" {
					create.body = fmt.Sprintf(`{"Id":%q}`, oldID)
					script = append(script, create)
					rollback(false, true)
					return
				}
				if failure == "create" || failure == "restore name" || failure == "restart old" {
					create.status = 500
					script = append(script, create)
					rollback(false, true)
					return
				}
				script = append(script, create)
				c = get("/containers/"+newID+"/json", f.container(newID, "web", false, ""))
				if failure == "health" {
					c.body = f.container(newID, "web", false, "starting")
				}
				if failure == "wrong image" {
					c.body = strings.ReplaceAll(c.body, newImage, oldImage)
					script = append(script, c)
					rollback(true, true)
					return
				}
				script = append(script, c)
				c = post("/containers/" + newID + "/start")
				if failure == "start" || failure == "self start" || failure == "remove replacement" {
					c.status = 500
					script = append(script, c)
					if self {
						// Inspection can fail before the successor is observed stopped.
						script = append(script, call{"GET /containers/" + newID + "/json", "", 500})
						script = append(script, get("/containers/"+newID+"/json", f.container(newID, "web", false, "")))
					}
					rollback(true, true)
					return
				}
				script = append(script, c)
				if failure == "self exits" {
					script = append(script, get("/containers/"+newID+"/json", f.container(newID, "web", false, "")))
					rollback(true, true)
					return
				}
				if failure == "health" {
					f.u.HealthTimeout = 250 * time.Millisecond
					starting := get("/containers/"+newID+"/json", f.container(newID, "web", true, "starting"))
					script = append(script, starting, starting)
					rollback(true, true)
					return
				}
				healthy := f.container(newID, "web", true, "healthy")
				script = append(script,
					get("/containers/"+newID+"/json", healthy), // first active observation
					get("/containers/"+newID+"/json", healthy), // end of settle period
					get("/containers/web/json", healthy),       // cleanup check
					remove(oldID, false),
					get("/images/"+oldImage+"/json", f.image(oldImage, prevDigest)),
					call{"DELETE /images/" + oldImage, "", 409}, // shared: kept
				)
			}
			build()
			f.calls = script
			_, changed, err := f.u.check(t.Context(), "web")
			wantChange := failure == "" || failure == "tag moved" || failure == "lost stop reply"
			wantErr := !wantChange && failure != "dry run"
			if wantErr != (err != nil) || changed != wantChange {
				t.Fatal(changed, err)
			}
			if wantChange && !strings.Contains(f.logs.String(), `msg="image kept" container=web image=`+oldImage+` reason="Docker HTTP 409"`) {
				t.Fatal(f.logs.String())
			}
			if failure == "tag moved" && !strings.Contains(f.logs.String(), "msg=updated container=web image="+f.ref+" from="+prevDigest+" to="+movedDigest) {
				t.Fatal(f.logs.String())
			}
			if failure == "pull" && !strings.Contains(err.Error(), "manifest unknown") {
				t.Fatal("daemon pull error not kept:", err)
			}
			_, blocked := f.u.blocked["web"]
			if (failure == "stop" || failure == "stopped by another client") && blocked {
				t.Fatal("a stop that changed nothing blocked the digest")
			}
			unverified := failure == "restart old" || failure == "rename unknown" || failure == "third name" || failure == "restore name"
			if unverified && !strings.Contains(f.logs.String(), "restored=false") {
				t.Fatal("unverified restoration reported as restored:", f.logs.String())
			}
			if _, ok := f.u.blocked["web"]; ok {
				f.calls = append(f.calls, f.initial()...)
				_, _, err = f.u.check(t.Context(), "web")
				if err == nil || !strings.Contains(f.logs.String(), "msg=blocked") {
					t.Fatal(err)
				}
			}
		})
	}
}

func TestStopObservation(t *testing.T) {
	for _, tc := range []struct {
		timeout *int
		want    time.Duration
	}{
		{nil, 15 * time.Second}, {new(-1), 15 * time.Second}, {new(0), 5 * time.Second},
		{new(60), 65 * time.Second}, {new(3600), 305 * time.Second},
	} {
		if got := stopObservation(tc.timeout); got != tc.want {
			t.Errorf("got %v, want %v", got, tc.want)
		}
	}
}

func TestLostStopReplyIsWatched(t *testing.T) {
	f := setup(t)
	running := f.container(oldID, "web", true, "")
	var old recreate.Container
	if err := json.Unmarshal([]byte(running), &old); err != nil {
		t.Fatal(err)
	}
	// The connection drops, and even the first inspect fails. Docker
	// still completes the stop of the original run.
	f.calls = []call{
		{"POST /containers/" + oldID + "/stop", "", 0},
		{"GET /containers/" + oldID + "/json", "", 500},
		get("/containers/"+oldID+"/json", running),
		get("/containers/"+oldID+"/json", f.container(oldID, "web", false, "")),
	}
	if err := f.u.stop(t.Context(), "web", old); err != nil {
		t.Fatal(err)
	}
}

func TestUnconfirmedStopAcrossCycles(t *testing.T) {
	for _, inspect := range []string{"still running", "unavailable"} {
		t.Run(inspect, func(t *testing.T) {
			f := setup(t)
			f.u.ready = true
			running := f.container(oldID, "web", true, "")
			var old recreate.Container
			if err := json.Unmarshal([]byte(running), &old); err != nil {
				t.Fatal(err)
			}
			old.Config.StopTimeout = new(-1)
			observation := get("/containers/"+oldID+"/json", running)
			if inspect == "unavailable" {
				observation.status = 500
			}
			f.calls = []call{{"POST /containers/" + oldID + "/stop", "", 0}, observation}
			ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
			defer cancel()
			if err := f.u.stop(ctx, "web", old); err == nil {
				t.Fatal("expected unconfirmed stop")
			}

			// No pending update, but the stop might still finish.
			idle := f.initial()
			idle[2].body = f.image(oldImage, nextDigest)
			f.calls = append(f.calls, idle...)
			if code := f.u.Run(t.Context(), nil); code != 1 {
				t.Fatal(code)
			}

			for range 2 {
				f.calls = append(f.calls, get("/containers/json", "[]"), get("/containers/web/json", f.container(oldID, "web", false, "")))
				if code := f.u.Run(t.Context(), nil); code != 1 {
					t.Fatal(code)
				}
			}
			if strings.Count(f.logs.String(), "container stopped after an unconfirmed stop") != 2 {
				t.Fatal(f.logs.String())
			}

			// The operator restarted the original container and stopped it
			// again. That later execution does not inherit the first stop.
			stopped := strings.Replace(f.container(oldID, "web", false, ""), `"State":{`, `"State":{"StartedAt":"2026-01-01T00:00:00Z",`, 1)
			f.calls = append(f.calls, get("/containers/json", "[]"), get("/containers/web/json", stopped))
			if code := f.u.Run(t.Context(), nil); code != 0 {
				t.Fatal(code, f.logs.String())
			}
		})
	}
}

func TestStopLeavesChangedRunAlone(t *testing.T) {
	f := setup(t)
	var old recreate.Container
	if err := json.Unmarshal([]byte(f.container(oldID, "web", true, "")), &old); err != nil {
		t.Fatal(err)
	}
	f.calls = []call{{"POST /containers/" + oldID + "/stop", "", 0}, get("/containers/"+oldID+"/json", f.container(oldID, "other", false, ""))}
	if err := f.u.stop(t.Context(), "web", old); err == nil || !strings.Contains(err.Error(), "changed during stop") {
		t.Fatal(err)
	}
}

func TestSuccessor(t *testing.T) {
	for _, change := range []string{"none", "predecessor restarted", "successor renamed"} {
		t.Run(change, func(t *testing.T) {
			f := setup(t)
			f.u.SelfID = newID
			self := f.container(newID, "web", true, "healthy")
			old := f.container(oldID, "web-picket-old", true, "")
			f.calls = []call{
				get("/_ping", "OK"), get("/version", `{"ApiVersion":"1.52","MinAPIVersion":"1.44"}`),
				get("/containers/web/json", self), get("/containers/"+newID+"/json", self),
				get("/containers/json", fmt.Sprintf(`[{"Id":%q,"Names":["/web-picket-old"]}]`, oldID)),
				get("/containers/"+oldID+"/json", old),
				get("/images/"+oldImage+"/json", f.image(oldImage, prevDigest)), get("/images/"+newImage+"/json", f.image(newImage, nextDigest)),
				get("/containers/"+newID+"/json", self),
			}
			if change == "predecessor restarted" {
				old = strings.Replace(old, `"Running":true`, `"StartedAt":"another run","Running":true`, 1)
			}
			f.calls = append(f.calls, get("/containers/"+oldID+"/json", old))
			switch change {
			case "none":
				f.calls = append(f.calls, get("/containers/web/json", self), remove(oldID, true),
					get("/images/"+oldImage+"/json", f.image(oldImage, prevDigest)), call{"DELETE /images/" + oldImage, "", 200})
			case "successor renamed":
				f.calls = append(f.calls, call{"GET /containers/web/json", "", 404})
			}
			err := f.u.prepare(t.Context())
			if (err == nil) != (change == "none") || strings.Contains(f.logs.String(), "msg=updated") != (err == nil) {
				t.Fatal(err, f.logs.String())
			}
		})
	}
}

func TestCycleSignalsAndRecovery(t *testing.T) {
	f := setup(t)
	f.u.ready = true
	f.u.Once = false
	f.u.DryRun = true
	f.u.Interval = time.Millisecond
	f.u.blocked["web"] = block{nextDigest, time.Now(), fmt.Errorf("failure")}
	f.calls = append(f.initial(), f.initial()...)
	hup := make(chan os.Signal, 1)
	hup <- syscall.SIGHUP
	// Deliver TERM on the second summary, after the HUP retry cleared the error.
	ctx, cancel := context.WithCancel(t.Context())
	f.u.log = slog.New(slog.NewTextHandler(onWrite(func(b []byte) (int, error) {
		f.logs.Write(b)
		if strings.Contains(string(b), "msg=cycle") && strings.Count(f.logs.String(), "msg=cycle") == 2 {
			cancel()
		}
		return len(b), nil
	}), nil))
	if rc := f.u.Run(ctx, hup); rc != 0 {
		t.Fatal(rc)
	}
	for _, want := range []string{"msg=blocked", `msg="error cleared"`, "checked=1 updated=0 failed=1", "checked=1 updated=0 failed=0"} {
		if !strings.Contains(f.logs.String(), want) {
			t.Error(want, f.logs.String())
		}
	}
}

type onWrite func([]byte) (int, error)

func (w onWrite) Write(b []byte) (int, error) { return w(b) }

func TestMountInfo(t *testing.T) {
	id, err := ContainerID(strings.NewReader("31 25 8:1 /docker/100.100/containers/" + oldID + "/hostname /etc/hostname rw - ext4 /dev/root rw"))
	if err != nil || id != oldID {
		t.Fatal(id, err)
	}
}

func TestPassiveLeftover(t *testing.T) {
	f := setup(t)
	f.calls = []call{get("/containers/json", fmt.Sprintf(`[{"Id":%q,"Names":["/web-picket-old"]}]`, oldID))}
	if _, _, err := f.u.check(context.Background(), "web"); err == nil {
		t.Fatal("expected manual recovery")
	}
	if !slices.Contains(strings.Fields(f.logs.String()), "msg=leftover") {
		t.Error(f.logs.String())
	}
}

func TestSelection(t *testing.T) {
	for _, kind := range []string{"pinned", "stopped", "unchanged", "missing", "incompatible daemon"} {
		t.Run(kind, func(t *testing.T) {
			f := setup(t)
			f.u.ready = kind != "incompatible daemon"
			c := f.container(oldID, "web", kind != "stopped", "")
			var code int
			switch kind {
			case "pinned":
				c = strings.Replace(c, f.ref, f.ref+"@"+prevDigest, 1)
				for range 2 {
					f.calls = append(f.calls, get("/containers/json", "[]"), get("/containers/web/json", c))
				}
			case "stopped":
				f.calls = []call{get("/containers/json", "[]"), get("/containers/web/json", c)}
			case "unchanged":
				f.calls = f.initial()
				f.calls[2].body = f.image(oldImage, nextDigest)
			case "missing":
				f.calls = []call{get("/containers/json", "[]"), {"GET /containers/web/json", "", 404}}
				code = 1
			case "incompatible daemon":
				f.u.SelfID = oldID
				f.calls = []call{get("/_ping", "OK"), get("/version", `{"ApiVersion":"1.43","MinAPIVersion":"1.24"}`)}
				code = 1
			}
			if got := f.u.Run(t.Context(), nil); got != code {
				t.Fatal(got, f.logs.String())
			}
			if kind == "pinned" {
				f.u.Run(t.Context(), nil)
				if strings.Count(f.logs.String(), "msg=pinned") != 1 {
					t.Fatal(f.logs.String())
				}
			}
			if !strings.Contains(f.logs.String(), "msg=cycle") {
				t.Fatal(f.logs.String())
			}
		})
	}
}

func TestTermDuringHandover(t *testing.T) {
	f := setup(t)
	done := make(chan struct{})
	close(done)
	f.u.done = done
	f.u.Settle = time.Hour
	f.u.HealthTimeout = time.Second
	f.calls = []call{
		{"GET /containers/" + newID + "/json", "", 500},
		get("/containers/"+newID+"/json", f.container(newID, "web", true, "healthy")),
		get("/containers/"+newID+"/json", f.container(newID, "web", true, "healthy")),
	}
	config := &recreate.Config{Healthcheck: &recreate.Healthcheck{Test: []string{"CMD", "check"}}}
	if err := f.u.awaitTakeover(t.Context(), "web", f.ref, newID, config); err != nil {
		t.Fatal(err)
	}
}

func TestHealthCanRecoverBeforeDeadline(t *testing.T) {
	f := setup(t)
	f.u.HealthTimeout = 5 * time.Second
	for _, status := range []string{"unhealthy", "healthy"} {
		c := f.container(newID, "web", true, status)
		c = strings.Replace(c, "{", `{"RestartCount":1,`, 1)
		f.calls = append(f.calls, get("/containers/"+newID+"/json", c))
	}
	cfg := &recreate.Config{Healthcheck: &recreate.Healthcheck{Test: []string{"CMD", "check"}}}
	if _, err := f.u.prove(t.Context(), newID, cfg); err != nil {
		t.Fatal(err)
	}
}

func TestSameImageUnderANewDigestIsNotReplaced(t *testing.T) {
	f := setup(t)
	pull := f.pull()[:2]
	// The new manifest resolves to the image already running.
	pull[1].body = f.image(oldImage, nextDigest)
	f.calls = append(append(f.initial(), pull...), f.initial()...)
	if _, changed, err := f.u.check(t.Context(), "web"); err != nil || changed {
		t.Fatal(changed, err)
	}
	// A later cycle seeing the same index digest does not pull again.
	if _, changed, err := f.u.check(t.Context(), "web"); err != nil || changed {
		t.Fatal(changed, err)
	}
}

func TestAlreadyRunningDigestLiftsItsBlock(t *testing.T) {
	f := setup(t)
	f.u.blocked["web"] = block{nextDigest, time.Now(), fmt.Errorf("failure")}
	f.calls = f.initial()
	f.calls[2].body = f.image(oldImage, nextDigest) // deployed by hand meanwhile
	if _, _, err := f.u.check(t.Context(), "web"); err != nil {
		t.Fatal(err)
	}
	if _, ok := f.u.blocked["web"]; ok {
		t.Fatal("block kept for a digest already running")
	}
}

func TestExitedReplacementFailsAtOnce(t *testing.T) {
	f := setup(t)
	f.u.HealthTimeout = time.Hour
	f.calls = []call{get("/containers/"+newID+"/json", f.container(newID, "web", false, "starting"))}
	cfg := &recreate.Config{Healthcheck: &recreate.Healthcheck{Test: []string{"CMD", "check"}}}
	if _, err := f.u.prove(t.Context(), newID, cfg); err == nil {
		t.Fatal("waited for an exited container")
	}
}

func TestPulledDigestBeforeReplacement(t *testing.T) {
	for _, tc := range []struct {
		name          string
		digests       []string
		blocked, self bool
		want          string
	}{
		{"tag moved to blocked digest", []string{nextDigest, movedDigest}, true, false, "previous failure"},
		{"tag changed after pull", []string{nextDigest}, false, false, "tag no longer identifies"},
		{"ambiguous successor", []string{movedDigest, nextDigest}, false, true, "unique successor digest"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := setup(t)
			if tc.self {
				f.u.SelfID = oldID
			}
			if tc.blocked {
				f.u.blocked["web"] = block{movedDigest, time.Now(), fmt.Errorf("previous failure")}
			}
			pull := f.pull()[:2]
			pull[0].body = `{"status":"Digest: ` + movedDigest + `"}`
			pull[1].body = f.image(newImage, tc.digests...)
			f.calls = append(f.initial(), pull...)
			if _, changed, err := f.u.check(t.Context(), "web"); changed || err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatal(changed, err)
			}
			if tc.blocked && f.u.blocked["web"].digest != movedDigest {
				t.Fatal("lost block")
			}
		})
	}
}

func TestShortHealthWindowAllowsAnotherProbe(t *testing.T) {
	f := setup(t)
	f.u.HealthTimeout = 400 * time.Millisecond
	for _, status := range []string{"starting", "healthy"} {
		f.calls = append(f.calls, get("/containers/"+newID+"/json", f.container(newID, "web", true, status)))
	}
	cfg := &recreate.Config{Healthcheck: &recreate.Healthcheck{Test: []string{"CMD", "check"}}}
	if _, err := f.u.prove(t.Context(), newID, cfg); err != nil {
		t.Fatal(err)
	}
}

func TestLateHealthReportDoesNotCount(t *testing.T) {
	f := setup(t)
	f.u.HealthTimeout = 50 * time.Millisecond
	f.delay.Store(int64(300 * time.Millisecond)) // every reply
	f.calls = []call{get("/containers/"+newID+"/json", f.container(newID, "web", true, "healthy"))}
	cfg := &recreate.Config{Healthcheck: &recreate.Healthcheck{Test: []string{"CMD", "check"}}}
	if _, err := f.u.prove(t.Context(), newID, cfg); err == nil {
		t.Fatal("accepted a health report after the deadline")
	}
}

func TestReplacementKeepsChangesMadeDuringThePull(t *testing.T) {
	f := setup(t)
	script := f.initial()
	pull := f.pull()
	// The operator raised the memory limit while the pull ran.
	pull[2].body = strings.Replace(pull[2].body, `"HostConfig":{}`, `"HostConfig":{"Memory":67108864}`, 1)
	script = append(script, pull...)
	healthy := f.container(newID, "web", true, "healthy")
	script = append(script,
		post("/containers/"+oldID+"/stop"),
		post("/containers/"+oldID+"/rename?name=web-picket-old"),
		call{"POST /containers/create?name=web&platform=linux%2Farm64", fmt.Sprintf(`{"Id":%q}`, newID), 201},
		get("/containers/"+newID+"/json", f.container(newID, "web", false, "")),
		post("/containers/"+newID+"/start"),
		get("/containers/"+newID+"/json", healthy),
		get("/containers/"+newID+"/json", healthy),
		get("/containers/web/json", healthy),
		remove(oldID, false),
		get("/images/"+oldImage+"/json", f.image(oldImage, prevDigest)),
		call{"DELETE /images/" + oldImage, "", 200},
	)
	f.calls = script
	if _, changed, err := f.u.check(t.Context(), "web"); err != nil || !changed {
		t.Fatal(changed, err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if !strings.Contains(f.created, `"Memory":67108864`) {
		t.Fatal("create used a stale inspect:", f.created)
	}
}

func TestLocalImageIDIsPinned(t *testing.T) {
	id := "sha256:30ecbe150909" + strings.Repeat("0", 52)
	for _, tc := range []struct {
		ref  string
		want bool
	}{
		{"30ecbe150909", true},
		{id, true},
		{"30ecbe150909" + strings.Repeat("0", 52), true},
		{"30ecbe15090a", false}, // another image
		{"busybox", false},
		{"", false},
	} {
		if localImageID(tc.ref, id) != tc.want {
			t.Error(tc)
		}
	}
}

func TestPausedReplacementIsNotProven(t *testing.T) {
	f := setup(t)
	paused := strings.Replace(f.container(newID, "web", true, ""), `"Running":true`, `"Paused":true,"Running":true`, 1)
	f.calls = []call{get("/containers/"+newID+"/json", paused)}
	if _, err := f.u.prove(t.Context(), newID, &recreate.Config{}); err == nil {
		t.Fatal("a paused replacement passed the proof")
	}
}

func TestPulledPlatformMismatchLeavesContainerRunning(t *testing.T) {
	f := setup(t)
	pull := f.pull()[:2]
	pull[1].body = strings.Replace(pull[1].body, "arm64", "amd64", 1)
	f.calls = append(f.initial(), pull...)
	if _, changed, err := f.u.check(t.Context(), "web"); changed || err == nil || !strings.Contains(err.Error(), "platform") {
		t.Fatal(changed, err)
	}
}

func TestChangedDuringPull(t *testing.T) {
	for _, state := range []string{`"Paused":true`, `"Restarting":true`, `"StartedAt":"another run"`} {
		f := setup(t)
		pull := f.pull()
		pull[2].body = strings.Replace(pull[2].body, `"Running":true`, `"Running":true,`+state, 1)
		f.calls = append(f.initial(), pull...)
		if _, changed, err := f.u.check(t.Context(), "web"); changed || err == nil || !strings.Contains(err.Error(), "changed during pull") {
			t.Fatal(state, changed, err)
		}
	}
}

func TestKeepRecoveryCopyWhenReplacementChanges(t *testing.T) {
	for _, state := range []string{"paused", "unhealthy", "new run", "other name"} {
		t.Run(state, func(t *testing.T) {
			f := setup(t)
			body := f.container(newID, "web", true, "healthy")
			switch state {
			case "paused":
				body = strings.Replace(body, `"Running":true`, `"Paused":true,"Running":true`, 1)
			case "unhealthy":
				body = strings.Replace(body, `"healthy"`, `"unhealthy"`, 1)
			case "new run":
				body = strings.Replace(body, `"Running":true`, `"StartedAt":"another run","Running":true`, 1)
			case "other name":
				body = f.container(newID, "other", true, "healthy")
			}
			f.u.pending["web"] = cleanup{oldID: oldID, oldImage: oldImage, proven: containerRun{id: newID}}
			f.calls = []call{get("/containers/web/json", body)}
			if err := f.u.finishCleanup(t.Context(), "web"); err == nil {
				t.Fatal("accepted a changed replacement")
			}
			_, pending := f.u.pending["web"]
			if pending != (state == "paused" || state == "unhealthy") {
				t.Fatal("unexpected cleanup retry", pending)
			}
		})
	}
}

func TestSelfStartWithLostReplies(t *testing.T) {
	f := setup(t)
	f.u.SelfID = oldID
	done := make(chan struct{})
	var once sync.Once
	f.u.done = done
	f.u.log = slog.New(slog.NewTextHandler(onWrite(func(b []byte) (int, error) {
		if strings.Contains(string(b), "successor has not taken over yet") {
			once.Do(func() { close(done) })
		}
		return f.logs.Write(b)
	}), nil))
	f.u.Interval = time.Nanosecond
	f.u.Settle = 50 * time.Millisecond
	f.calls = append(f.initial(), f.pull()...)
	f.calls = append(f.calls,
		post("/containers/"+oldID+"/rename?name=web-picket-old"),
		call{"POST /containers/create?name=web&platform=linux%2Farm64", fmt.Sprintf(`{"Id":%q}`, newID), 201},
		get("/containers/"+newID+"/json", f.container(newID, "web", false, "starting")),
		call{"POST /containers/" + newID + "/start", "", 0},
		call{"GET /containers/" + newID + "/json", "", 500},
		get("/containers/"+newID+"/json", f.container(newID, "web", true, "healthy")),
	)
	if _, _, err := f.u.check(t.Context(), "web"); err != nil {
		t.Fatal(err)
	}
}

func TestContainerdUpdateSelectsTheRunningManifest(t *testing.T) {
	f := setup(t)
	f.calls = []call{get("/_ping", "OK"), get("/version", `{"ApiVersion":"1.49","MinAPIVersion":"1.44"}`)}
	if err := f.u.docker.Check(t.Context()); err != nil {
		t.Fatal(err)
	}
	// Both variants have the same index ID. The original container records
	// which child manifest it uses. Docker returns that child when asked
	// to inspect the index for this platform.
	child := prevDigest
	desc := `"ImageManifestDescriptor":{"Digest":"` + child + `","Platform":{"os":"linux","architecture":"arm64"}},`
	running := strings.Replace(f.container(oldID, "web", true, ""), "{", "{"+desc, 1)
	image := strings.Replace(f.image(child, prevDigest), "{", `{"Descriptor":{"Digest":"`+child+`"},`, 1)
	q := "?platform=" + url.QueryEscape(`{"os":"linux","architecture":"arm64"}`)
	f.calls = append(f.calls, get("/containers/json", "[]"), get("/containers/web/json", running),
		get("/images/"+oldImage+"/json"+q, image), f.pull()[0],
		get("/images/"+f.ref+"/json"+q, strings.ReplaceAll(image, prevDigest, nextDigest)),
		// An operator paused the container after both platform-specific inspects.
		get("/containers/"+oldID+"/json", strings.Replace(running, `"Running":true`, `"Running":true,"Paused":true`, 1)),
	)
	if _, _, err := f.u.check(t.Context(), "web"); err == nil || !strings.Contains(err.Error(), "changed during pull") {
		t.Fatal(err)
	}
}

func TestOlderEngineRequiresAClassicStore(t *testing.T) {
	for _, tc := range []struct {
		driver string
		ok     bool
	}{
		{`[["Backing Filesystem","extfs"]]`, true},
		{`[["driver-type","io.containerd.snapshotter.v1"]]`, false},
	} {
		f := setup(t)
		f.calls = []call{get("/_ping", "OK"), get("/version", `{"ApiVersion":"1.44","MinAPIVersion":"1.24"}`),
			get("/info", `{"DriverStatus":`+tc.driver+`}`)}
		if err := f.u.docker.Check(t.Context()); (err == nil) != tc.ok {
			t.Fatal(err)
		}
	}
}

func TestFailedSelfRollbackStopsOtherUpdates(t *testing.T) {
	f := setup(t)
	f.u.ready = true
	f.u.SelfID = oldID
	f.u.Names = []string{"web", "api"}
	f.calls = append(f.initial(), f.pull()...)
	f.calls = append(f.calls,
		post("/containers/"+oldID+"/rename?name=web-picket-old"),
		call{"POST /containers/create?name=web&platform=linux%2Farm64", fmt.Sprintf(`{"Id":%q}`, newID), 201},
		get("/containers/"+newID+"/json", f.container(newID, "web", false, "")),
		post("/containers/"+newID+"/start"),
		get("/containers/"+newID+"/json", f.container(newID, "web", false, "")),
		// Docker's restart policy brought the successor back before removal.
		call{remove(newID, false).request, "", 409},
	)
	if code := f.u.Run(t.Context(), nil); code != 1 || f.u.ready || !strings.Contains(f.logs.String(), "restored=false") {
		t.Fatal(code, f.logs.String())
	}
}

func TestMalformedImageIsOmittedFromErrors(t *testing.T) {
	f := setup(t)
	f.u.ready = true
	body := strings.Replace(f.container(oldID, "web", true, ""), f.ref, "https://example.com/image?token=SECRET", 1)
	f.calls = []call{get("/containers/json", "[]"), get("/containers/web/json", body)}
	if code := f.u.Run(t.Context(), nil); code != 1 || !strings.Contains(f.logs.String(), "invalid image reference") || strings.Contains(f.logs.String(), "SECRET") {
		t.Fatal(code, f.logs.String())
	}
}
