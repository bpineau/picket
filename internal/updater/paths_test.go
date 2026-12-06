package updater

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/bpineau/picket/internal/recreate"
)

// started gives a container JSON the start time of one of its runs.
func started(container, at string) string {
	return strings.Replace(container, `"Running":`, `"StartedAt":"`+at+`","Running":`, 1)
}

func TestCheckRefusals(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(*fixture) []call
	}{
		{"cleanup fails", func(f *fixture) []call {
			f.u.pending["web"] = cleanup{oldID: oldID, oldImage: oldImage}
			return []call{{"GET /containers/web/json", "", 500}}
		}},
		{"another name", func(f *fixture) []call {
			return []call{get("/containers/json", "[]"), get("/containers/web/json", f.container(oldID, "other", true, ""))}
		}},
		{"paused", func(f *fixture) []call {
			paused := strings.Replace(f.container(oldID, "web", true, ""), `"Running":true`, `"Running":true,"Paused":true`, 1)
			return []call{get("/containers/json", "[]"), get("/containers/web/json", paused)}
		}},
		{"stopped and blocked", func(f *fixture) []call {
			f.u.blocked["web"] = block{nextDigest, time.Now(), errors.New("rollback failed")}
			return []call{get("/containers/json", "[]"), get("/containers/web/json", f.container(oldID, "web", false, ""))}
		}},
		{"leftover and blocked", func(f *fixture) []call {
			f.u.blocked["web"] = block{nextDigest, time.Now(), errors.New("rollback failed")}
			return []call{get("/containers/json", fmt.Sprintf(`[{"Id":%q,"Names":["/web-picket-old"]}]`, oldID))}
		}},
		{"image", func(f *fixture) []call {
			return append(f.initial()[:2], call{"GET /images/" + oldImage + "/json", "", 500})
		}},
		{"credentials", func(f *fixture) []call {
			f.u.CredentialsFile = "/nonexistent/config.json"
			return f.initial()
		}},
		{"registry", func(f *fixture) []call {
			calls := f.initial()
			calls[1].body = strings.Replace(calls[1].body, f.ref, "127.0.0.1:1/web", 1)
			return calls
		}},
		{"unknown platform", func(f *fixture) []call {
			calls := f.initial()
			calls[2].body = strings.Replace(calls[2].body, `"Os":"linux","Architecture":"arm64",`, "", 1)
			return calls
		}},
		{"pulled image", func(f *fixture) []call {
			return append(f.initial(), f.pull()[0], call{"GET /images/" + f.ref + "/json", "", 500})
		}},
		{"inspect after pull", func(f *fixture) []call {
			return append(append(f.initial(), f.pull()[:2]...), call{"GET /containers/" + oldID + "/json", "", 500})
		}},
		{"underivable", func(f *fixture) []call {
			pull := f.pull()
			pull[2].body = strings.Replace(pull[2].body, `"HostConfig":{}`, `"HostConfig":{"AutoRemove":true}`, 1)
			return append(f.initial(), pull...)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := setup(t)
			f.calls = tc.setup(f)
			if _, changed, err := f.u.check(t.Context(), "web"); err == nil || changed {
				t.Fatal(changed, err)
			}
		})
	}
}

func TestCleanup(t *testing.T) {
	f := setup(t)
	f.calls = []call{{"GET /images/" + oldImage + "/json", "", 404}}
	if err := f.u.clean(t.Context(), "web", &cleanup{oldImage: oldImage}); err != nil {
		t.Fatal("an image already gone needs no cleanup:", err)
	}

	f = setup(t)
	f.calls = []call{{"GET /images/" + oldImage + "/json", "", 500}}
	if err := f.u.clean(t.Context(), "web", &cleanup{oldImage: oldImage}); err == nil {
		t.Fatal("inspect error ignored")
	}

	f = setup(t)
	tagged := strings.Replace(f.image(oldImage, prevDigest), "{", `{"RepoTags":["web:backup"],`, 1)
	f.calls = []call{get("/images/"+oldImage+"/json", tagged)}
	if err := f.u.clean(t.Context(), "web", &cleanup{oldImage: oldImage}); err != nil ||
		!strings.Contains(f.logs.String(), `msg="image kept" container=web image=`+oldImage+` reason=tagged`) {
		t.Fatal(err, f.logs.String())
	}

	f = setup(t)
	f.calls = []call{get("/images/"+oldImage+"/json", f.image(oldImage, prevDigest)), {"DELETE /images/" + oldImage, "", 404}}
	if err := f.u.clean(t.Context(), "web", &cleanup{oldImage: oldImage}); err != nil {
		t.Fatal("an image deleted concurrently needs no cleanup:", err)
	}

	f = setup(t)
	running := started(f.container(newID, "web", true, ""), "t1")
	f.u.pending["web"] = cleanup{oldID: oldID, oldImage: oldImage, proven: runOf(decode(t, running))}
	f.calls = []call{get("/containers/web/json", running), {"DELETE /containers/" + oldID + "?force=false&v=false", "", 500}}
	if err := f.u.finishCleanup(t.Context(), "web"); err == nil {
		t.Fatal("removal error ignored")
	}
	if _, kept := f.u.pending["web"]; !kept {
		t.Fatal("a cleanup that failed must be retried")
	}
}

