# picket

picket keeps an explicit list of Docker containers on the newest image behind
their tag: it polls the registry, pulls a new digest, recreates the container
with the same configuration, and rolls back if the new one does not come up.

It is written in Go with the standard library only, listens on nothing, logs
every decision to stdout, and is meant to be read in full before being trusted
with the Docker socket.

License: MIT. The embedded CA bundle, `internal/roots/cacert.pem`, is
Mozilla's root store as published by curl, distributed under the Mozilla
Public License 2.0.

## Configuration

Use `--containers web,api` to select containers in processing order.
Names ending in `-picket-old` are reserved for recovery. Each flag also
reads an environment variable, for example `PICKET_HEALTH_TIMEOUT`.
Command-line flags take precedence.

| Flag | Default | Purpose |
| --- | --- | --- |
| --containers | required | Comma-separated container names |
| --interval | 5m | Delay between cycles |
| --docker-host | unix:///var/run/docker.sock | Engine socket |
| --docker-config | empty | Registry credentials file |
| --auth-realm-host | empty | Comma-separated registry=realm host pairs |
| --health-timeout | 2m | Deadline for a healthcheck |
| --settle | 10s | Observation period without a healthcheck |
| --once | false | Run one cycle, exit 1 on failure |
| --dry-run | false | Only inspect and report |

## Container settings

Recreation keeps the host configuration, including resource limits, port
bindings and security options. It subtracts matching old image defaults
from the container configuration so a changed command, environment, label
or healthcheck can take effect; the healthcheck field by field, as Docker
merges it, so overriding the retries alone keeps the new image's command. An
explicit value identical to the old default is indistinguishable from an
inherited value. Compose labels,
volume data, network aliases and static IP settings follow the container.
Docker assigns fresh endpoint IDs and dynamic addresses.

## Engine socket permissions

The client checks that the daemon supports API 1.44. Mutations use that
version. On daemons that support API 1.49, container and image inspections
use 1.49 to identify the platform-specific manifest. On older daemons picket
checks the storage driver at startup. The classic store works with 1.44.
The containerd image store requires 1.49 because a container's image ID
can identify an index shared by several architectures.

Only ping and version are unversioned. The complete method and path list is:

| Method | Paths |
| --- | --- |
| GET | `/_ping`, `/version`, `/info` (older daemons only), `/containers/json` (filtered by name) |
| GET | `/containers/{name-or-id}/json`, `/images/{id-or-reference}/json` |
| POST | `/images/create`, `/containers/create` |
| POST | `/containers/{id}/stop`, `/containers/{id}/rename`, `/containers/{id}/start` |
| DELETE | `/containers/{id}` (preserve volumes), `/images/{id}` (without force) |

A socket proxy can restrict paths. Container creation alone still grants
host-root authority. Audit the client and the update logic before deployment.

Registry TLS uses the Mozilla CA bundle published by curl. The source date
and verified SHA-256 are beside the embedded PEM in `internal/roots`.
Changes to the trust store require a rebuild. Host roots and private CAs
are outside the supported deployment model.

## Registries and credentials

Unqualified names use Docker Hub. The default tag is `latest`.
A manifest HEAD must return a SHA-256 digest. On a Bearer challenge picket
requests pull access for the selected repository. Requests use HTTPS
with redirects disabled. Basic credentials may reach the registry's own
token service, the Docker Hub registry's `auth.docker.io` service, or an
exact registry=realm pair supplied by the operator. Ports are significant.
Other token services receive an anonymous request.

Mount a Docker config.json read-only for private images. Its `auths` entries
can contain `auth` or username and password. picket never runs a credential
helper: the mounted file must hold an inline credential for each watched
private registry and must not name a `credsStore`, nor a `credHelpers` entry
for a watched registry, or picket refuses to start.
For private GHCR packages, use a dedicated token with `read:packages`.
The file is read again at every cycle, so it must be readable by picket's
user (uid 65534 in the example below). Public GHCR packages normally work
anonymously. Pulls through Docker receive only the scoped bearer token
obtained by picket. Credentials, tokens, URLs and registry response bodies
never appear in the log. Network errors name their cause (DNS failure,
timeout, certificate rejection) without the URL, which can carry a signed
query. Docker errors report the HTTP status and recognized causes such as
`toomanyrequests` and `no space left on device`. Free-form daemon messages
can contain credentials and are omitted. A malformed image reference is
reported with an empty `image` field.

## Operation and recovery

