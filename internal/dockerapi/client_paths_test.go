package dockerapi

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/bpineau/picket/internal/recreate"
)

var (
	fullID  = strings.Repeat("a", 64)
	imageA  = "sha256:" + strings.Repeat("a", 64)
	imageB  = "sha256:" + strings.Repeat("b", 64)
	inspect = fmt.Sprintf(`{"Id":%q,"Name":"/web","Image":%q,"Config":{"Image":"web"}}`, fullID, imageA)
)

func TestRefusedEndpointsAreNeverSent(t *testing.T) {
	c := serve(t, func(_ http.ResponseWriter, r *http.Request) {
		t.Error("request sent:", r.URL.Path)
	})
	if err := c.Rename(t.Context(), "web", "other"); err == nil || !strings.Contains(err.Error(), "endpoint refused") {
		t.Fatal(err)
	}
	var noContext context.Context
	if err := c.Stop(noContext, fullID); err == nil {
		t.Fatal("sent a request without a context")
	}
}

func TestRedirectsAreNotFollowed(t *testing.T) {
	c := serve(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1.44/containers/"+fullID+"/stop" {
			t.Error("followed a redirect to", r.URL.Path)
		}
		http.Redirect(w, r, "/v1.44/containers/"+fullID+"/start", http.StatusMovedPermanently)
	})
	if err := c.Stop(t.Context(), fullID); !errors.Is(err, Status(http.StatusMovedPermanently)) {
		t.Fatal(err)
	}
}

func TestResponsesAreBoundedAndStrict(t *testing.T) {
	for name, handler := range map[string]http.HandlerFunc{
		"truncated": func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Length", "1000")
			fmt.Fprint(w, `{"Id":`)
			w.(http.Flusher).Flush()
			panic(http.ErrAbortHandler)
		},
		"too large": func(w http.ResponseWriter, _ *http.Request) {
			fmt.Fprint(w, strings.Repeat(" ", maxResponse+1))
		},
		"not JSON":   func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, "{") },
		"incomplete": func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, `{"Id":"short"}`) },
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := serve(t, handler).Inspect(t.Context(), "web"); err == nil {
				t.Fatal("accepted")
			}
		})
	}
}

