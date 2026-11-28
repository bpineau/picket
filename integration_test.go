//go:build integration && linux

package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

const busybox = "busybox:1.37.0@sha256:a7dbc319b1438115a207e11930dc4bb3e643dcb3ec0bdd694bb36cd8fad289ec"
const distribution = "registry:2@sha256:a3d8aaa63ed8681a604f1dea0aa03f100d5895b6a58ace528858a7b332415373"

func command(t *testing.T, program string, args ...string) string {
	t.Helper()
	cmd := exec.Command(program, args...)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	b, err := cmd.Output()
	if err != nil {
		t.Fatalf("%s %s: %v\n%s", program, strings.Join(args, " "), err, string(b)+stderr.String())
	}
	return strings.TrimSpace(string(b))
}
func writeFixture(t *testing.T, path string, b []byte) {
	t.Helper()
	if err := os.WriteFile(path, b, 0600); err != nil {
		t.Fatal(err)
	}
}

func certificate(t *testing.T, dir string) string {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	cert := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "integration registry"}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		BasicConstraintsValid: true, IsCA: true, KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}, IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)}}
	der, err := x509.CreateCertificate(rand.Reader, cert, cert, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	private, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "cert.pem")
	writeFixture(t, path, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
	writeFixture(t, filepath.Join(dir, "key.pem"), pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: private}))
	return path
}

