# picket

picket keeps an explicit list of Docker containers on the newest image behind
their tag: it polls the registry, pulls a new digest, recreates the container
with the same configuration, and rolls back if the new one does not come up.

It is written in Go with the standard library only, listens on nothing, logs
every decision to stdout, and is small enough to be read in full before being
trusted with the Docker socket.

License: MIT. The embedded CA bundle (`internal/roots/cacert.pem`) is Mozilla's
root store as published by curl, under the Mozilla Public License 2.0.

## Deployment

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
      - seccomp=./picket-seccomp.json   # shipped with each release
    mem_limit: 32m
    pids_limit: 32
    stop_grace_period: 3m               # longer than --health-timeout
    command: ["--containers", "web,api", "--docker-config", "/config.json"]
    volumes:
      - /var/run/docker.sock:/var/run/docker.sock
      - ./registry-auth.json:/config.json:ro   # private images only
```

With user namespace remapping, add `userns_mode: host` so that the socket's
group keeps its host meaning. The image holds one static binary; picket needs
no writable path, capability, child process or listening port.

To update picket itself, list its own container in `--containers` and run
the `latest` tag, which every release moves. That trusts whoever can push the
tag; pin a version by digest to review each one instead.
Both containers run together for a few seconds, so they cannot share a fixed
host port.

## Flags

Each flag can also be set through an environment variable, such as
`PICKET_HEALTH_TIMEOUT`; the command line wins.

| Flag | Default | Purpose |
| --- | --- | --- |
| --containers | required | Comma-separated container names, in processing order |
| --interval | 5m | Delay between cycles |
| --docker-host | unix:///var/run/docker.sock | Engine socket |
| --docker-config | empty | Docker config.json with registry credentials |
| --auth-realm-host | empty | Extra registry=realm pairs allowed to receive credentials |
| --health-timeout | 2m | Deadline for a replacement with a healthcheck |
| --settle | 10s | Observation period for one without |
| --once | false | Run one cycle; exit 1 if it failed |
| --dry-run | false | Report available updates, change nothing |

`SIGHUP` (`docker kill -s HUP picket`) runs a cycle at once and retries blocked
digests. `SIGTERM` cancels checks and pulls before mutation, and lets a
replacement in progress finish or roll back.

## How it works

At each cycle, for each container in turn:

- **Skip** a stopped container, and a pinned one (a reference with a digest,
  or a local image ID), and log each once.
- **Check** the tag: a manifest `HEAD` on the registry, compared with the
  digests of the local image. Nothing changed: nothing else happens.
- **Pull** the tag for the platform the container runs, and read the digest
  that Docker reports.
- **Recreate**: stop the old container, rename it `<name>-picket-old`, create
  the replacement from the old container's last inspect, minus the old
  image's defaults (so a new command, environment, label or healthcheck takes
  effect), and start it. Host settings, Compose labels, volumes, network
  aliases and static addresses are kept.
- **Prove** the replacement: healthy before `--health-timeout` if it has a
  healthcheck, otherwise running, without restart or pause, through
  `--settle`. Then remove the old container and, unless another container or
  tag uses it, the old image.

On failure picket removes the replacement, renames the old container back
and starts it. The failed digest is then blocked until the tag moves or
`SIGHUP`. Errors never stop picket: they are logged and retried at every
cycle.

## When something goes wrong

- `rolled back ... restored=false`: the rollback itself failed. Inspect the
  watched name and `<name>-picket-old`.
- `leftover`: a `<name>-picket-old` container exists, from an interrupted
  replacement. picket stops updating that name until you remove the leftover
  or rename it back.
- `stop unconfirmed`: Docker did not confirm a stop. picket does not restart
  that container, and reports it at every cycle until it is resolved or you
  send `SIGHUP`.
- An auto-remove container or one using `--volumes-from` is refused:
  stopping an auto-remove container would delete the rollback copy, and
  inherited volumes cannot be separated from the container's own.

## Log contract

Lines are written to stdout by Go's slog text handler. Besides time, level
and msg, these keys are stable:

| msg | Keys |
| --- | --- |
| start | version, containers, interval, api_version |
| pinned | container, image |
| stopped | container, image |
| update available | container, image, from, to |
| recreate | container, step (stop, rename, create, start, verify) |
| updated | container, image, from, to, revision, duration |
| rolled back | container, image, to, step, restored, error |
| blocked | container, image, to, since, error |
| error | container, image, error |
| error cleared | container |
| image kept | container, image, reason |
| leftover | container, action |
| cycle | checked, updated, failed, next |

`from` and `to` are manifest digests, and `revision` is the new image's
`org.opencontainers.image.revision` label. A `cycle` line is written even
when nothing changed, and `error` and `blocked` repeat while they last. A
deploy can be confirmed with:

```sh
docker logs picket | grep 'msg=updated container=api'
```

## Security model

The Docker socket is root on the host, so picket is built to be audited. It
trusts the daemon, the Go toolchain, the public PKI and whoever can push the
watched tags.

**Docker.** The client uses Engine API 1.44 (1.49 for inspections when
available, to see which platform a container runs) and refuses any request
outside this list:

| Method | Paths |
| --- | --- |
| GET | `/_ping`, `/version`, `/info` (daemons below API 1.49), `/containers/json` |
| GET | `/containers/{name-or-id}/json`, `/images/{id-or-reference}/json` |
| POST | `/images/create`, `/containers/create` |
| POST | `/containers/{id}/stop`, `/containers/{id}/rename`, `/containers/{id}/start` |
| DELETE | `/containers/{id}` (volumes kept), `/images/{id}` (without force) |

A socket proxy can enforce the same list, but creating a container is enough
to gain root on the host.

**Registries.** HTTPS only, no redirects, trusting only the embedded CA
bundle. Nothing a registry or an image returns can choose a Docker endpoint,
a container or where credentials go. Basic credentials go only to the
registry's own token service, Docker Hub's `auth.docker.io`, or a pair given
with `--auth-realm-host`. Docker receives only the scoped pull token, never
the password.

**Credentials.** `config.json` entries can hold `auth` or a username and
password; picket never runs a credential helper, and refuses to start if a
watched registry needs one. The file is read at every cycle, so it must be
readable by picket's user. For private GHCR packages, use a token with only
`read:packages`.

**Logs.** No credential, token, URL or free-form daemon or registry text is
ever logged: only fixed causes (DNS failure, timeout, certificate rejection,
`toomanyrequests`, `no space left on device`...).

**Seccomp.** `picket-seccomp.json` allows only the system calls picket and
runc need, measured on amd64 and arm64, and returns EPERM for the rest. It
forbids creating, truncating or appending to files. It cannot forbid opening
a file for writing, since runc reopens its exec fifo after installing the
profile: the read-only root filesystem is what prevents writes.

## Auditing

Read, in this order: `main.go` (flags, signals), `internal/roots` (trust
anchors), `internal/dockerapi` (everything picket can ask of the host),
`internal/registry` and `internal/credentials` (untrusted network input and
where credentials go), `internal/recreate` (the replacement's
configuration), `internal/updater` (the cycle, rollback and self-update).

`go.mod` has no `require`, and every branch of the code is tested (`make
check`, `make cover`). To review a new version, read `git diff` between the
two tags.

## Verifying a release

Releases are built by GitHub Actions. Before an image is tagged, the test
workflow lints and scans the code, runs the race tests and a confined Docker
integration on native amd64 and arm64, and checks that the binary builds
reproducibly. The release job then pushes the image by digest, checks both
binaries it contains against the tested ones, attests the digest, and only
then tags that exact index. The image index also carries the binaries'
checksums and the seccomp profile:

```sh
docker buildx imagetools inspect --raw "ghcr.io/example/picket@${PICKET_IMAGE_DIGEST}" |
  jq -er '.annotations["io.picket.seccomp"]' > picket-seccomp.json
gh attestation verify "oci://ghcr.io/example/picket@${PICKET_IMAGE_DIGEST}" --repo example/picket
```

To rebuild a binary from a release tag, with the Go version named by the
`toolchain` line of `go.mod`:

```sh
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -buildvcs=false \
  -ldflags="-s -w -buildid= -X main.version=$(git describe --tags --exact-match)" \
  -o picket .
sha256sum picket
```

## Integration test

On Linux with Docker, Compose, strace and Go: `make integration`. It runs a
local TLS registry, a two-network Compose service and picket under the
release seccomp profile, self-update included, and cleans up after itself.
Where the daemon needs a CA for the loopback registry, set
`PICKET_TEST_INSTALL_CA=1` on a disposable host with sudo.