func TestProveRefusals(t *testing.T) {
	f := setup(t)
	f.calls = []call{get("/containers/"+newID+"/json", f.container(oldID, "web", true, ""))}
	if _, err := f.u.prove(t.Context(), newID, &recreate.Config{}); err == nil {
		t.Fatal("accepted another container's state")
	}

	f = setup(t)
	f.calls = []call{
		get("/containers/"+newID+"/json", started(f.container(newID, "web", true, ""), "t1")),
		get("/containers/"+newID+"/json", started(f.container(newID, "web", true, ""), "t2")),
	}
	if _, err := f.u.prove(t.Context(), newID, &recreate.Config{}); err == nil {
		t.Fatal("accepted a restart during the settle period")
	}

	f = setup(t)
	f.u.Settle = time.Hour
	f.calls = []call{get("/containers/"+newID+"/json", f.container(newID, "web", true, ""))}
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if _, err := f.u.prove(ctx, newID, &recreate.Config{}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
}

func TestAwaitTakeoverOutcomes(t *testing.T) {
	health := &recreate.Config{Healthcheck: &recreate.Healthcheck{Test: []string{"CMD", "check"}}}
	f := setup(t)
	f.calls = []call{{"GET /containers/" + newID + "/json", "", 404}}
	if err := f.u.awaitTakeover(t.Context(), "web", f.ref, newID, &recreate.Config{}); err == nil {
		t.Fatal("waited for a successor that is gone")
	}

	f = setup(t)
	f.u.HealthTimeout = time.Nanosecond
	f.calls = []call{get("/containers/"+newID+"/json", f.container(newID, "web", true, "starting"))}
	if err := f.u.awaitTakeover(t.Context(), "web", f.ref, newID, health); err == nil {
		t.Fatal("waited for a successor that stayed unhealthy")
	}

	f = setup(t)
	f.u.Settle = time.Hour
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if err := f.u.awaitTakeover(ctx, "web", f.ref, newID, &recreate.Config{}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
}

func TestRunCountsAnUpdate(t *testing.T) {
	f := setup(t)
	f.u.ready = true
	healthy := f.container(newID, "web", true, "healthy")
	f.calls = append(append(f.initial(), f.pull()...),
		post("/containers/"+oldID+"/stop"),
		post("/containers/"+oldID+"/rename?name=web-picket-old"),
		call{"POST /containers/create?name=web&platform=linux%2Farm64", fmt.Sprintf(`{"Id":%q}`, newID), 201},
		get("/containers/"+newID+"/json", f.container(newID, "web", false, "")),
		post("/containers/"+newID+"/start"),
		get("/containers/"+newID+"/json", healthy), // settling starts
		get("/containers/"+newID+"/json", healthy), // and ends
		get("/containers/web/json", healthy),
		remove(oldID, false),
		get("/images/"+oldImage+"/json", f.image(oldImage, prevDigest)),
		call{"DELETE /images/" + oldImage, "", 200},
	)
	if code := f.u.Run(t.Context(), nil); code != 0 || !strings.Contains(f.logs.String(), "checked=1 updated=1 failed=0") {
		t.Fatal(code, f.logs.String())
	}
}

func TestRunStopsOnTermBeforeTheNextContainer(t *testing.T) {
	f := setup(t)
	f.u.ready = true
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if code := f.u.Run(ctx, nil); code != 0 || !strings.Contains(f.logs.String(), "checked=0") {
		t.Fatal(code, f.logs.String())
	}
}

func TestRunStopsBeforeMutationWhenCanceledDuringPull(t *testing.T) {
	f := setup(t)
	f.u.ready = true
	ctx, cancel := context.WithCancel(t.Context())
	f.u.log = logTo(func(line string) {
		f.logs.WriteString(line)
		if strings.Contains(line, `msg="update available"`) {
			cancel()
		}
	})
	f.calls = f.initial()
	if code := f.u.Run(ctx, nil); code != 0 || !strings.Contains(f.logs.String(), "checked=0 updated=0 failed=0") {
		t.Fatal(code, f.logs.String())
	}
}

func TestRunWaitsTheIntervalThenStops(t *testing.T) {
	f := setup(t)
	f.u.ready, f.u.Once, f.u.DryRun = true, false, true
	f.u.Interval = 20 * time.Millisecond
	unchanged := f.initial()
	unchanged[2].body = f.image(oldImage, nextDigest)
	f.calls = append(append([]call{}, unchanged...), unchanged...)
	ctx, cancel := context.WithCancel(t.Context())
	cycles := 0
	f.u.log = logTo(func(line string) {
		f.logs.WriteString(line)
		if strings.Contains(line, "msg=cycle") {
			if cycles++; cycles == 2 {
				time.AfterFunc(5*time.Millisecond, cancel) // received while waiting for the next cycle
			}
		}
	})
	if code := f.u.Run(ctx, nil); code != 0 || cycles != 2 {
		t.Fatal(code, cycles, f.logs.String())
	}
}

// logTo returns a logger that hands each line to fn.
func logTo(fn func(string)) *slog.Logger {
	return slog.New(slog.NewTextHandler(onWrite(func(b []byte) (int, error) {
		fn(string(b))
		return len(b), nil
	}), nil))
}
