# picket

picket keeps an explicit list of Docker containers on the newest image behind
their tag: it polls the registry, pulls a new digest, recreates the container
with the same configuration, and rolls back if the new one does not come up.

It is written in Go with the standard library only, listens on nothing, logs
every decision to stdout, and is meant to be read in full before being trusted
with the Docker socket.

License: MIT.