picket checks at startup, then sleeps for the interval after each cycle.
It skips stopped containers and pinned ones (an image reference with a
digest, or a local image ID such as `docker run 30ecbe150909` records), and
reports each once when the container enters that state. For a running container it compares the remote
manifest digest with the local image's RepoDigests. If they differ, it pulls
the tag, for the platform of the image it runs, and reads the manifest
digest from Docker's pull progress. Before stopping the container it checks that the tagged image has that digest and
the original platform, and that the digest is not blocked. If Docker resolves
the tag to another platform, picket leaves the container running. It requests
the original platform again when creating the replacement. A missing or
conflicting digest fails the check. If the pulled image is already running, picket skips the replacement.
A locally built image may have no previous manifest digest.

The replacement is derived from a last inspect of the old container, made
after the pull, so a change made meanwhile is kept. A restart, rename or
pause during the pull cancels the replacement. A paused or restarting target
is left alone and reported. The old container is stopped with its configured
signal and timeout, then renamed with the suffix
`-picket-old`. Its replacement must become healthy or, without a
healthcheck, stay active (running, neither paused nor restarting) in the same
run through the settle period. Health polling reserves time for a final
inspect before the deadline. An auto-remove container cannot retain a
rollback copy and is refused. Before removing the recovery copy, picket checks that
the same run still holds the watched name and is active and, if applicable, healthy. A
changed run or name leaves the recovery copy for manual inspection.
After verification picket removes the previous container and asks
Docker to remove its image. A conflict leaves the image in place and logs
`image kept` with reason `Docker HTTP 409`. Another container or additional
tags can both cause this conflict.

On failure, picket removes its failed replacement, restores the old name and
restarts the original container; `restored=false` and the error field report
any failure of those recovery steps themselves. A failed digest is blocked in process memory.
A new digest or `docker kill -s HUP picket` permits another attempt. TERM
allows an active replacement to finish. Set the stop grace period above the
health timeout, allowing time for the pull, stop and rollback as well.

After an interruption, inspect both the watched name and its recovery
container before restoring service. picket reports the leftover on each
cycle and leaves recovery to the operator. For self-update, the predecessor
keeps running while renamed. The successor identifies itself from Linux
mountinfo, verifies its health and removes the running predecessor before
processing any watched container. While a live successor can still complete
handover, the predecessor waits, including after a lost start reply. During
rollback Docker may remove a stopped successor. If it is still running,
Docker refuses the removal and picket reports the need for manual recovery.
After a failed self-rollback, the predecessor checks its own name again
before updating any other target. While it has the recovery name it waits.
Self-update requires both containers to be able to run briefly together (for example, without a shared fixed host port).
The successor must be able to identify a single digest for its own repository.
Pin picket by digest to review and deploy each new version manually.

A stop refused as already stopped (HTTP 304) leaves the container alone.
After a lost reply or daemon server error, picket checks the same ID, name
and start time. It polls for the configured stop timeout (up to five
minutes) plus five seconds, or for 15 seconds if the timeout is unset or
unlimited. Docker keeps its own stop timeout. If the same run stops during
this check, the replacement continues. Otherwise picket leaves the
container alone and moves on to the next target. It can retry an update
while the same run is still running. Each cycle reports an unresolved stop,
including a later exit, until a stop is confirmed, the target is restarted
or replaced, or the operator acknowledges it with SIGHUP.

This tracking is in memory. If picket itself exits between sending the
stop and renaming the old container, the recovery name may not exist.
Check the original name and the last `recreate` step before taking action.

After a rename failure, picket checks the old ID. An unexpected third name
requires manual recovery. If inspection fails, picket tries to restore the
original name by ID. If that rename also fails, it checks the name before
restarting. An unconfirmed restoration is reported as `restored=false`.
If Docker refuses to remove a failed
replacement, picket retains the old container for manual recovery, so two
processes cannot write its volumes together. A predecessor restarted under
its recovery name also waits for manual recovery. On explicit TERM during
handover, a predecessor may retire once it verifies the successor itself.

## Log contract

Events are written to stdout with Go's text slog handler. In addition to
time, level and msg, these keys are stable:

| msg | Keys |
| --- | --- |
| start | version, containers, interval, api_version |
| pinned | container, image |
| update available | container, image, from, to |
| stopped | container, image |
| recreate | container, step |
| updated | container, image, from, to, revision, duration |
| rolled back | container, image, to, step, restored, error |
| blocked | container, image, to, since, error |
| error | container, image, error |
| error cleared | container |
| image kept | container, image, reason |
| leftover | container, action |
| cycle | checked, updated, failed, next |