// traceCycle runs the same executable against the real daemon before the
// confined run. Only syscall names are retained in the test output.
func traceCycle(t *testing.T, dir, binary, web string) {
	t.Helper()
	path := filepath.Join(dir, "calls")
	out := command(t, "strace", "-f", "-qq", "-s", "0", "-o", path, binary, "--containers", web, "--once", "--settle", "100ms")
	if !strings.Contains(out, "msg=updated") {
		t.Fatal(out)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	names := map[string]bool{}
	re := regexp.MustCompile(`(?m)^\d+\s+([a-z_0-9]+)\(`)
	for _, match := range re.FindAllStringSubmatch(string(data), -1) {
		names[match[1]] = true
	}
	var list []string
	for s := range names {
		list = append(list, s)
	}
	slices.Sort(list)
	if len(list) == 0 {
		t.Fatal("empty syscall trace")
	}
	t.Logf("%s syscalls: %s", runtime.GOARCH, strings.Join(list, " "))
}

func TestDockerIntegration(t *testing.T) {
	// All mutable names and ports are private to this invocation. The local
	// Engine must be able to pull from the ephemeral loopback TLS registry.
	dir := t.TempDir()
	project := "picket-test-" + strconv.FormatInt(time.Now().UnixNano(), 36)
	web := project + "-web"
	agent := project + "-agent"
	registryName := project + "-registry"
	docker := func(args ...string) string { t.Helper(); return command(t, "docker", args...) }
	remove := func(args ...string) { t.Cleanup(func() { _ = exec.Command("docker", args...).Run() }) }
	tlsDir := filepath.Join(dir, "tls")
	if err := os.Mkdir(tlsDir, 0700); err != nil {
		t.Fatal(err)
	}
	ca := certificate(t, tlsDir)
	registryID := docker("create", "--name", registryName, "--userns=host", "-p", "127.0.0.1::5000", "-v", tlsDir+":/tls:ro", "-e", "REGISTRY_HTTP_TLS_CERTIFICATE=/tls/cert.pem", "-e", "REGISTRY_HTTP_TLS_KEY=/tls/key.pem", distribution)
	remove("rm", "-fv", registryID)
	docker("start", registryID)
	host := docker("port", registryName, "5000/tcp")
	if !strings.HasPrefix(host, "127.0.0.1:") {
		t.Fatal("unexpected registry port")
	}
	if os.Getenv("PICKET_TEST_INSTALL_CA") == "1" {
		// CI daemons can require an explicit trust root even for loopback.
		caDir := filepath.Join("/etc/docker/certs.d", host)
		command(t, "sudo", "mkdir", "-p", "/etc/docker/certs.d")
		command(t, "sudo", "mkdir", caDir)
		t.Cleanup(func() { command(t, "sudo", "rmdir", caDir) })
		dest := filepath.Join(caDir, "ca.crt")
		command(t, "sudo", "install", "-m", "0644", ca, dest)
		t.Cleanup(func() { command(t, "sudo", "rm", dest) })
	}
	ref := host + "/web:latest"
	appDir := filepath.Join(dir, "web")
	if err := os.Mkdir(appDir, 0700); err != nil {
		t.Fatal(err)
	}
	publish := func(rev string) {
		t.Helper()
		recipe := fmt.Sprintf("FROM %s\nENV GENERATION=%s\nLABEL org.opencontainers.image.revision=%s\nVOLUME [\"/data\"]\nCMD [\"sleep\",\"600\"]\n", busybox, rev, rev)
		writeFixture(t, filepath.Join(appDir, "Dockerfile"), []byte(recipe))
		docker("build", "--network=none", "-q", "-t", ref, appDir)
		docker("push", ref)
	}
	publish("first")
	remove("image", "rm", ref)
	composeFile := filepath.Join(dir, "compose.yaml")
	compose := fmt.Sprintf("services:\n  web:\n    image: %s\n    container_name: %s\n    environment:\n      OPERATOR: example\n    networks:\n      front:\n        aliases: [api]\n      back: {}\nnetworks:\n  front: {}\n  back: {}\n", ref, web)
	writeFixture(t, composeFile, []byte(compose))
	var volume string
	t.Cleanup(func() {
		if volume != "" {
			// Reattachment gives the volume an explicit source in the replacement.
			_ = exec.Command("docker", "volume", "rm", volume).Run()
		}
	})
	docker("compose", "-f", composeFile, "-p", project, "up", "-d", "--pull", "never")
	remove("compose", "-f", composeFile, "-p", project, "down", "-v")
	// Compose cannot find the service while its name is held by a partial rollback.
	remove("rm", "-fv", web+"-picket-old")
	docker("exec", web, "sh", "-c", "echo kept >/data/marker")
	inspect := func(format string) string { return docker("inspect", "--format", format, web) }
	volume = inspect(`{{(index .Mounts 0).Name}}`)
	if volume == "" {
		t.Fatal("expected anonymous volume")
	}

	oldID := inspect("{{.Id}}")
	agentDir := filepath.Join(dir, "agent")
	if err := os.Mkdir(agentDir, 0700); err != nil {
		t.Fatal(err)
	}
	bundle, err := filepath.Abs("internal/roots/cacert.pem")
	if err != nil {
		t.Fatal(err)
	}
	overlay, _ := json.Marshal(map[string]any{"Replace": map[string]string{bundle: ca}})
	overlayFile := filepath.Join(dir, "overlay.json")
	writeFixture(t, overlayFile, overlay)
	binary := filepath.Join(agentDir, "picket")
	command(t, "env", "CGO_ENABLED=0", "go", "build", "-overlay", overlayFile, "-trimpath", "-buildvcs=false", "-ldflags=-s -w -buildid=", "-o", binary, ".")
	// Retain the running image while this same daemon publishes another tag.
	firstTag := host + "/web:first"
	docker("tag", ref, firstTag)
	remove("image", "rm", firstTag)
	publish("second")
	docker("image", "rm", ref)
	traceCycle(t, dir, binary, web)
	// Retain the running image while this same daemon publishes another tag.
	secondTag := host + "/web:second"
	docker("tag", ref, secondTag)
	remove("image", "rm", secondTag)
	publish("third")
	docker("image", "rm", ref)
	agentRef := host + "/agent:latest"
	publishAgent := func(rev string) {
		t.Helper()
		recipe := "FROM scratch\nCOPY picket /picket\nUSER 65534:65534\nENTRYPOINT [\"/picket\"]\nLABEL org.opencontainers.image.revision=" + rev + "\n"
		writeFixture(t, filepath.Join(agentDir, "Dockerfile"), []byte(recipe))
		docker("build", "--network=none", "-q", "-t", agentRef, agentDir)
		docker("push", agentRef)
	}
	publishAgent("initial")
	remove("image", "rm", agentRef)
	sock, err := os.Stat("/var/run/docker.sock")
	if err != nil {
		t.Fatal(err)
	}
	gid := sock.Sys().(*syscall.Stat_t).Gid
	profile, err := filepath.Abs("picket-seccomp.json")
	if err != nil {
		t.Fatal(err)
	}
	agentID := docker("create", "--name", agent, "--network=host", "--userns=host", "--user", fmt.Sprintf("65534:%d", gid), "--read-only", "--cap-drop=ALL", "--security-opt", "no-new-privileges", "--security-opt", "seccomp="+profile, "--memory", "32m", "--pids-limit", "32", "-v", "/var/run/docker.sock:/var/run/docker.sock", agentRef, "--containers", web+","+agent, "--interval", "1h", "--settle", "250ms")
	remove("rm", "-fv", agent+"-picket-old")
	remove("rm", "-fv", agent)
	docker("start", agentID)
	deadline := time.Now().Add(45 * time.Second)
	for {
		logs := docker("logs", agent)
		if strings.Contains(logs, "msg=cycle") {
			if !strings.Contains(logs, "checked=2 updated=1 failed=0") || !strings.Contains(logs, "revision=third") {
				t.Fatal(logs)
			}
			break
		}
		if time.Now().After(deadline) || docker("inspect", "--format", "{{.State.Running}}", agent) != "true" {
			t.Fatal("updater failed to complete cycle", logs)
		}
		time.Sleep(200 * time.Millisecond)
	}
	if inspect("{{.Id}}") == oldID || inspect(`{{(index .Mounts 0).Name}}`) != volume || inspect("{{len .NetworkSettings.Networks}}") != "2" {
		t.Fatal("replacement identity, network or volume mismatch")
	}
	if got := docker("exec", web, "sh", "-c", `echo "$GENERATION $OPERATOR $(cat /data/marker)"`); got != "third example kept" {
		t.Fatal(got)
	}
	if got := docker("compose", "-f", composeFile, "-p", project, "ps", "-q", "web"); got != inspect("{{.Id}}") {
		t.Fatal("Compose lost the replacement")
	}
	// The predecessor must disappear only after a confined successor is running.
	anchor := host + "/agent:initial"
	docker("tag", agentRef, anchor)
	remove("image", "rm", anchor)
	publishAgent("handover")
	docker("image", "rm", agentRef)
	docker("kill", "--signal", "HUP", agentID)
	deadline = time.Now().Add(45 * time.Second)
	for {
		// Between rename and create the original name is temporarily absent.
		logs, _ := exec.Command("docker", "logs", agent).CombinedOutput()
		if strings.Contains(string(logs), "revision=handover") && strings.Contains(string(logs), "failed=0") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("self handover did not finish: %s", logs)
		}
		time.Sleep(200 * time.Millisecond)
	}
	if docker("inspect", "--format", "{{.Id}}", agent) == agentID || exec.Command("docker", "container", "inspect", agentID).Run() == nil {
		t.Fatal("predecessor survived handover")
	}
	docker("kill", "--signal", "TERM", agent)
	if docker("wait", agent) != "0" {
		t.Fatal("unclean termination")
	}
	// Measure the shipping binary with its embedded public roots.
	pinned := project + "-pinned"
	fixture := docker("create", "--name", pinned, busybox, "sleep", "300")
	remove("rm", "-fv", fixture)
	docker("start", fixture)
	shipping := project + "-shipping"
	version := "dev"
	if os.Getenv("GITHUB_REF_TYPE") == "tag" {
		version = os.Getenv("GITHUB_REF_NAME")
	}
	docker("build", "--build-arg", "VERSION="+version, "-q", "-t", shipping, ".")
	remove("image", "rm", shipping)
	meter := docker("create", "--userns=host", "--user", fmt.Sprintf("65534:%d", gid), "--read-only", "--cap-drop=ALL", "--security-opt", "no-new-privileges", "--security-opt", "seccomp="+profile, "--memory", "32m", "--pids-limit", "32", "-v", "/var/run/docker.sock:/var/run/docker.sock", shipping, "--containers", pinned, "--interval", "1h")
	remove("rm", "-fv", meter)
	docker("start", meter)
	deadline = time.Now().Add(10 * time.Second)
	for {
		logs := docker("logs", meter)
		if strings.Contains(logs, "checked=1 updated=0 failed=0") && strings.Contains(logs, "msg=pinned") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("shipping binary failed idle cycle", logs)
		}
		time.Sleep(100 * time.Millisecond)
	}
	memory := docker("stats", "--no-stream", "--format", "{{.MemUsage}}", meter)
	row := runtime.GOARCH + " idle: " + memory + "\n"
	t.Log(strings.TrimSpace(row))
	if path := os.Getenv("PICKET_TEST_MEMORY_FILE"); path != "" {
		writeFixture(t, path, []byte(row))
	}

}
