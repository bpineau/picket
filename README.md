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