`from` and `to` are manifest digests. An unknown previous digest is empty.
`step` is one of `stop`, `rename`, `create`, `start` and `verify`.
`revision` is the new image's OCI source revision when present. Each cycle
has a summary, including failures and idle cycles. Persistent failures and
blocked digests are reported again. For example:

```sh
docker logs picket | grep 'msg=updated container=api'
```

## Audit order

Read `main.go` for configuration and signal wiring, then `internal/roots`
for trust anchors and `internal/dockerapi` for host authority. Review
`internal/registry` and `internal/credentials` together for untrusted
network inputs and credential routing. Finish with `internal/recreate`
and `internal/updater` for the replacement payload and recovery sequence.
The daemon, toolchain, public PKI and publishers of the selected tags are
trusted. Image labels cannot select another container or registry.

## Deployment

Substitute the image owner, release tag, manifest digest and numeric group of
the Docker socket. Put the release's `picket-seccomp.json` beside the Compose
file. Include the credential mount and flag only for private images.

```yaml
services:
  picket:
    image: ghcr.io/example/picket:v1.0.0@${PICKET_IMAGE_DIGEST}
    restart: unless-stopped
    user: "65534:${DOCKER_SOCKET_GID}"
    read_only: true
    cap_drop: [ALL]
    security_opt:
      - no-new-privileges:true
      - seccomp=./picket-seccomp.json
    mem_limit: 32m
    pids_limit: 32
    stop_grace_period: 3m
    command: ["--containers", "web,api", "--docker-config", "/config.json"]
    volumes:
      - /var/run/docker.sock:/var/run/docker.sock
      - ./registry-auth.json:/config.json:ro
```

With daemon user namespace remapping, add `userns_mode: host` to this
service so the socket's group has its host meaning. The final filesystem
contains one static executable. picket needs no writeable state, child
processes, listening ports or capabilities.

## Verifying a release

Tag builds require the test workflow. A separate job runs formatting, vet,
the dependency check, golangci-lint and govulncheck at pinned versions
(`make tools`), so that no third-party tool shares a runner with the release
binaries. On native amd64 and arm64 runners, the gate runs the race tests
and a confined Docker integration. It compares two independently compiled binaries and
the binary exported from the Dockerfile. The build stage compiles offline
using the pinned Go image. The release job publishes the multi-platform
image to GHCR and attests its digest. Its BuildKit daemon is pinned by
image digest in the workflow. The image index carries the binary checksums
and the seccomp profile, so they remain available for
the lifetime of the image. To extract the profile:

```sh
docker buildx imagetools inspect --raw "ghcr.io/example/picket@${PICKET_IMAGE_DIGEST}" |
  jq -er '.annotations["io.picket.seccomp"]' > picket-seccomp.json
```

The release job pushes the image by digest, without a tag, and verifies the index
checksum. It extracts each binary by its platform manifest digest and compares
it with the tested binary. Both checks must pass before it tags the same index.
The workflow run has binary artifacts with SHA-256 sums, idle memory and the
seccomp file. Its job
summary records the image digest. Check out the release tag, then reproduce a
Linux binary with the Go version of the `toolchain` line in `go.mod`:

```sh
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -buildvcs=false \
  -ldflags="-s -w -buildid= -X main.version=$(git describe --tags --exact-match)" \
  -o picket .
sha256sum picket
gh attestation verify "oci://ghcr.io/example/picket@${PICKET_IMAGE_DIGEST}" --repo example/picket
```

## Running the integration test

On a Linux host with a local Docker Engine, Compose, strace and Go, run:

```sh
make integration
```

The test creates a loopback TLS registry, a two-network Compose service and
disposable updater containers. It builds a temporary binary that trusts the
fixture certificate. It checks volume data, inherited settings, Compose
ownership and self-update under the release profile. For the idle measurement
it runs the shipping image with its public roots and a digest-pinned target.
If the daemon requires a CA for loopback, run on a disposable host with
`PICKET_TEST_INSTALL_CA=1` and sudo access to install and remove the test CA.

The profile defaults to EPERM. It includes the calls traced during a real
cycle on both Linux architectures, runtime signal and thread operations,
and the calls runc needs between installing seccomp and executing picket.
It restricts socket families, file opens (never creating, truncating or
appending) and clone flags. Opening an existing file for writing stays
allowed: runc reopens its exec fifo for writing after installing the
profile, so a read-only rule stops the container from starting. The
read-only root filesystem protects files on that filesystem. Each additional
mount has its own write permissions. A separate
clone3 rule returns ENOSYS for runtime fallback. The read-only filesystem,
socket permissions and the published syscall list are complementary controls.