func TestCheckNegotiatesTheAPI(t *testing.T) {
	ping := reply{200, "OK"}
	version := func(lo, hi string) reply {
		return reply{200, fmt.Sprintf(`{"MinAPIVersion":%q,"ApiVersion":%q}`, lo, hi)}
	}
	classic := reply{200, `{"DriverStatus":[["Backing Filesystem","extfs"]]}`}
	containerd := reply{200, `{"DriverStatus":[["driver-type","io.containerd.snapshotter.v1"]]}`}
	for _, tc := range []struct {
		name     string
		table    map[string]reply
		ok, v149 bool
	}{
		{"no daemon", map[string]reply{"GET /_ping": {500, ""}}, false, false},
		{"no version", map[string]reply{"GET /_ping": ping, "GET /version": {500, ""}}, false, false},
		{"bad version", map[string]reply{"GET /_ping": ping, "GET /version": version("1.24", "two")}, false, false},
		{"bad major", map[string]reply{"GET /_ping": ping, "GET /version": version("2.0", "2.1")}, false, false},
		{"too old", map[string]reply{"GET /_ping": ping, "GET /version": version("1.24", "1.43")}, false, false},
		{"too new", map[string]reply{"GET /_ping": ping, "GET /version": version("1.45", "1.52")}, false, false},
		{"no info", map[string]reply{"GET /_ping": ping, "GET /version": version("1.24", "1.48"), "GET /info": {500, ""}}, false, false},
		{"containerd store", map[string]reply{"GET /_ping": ping, "GET /version": version("1.24", "1.48"), "GET /info": containerd}, false, false},
		{"classic store", map[string]reply{"GET /_ping": ping, "GET /version": version("1.24", "1.48"), "GET /info": classic}, true, false},
		{"platform inspect", map[string]reply{"GET /_ping": ping, "GET /version": version("1.44", "1.52")}, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.table["GET /containers/web/json"] = reply{200, inspect}
			tc.table["GET 1.49:/containers/web/json"] = reply{200, inspect}
			c := routes(t, tc.table)
			err := c.Check(t.Context())
			if (err == nil) != tc.ok || c.platformInspect != tc.v149 {
				t.Fatal(err, c.platformInspect)
			}
			if tc.ok {
				// Inspections then use the negotiated version (see routes).
				if _, err := c.Inspect(t.Context(), "web"); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

func TestLeftover(t *testing.T) {
	other := strings.Repeat("b", 64)
	for _, tc := range []struct {
		name, body, want string
		ok               bool
	}{
		{"none", `[]`, "", true},
		{"other names", fmt.Sprintf(`[{"Id":%q,"Names":["/web-picket-old-2"]}]`, fullID), "", true},
		{"found", fmt.Sprintf(`[{"Id":%q,"Names":["/web-picket-old"]}]`, fullID), fullID, true},
		{"invalid ID", `[{"Id":"short","Names":["/web-picket-old"]}]`, "", false},
		{"ambiguous", fmt.Sprintf(`[{"Id":%q,"Names":["/web-picket-old"]},{"Id":%q,"Names":["/web-picket-old"]}]`, fullID, other), "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := routes(t, map[string]reply{"GET /containers/json": {200, tc.body}}).Leftover(t.Context(), "web-picket-old")
			if got != tc.want || (err == nil) != tc.ok {
				t.Fatal(got, err)
			}
		})
	}
	if _, err := daemon(t, 500, "").Leftover(t.Context(), "web-picket-old"); err == nil {
		t.Fatal("list error ignored")
	}
}

func TestImages(t *testing.T) {
	amd64 := &recreate.Platform{Os: "linux", Architecture: "amd64"}
	image := func(id, arch string) reply {
		return reply{200, fmt.Sprintf(`{"Id":%q,"Os":"linux","Architecture":%q,"Config":{}}`, id, arch)}
	}
	c := routes(t, map[string]reply{
		"GET /images/" + imageA + "/json": image(imageA, "amd64"),
		"GET /images/" + imageB + "/json": image(imageB, "arm64"),
		"GET /images/web:latest/json":     {200, `{"Id":"short","Config":{}}`},
		"GET /images/gone/json":           {404, `{"message":"No such image"}`},
	})
	if _, err := c.Image(t.Context(), imageA, amd64); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Image(t.Context(), imageB, amd64); err == nil {
		t.Fatal("accepted another platform")
	}
	if _, err := c.Image(t.Context(), "web:latest", nil); err == nil {
		t.Fatal("accepted an incomplete inspect")
	}
	if _, err := c.Image(t.Context(), "gone", nil); !errors.Is(err, Status(404)) {
		t.Fatal(err)
	}
}

func TestContainerImage(t *testing.T) {
	c := routes(t, map[string]reply{
		"GET /images/" + imageA + "/json": {200, fmt.Sprintf(`{"Id":%q,"Os":"linux","Architecture":"amd64","Config":{}}`, imageA)},
		"GET /images/" + imageB + "/json": {200, fmt.Sprintf(`{"Id":%q,"Descriptor":{"Digest":%q},"Os":"linux","Architecture":"amd64","Config":{}}`, imageB, imageB)},
	})
	container := func(image, descriptor string) recreate.Container {
		var o recreate.Container
		body := fmt.Sprintf(`{"Image":%q%s}`, image, descriptor)
		if err := jsonUnmarshal(body, &o); err != nil {
			t.Fatal(err)
		}
		return o
	}
	platform := `,"ImageManifestDescriptor":{"Digest":%q,"Platform":{"os":"linux","architecture":%q}}`
	for _, tc := range []struct {
		name string
		c    recreate.Container
		ok   bool
	}{
		{"classic store", container(imageA, ""), true},
		{"index with a platform", container(imageB, fmt.Sprintf(platform, imageB, "amd64")), true},
		{"invalid manifest digest", container(imageB, fmt.Sprintf(platform, "sha256:short", "amd64")), false},
		{"unnamed platform", container(imageB, fmt.Sprintf(platform, imageB, "")), false},
		{"no platform, other digest", container(imageB, fmt.Sprintf(`,"ImageManifestDescriptor":{"Digest":%q}`, imageA)), false},
		{"descriptor only on the image", container(imageB, ""), false},
		{"manifest differs", container(imageA, fmt.Sprintf(platform, imageB, "amd64")), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := c.ContainerImage(t.Context(), tc.c); (err == nil) != tc.ok {
				t.Fatal(err)
			}
		})
	}
}

func TestPullStreams(t *testing.T) {
	digest := `{"status":"Digest: ` + imageA + `"}` + "\n"
	var sawAuth, sawPlatform bool
	c := serve(t, func(w http.ResponseWriter, r *http.Request) {
		sawAuth = r.Header.Get("X-Registry-Auth") == "token"
		sawPlatform = r.URL.Query().Get("platform") == "linux/arm64"
		fmt.Fprint(w, digest)
	})
	if got, err := c.Pull(t.Context(), "example.com/web", "latest", "linux/arm64", "token"); err != nil || got != imageA || !sawAuth || !sawPlatform {
		t.Fatal(got, err, sawAuth, sawPlatform)
	}

	long := `{"status":"` + strings.Repeat("x", 512<<10) + `"}` + "\n"
	for name, stream := range map[string]string{
		"not JSON":       "progress\n",
		"line too long":  `{"status":"` + strings.Repeat("x", 1<<20) + `"}` + "\n",
		"stream too big": exactly(maxPull+1, digest+strings.Repeat(long, maxPull/len(long)-1)),
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := daemon(t, 200, stream).Pull(t.Context(), "example.com/web", "latest", "", ""); err == nil {
				t.Fatal("accepted")
			}
		})
	}
	if _, err := daemon(t, 404, `{"message":"manifest unknown"}`).Pull(t.Context(), "example.com/web", "latest", "", ""); !errors.Is(err, Status(404)) {
		t.Fatal(err)
	}
}

