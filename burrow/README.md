# Burrow

Burrow stores generic functions as tested, multi-language library functions, keyed by a language-neutral contract
(verb, object, input and output types, traits and failures). A later request for the same behavior gets the stored
function back, verified against its test vectors, so it is not written again. A language that is missing can be
generated, tested against the shared vectors and stored on demand.

## Use with GopherMind

The web chat of `gophermind-server` has a read-only `burrow_lookup` tool that asks for an exact contract and shows the
stored code. GopherMind's brief pipeline does not call Burrow yet; reusing and storing functions during a build is a
[draft design](../gophermind/docs/superpowers/specs/2026-11-07-burrow-leaf-reuse-design.md). See
[how they work together](../README.md#how-they-work-together).

## Run it locally

On macOS, `scripts/local-service.sh install` starts Postgres with pgvector and the Burrow server as OrbStack
containers, and the embedder natively. See [../docs/LOCAL-SETUP.md](../docs/LOCAL-SETUP.md).

- Web interface: <http://localhost:8085/> (read only, loopback only; [docs/web.md](docs/web.md))
- API: [docs/api.md](docs/api.md). The token is in `.local/token`.

For development, `scripts/local-up.sh` runs the server in the foreground.

## Commands

Print the intent key and canonical form of a contract:

```
go run ./cmd/burrow key contract/testdata/retry_a.json
```

Run `go run ./cmd/burrow` with no arguments for every command. Tests: `go test ./...`. Database tests need
`BURROW_TEST_DSN`, and sandbox tests need Podman.

## Sandbox

Burrow builds and verifies bodies in Podman containers. Go, Python, PHP, Perl, Rust, TypeScript and JavaScript are supported. On
macOS:

```
brew install podman
podman machine init && podman machine start
scripts/build-sandbox-images.sh
BURROW_SANDBOX_TESTS=1 go test -p 1 ./...
```

Keep `-p 1`: the end-to-end tests check for leftover containers, so packages running in parallel fail each other.
The Burrow container of the local setup has no Podman, so it cannot build or verify bodies.

## Library seeds

`library/` holds the seed functions: a contract, test vectors, a Go body and a deliberately wrong body for each
entry of `library/catalog.json`. Check them with the local Go toolchain:

```
go run ./cmd/burrow seed --check library
```

Loading them into a running service needs the Podman sandbox.

## Documents

- Design: [docs/design.md](docs/design.md)
- Later work: [docs/v2.md](docs/v2.md)
