# AGENTS.md - working on picket

picket is a container updater that holds the Docker socket, which is root on
the host. Everyone who runs it is asked to audit it first, so the code is
written to be read: these rules come before any feature.

## Non-negotiables

1. **Standard library only.** `go.mod` has no `require` block, ever. No cgo,
   no `unsafe`, no code generation. A feature that needs a module is out.
2. **Simple, readable code, as little as the job needs.** Plain sequential Go,
   no framework, no interface for a single implementation, no concurrency the
   job does not need, no option nobody asked for. A safety mechanism stays only
   if it is small and obvious.
3. **Untrusted input is parsed in one identified place**, with bounded reads
   and strict decoding into fixed structs: registry headers and bodies, token
   responses, image metadata. Nothing from a registry or an image chooses a
   Docker endpoint, a container, where credentials go, or a behaviour. A
   registry's token challenge can name its token service, which then gets an
   anonymous request unless the operator approved it.
4. **Fail safe, fail loudly.** Never remove a container before its replacement
   is proven up. Never exit on an error after start: log it, retry at the next
   cycle, keep logging it while it lasts.
5. **Least privilege at run time.** No file writes, no subprocess, no listening
   socket; the seccomp profile shipped in the repository must keep passing the
   integration test.
6. **The log format is a contract.** Message names and keys documented in the
   README change only as a breaking change.
7. **No personal or deployment data.** This repository is public: examples and
   fixtures use invented names (`web`, `api`, `example.com`), never a real
   host, path, account or registry other than public ones.
8. **English everywhere, plain ASCII punctuation**: no typographic dashes or
   curly quotes in code, docs or commits.

## Docs

`README.md` is the user and auditor reference: what picket does, flags, log
contract, deployment, security model, the exact Docker endpoints it calls, and
a reading order for auditors. It is updated in the same commit as the behaviour
it describes. No design notes, plans or progress reports are committed here.

## Gate

```sh
make tools    # once: the pinned golangci-lint and govulncheck, into GOBIN
make check    # gofmt, go vet, no dependency, golangci-lint, govulncheck, race tests
make cover   # coverage per package and in total
make integration   # on Linux with Docker, Compose and strace
```

Every branch has a test, error paths included: only `main()` itself, a
single `os.Exit(run(...))`, is not covered. A branch that no test can reach
is removed rather than reached through a hook.

The linters are configured in `.golangci.yml`; fix a finding rather than
silence it, and give the reason next to any exclusion. CI runs the same
targets.

## Package map

- `internal/recreate` derives the create payload from daemon inspect data.
- `internal/dockerapi` owns the Unix transport and method/path allow-list.
- `internal/roots` embeds the public CA bundle and records its checksum.
- `internal/registry` parses image references, challenges, tokens and digests.
- `internal/neterror` reduces HTTP errors to causes that are safe to log.
- `internal/credentials` reads credentials and enforces realm host pairs.
- `internal/updater` owns the cycle, rollback and self-update handover.