func TestMutations(t *testing.T) {
	c := routes(t, map[string]reply{
		"POST /containers/" + fullID + "/rename": {204, ""},
		"POST /containers/" + fullID + "/start":  {204, ""},
		"DELETE /containers/" + fullID:           {204, ""},
		"DELETE /images/" + imageA:               {200, "[]"},
		"POST /containers/create":                {201, `{"Id":"short"}`},
	})
	if err := c.Rename(t.Context(), fullID, "web-picket-old"); err != nil {
		t.Fatal(err)
	}
	if err := c.Start(t.Context(), fullID); err != nil {
		t.Fatal(err)
	}
	if err := c.Remove(t.Context(), fullID, false); err != nil {
		t.Fatal(err)
	}
	if err := c.RemoveImage(t.Context(), imageA); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Create(t.Context(), "web", "", []byte(`{}`)); err == nil {
		t.Fatal("accepted an invalid created ID")
	}
	created := routes(t, map[string]reply{"POST /containers/create": {201, fmt.Sprintf(`{"Id":%q}`, fullID)}})
	if id, err := created.Create(t.Context(), "web", "linux/amd64", []byte(`{}`)); err != nil || id != fullID {
		t.Fatal(id, err)
	}
	if err := daemon(t, 500, "").Start(t.Context(), fullID); !errors.Is(err, Status(500)) {
		t.Fatal(err)
	}
}

// exactly pads stream with one more valid progress line to size bytes, so that
// only the stream's size, not a cut line, can make it fail.
func exactly(size int, stream string) string {
	const frame = len(`{"status":""}` + "\n")
	return stream + `{"status":"` + strings.Repeat("x", size-len(stream)-frame) + `"}` + "\n"
}

func TestUnreachableDaemon(t *testing.T) {
	if err := New("/nonexistent/docker.sock").Stop(t.Context(), fullID); err == nil {
		t.Fatal("no error without a daemon")
	}
}
