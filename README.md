# picket

picket keeps an explicit list of Docker containers on the newest image behind
their tag: it polls the registry, pulls a new digest, recreates the container
with the same configuration, and rolls back if the new one does not come up.

It is written in Go with the standard library only, listens on nothing, logs
every decision to stdout, and is meant to be read in full before being trusted
with the Docker socket.

License: MIT.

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
or healthcheck can take effect. An explicit value identical to the old
default is indistinguishable from an inherited value. Compose labels,
volume data, network aliases and static IP settings follow the container.
Docker assigns fresh endpoint IDs and dynamic addresses.

## Engine socket permissions

The client checks API 1.44 against the daemon's minimum and maximum.
Only ping and version are unversioned. The complete method and path list is:

| Method | Paths |
| --- | --- |
| GET | `/_ping`, `/version`, `/containers/json` (filtered by name) |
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
can contain `auth` or username and password. A watched registry using
`credsStore` or `credHelpers` requires an inline credential instead.
For private GHCR packages, use a dedicated token with `read:packages`.
Public GHCR packages normally work anonymously. Pulls through Docker receive
only the scoped bearer token obtained by picket. Registry responses and
credentials are excluded from diagnostics.
