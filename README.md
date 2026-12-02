# TeamGopher

**GopherMind** builds software from a written brief, using a model you control. **Burrow** keeps tested functions so
they can be found again instead of rewritten. This repository holds both, plus a local setup for macOS.

| Directory | What it is |
|---|---|
| [`gophermind/`](gophermind/README.md) | The AI coding agent: terminal UI, brief-to-build pipeline, web app, HTTP server, desktop and iOS apps. |
| [`burrow/`](burrow/README.md) | The function library: contracts, test vectors, sandboxed verification, translation to other languages. |
| [`menubar/`](menubar/README.md) | A menu bar app that shows, starts, stops and restarts the local services. |

## How they work together

```
 browser (127.0.0.1:8090)
        |
        v
 GopherMind server ----- chat tool: burrow_lookup (read only) -----> Burrow (127.0.0.1:8085)
   |          |                                                        |           |
   |          +--> brief pipeline: plan, test, build, commit           |           +--> Postgres + pgvector
   |               (does not call Burrow yet)                          |           +--> embedder (127.0.0.1:8083)
   v                                                                   v
 Gemma 4 (127.0.0.1:8081) <--------------------------------------------+
```

The one connection today is the web chat. When you ask for a function, the model can draft its contract and call
`burrow_lookup`:

1. The contract names a verb, an object, typed inputs and outputs, failures and traits.
2. Burrow looks for that exact contract.
3. On a hit, the chat gets the stored code (Go by default), the order of its parameters and when it was verified.
4. On a miss, the chat says so. A miss can also mean the same function is stored under a different spelling.

The tool changes nothing, so it needs no approval. The installer turns it on when Burrow's token file exists. It is
a feature of `gophermind-server`; the terminal UI and `gophermind serve` do not have it.

### What works today and what does not

| Capability | Local setup |
|---|---|
| Plan and build a brief with GopherMind | Works |
| Exact-contract lookup from the web chat | Works, but finds only what the catalog holds |
| Browse the catalog at <http://localhost:8085/> | Works (read only) |
| Store, verify, generate or translate functions | Needs Podman. The Burrow container does not include it |
| Load the 114 seed functions into the catalog | Not done by the installer. A new install starts with an empty catalog |
| Brief pipeline reusing and storing Burrow functions | Not built. [Draft design](gophermind/docs/superpowers/specs/2026-11-07-burrow-leaf-reuse-design.md) |

To build and verify functions on your Mac, set up the Podman sandbox as described in
[`burrow/README.md`](burrow/README.md#sandbox).

## Install

Needs an Apple silicon Mac, about 15 GB of disk for models, plus Go, llama.cpp, OrbStack and the Xcode command line
tools.

```sh
xcode-select --install
brew install go llama.cpp orbstack
open -a OrbStack          # finish its first-run setup
scripts/install.sh --check
scripts/install.sh
```

Then open <http://127.0.0.1:8090/>. Everything listens on the loopback address only.

| Service | Address |
|---|---|
| GopherMind web app | `127.0.0.1:8090` |
| Language model (Gemma 4 26B-A4B) | `127.0.0.1:8081` |
| Embedder (nomic-embed-text v1.5) | `127.0.0.1:8083` |
| Burrow server and catalog browser | `127.0.0.1:8085` |
| Postgres with pgvector | `127.0.0.1:5433` |

Full details, logs, updating and removal: [docs/LOCAL-SETUP.md](docs/LOCAL-SETUP.md).

## GopherMind

### From a brief to a built program

A brief is a markdown file with front matter that describes what to build. Briefs target Go projects.

```sh
gophermind brief validate my-brief.md
gophermind project my-brief.md --repo /path/to/repo    # plan and build in one run
```

- **Plan:** asks about what the brief leaves open, writes a contract, splits it into one task per function, checks
  that every requirement is covered, waits for or records approval, and writes the tests.
- **Build:** builds the tasks wave by wave against those tests, optionally several at once. A task that fails moves
  up a model ladder, can be rewritten by the planner, and then goes to a person.
- **Prove:** runs build, vet, race tests and acceptance tests, and reports `Requirements covered` and
  `Acceptance passed`.
- **Land:** commits to a work branch and fast-forwards the base branch, or leaves a patch. It never pushes.
- **Contain:** on macOS, builds and tests run in a sandbox with restricted files and network. Secrets are kept in an
  encrypted vault.

Reference: [docs/build](gophermind/docs/build/README.md). Fifteen [example briefs](gophermind/examples/briefs/README.md)
range from hello world to a nine-feature system.

### Web app

| Page | What it does |
|---|---|
| Chat | Talk to the model. It can list runs, read their state and files, and look up Burrow functions. Starting, answering, stopping and resubmitting a run need your approval |
| New brief and run pages | Upload a brief, watch the run, answer its questions, stop or resume it, read the model calls |
| Library | Search, edit, compare and rerun saved briefs. This is a library of briefs, not Burrow's function library |
| Harness | Run the example briefs repeatedly and keep the score |
| Pipeline | Live view of a run's tasks |

### Terminal and other clients

- Terminal UI (`gophermind`), one-shot `run` and read-only `ask`, task queues, saved sessions.
- Works with OpenAI-compatible endpoints, with named provider profiles.
- Approval gate, repository path containment and a shell deny-list.
- MCP server and MCP client, [skills](gophermind/docs/SKILLS.md).
- `gophermind serve`: an HTTP and SSE API for [remote and mobile control](gophermind/docs/mobile-serve.md).
- [Desktop app](gophermind/desktop/), [iOS app](gophermind/ios/README.md), [editor plugins](gophermind/editors/README.md).

More: [gophermind/README.md](gophermind/README.md).

## Burrow

A function is identified by its contract, not by its code or language. The same contract always gives the same key,
and every language rendering is checked against the same test vectors.

| Function | How | Needs |
|---|---|---|
| Look up by exact contract | `POST /v1/lookup` without vectors | Database |
| Look up by behavior: also tries similar functions against your test vectors | `POST /v1/lookup` with vectors | Embedder and sandbox |
| Store a Go body with its vectors; only a passing body is served | `POST /v1/store`, `burrow store` | Sandbox and embedder |
| Generate a missing Go function from a contract | `POST /v1/generate` | Model and sandbox |
| Translate a verified function to Python, PHP, Perl, Rust, TypeScript or JavaScript | `POST /v1/build` | Model and sandbox |
| Reuse functions inside other functions, pinned by version | Bundles | Sandbox |
| Read a stored body or its vectors | `GET /v1/functions/{key}/...` | Database |
| Browse the catalog | Web interface | Database |

Also included: a [Go client](burrow/docs/api.md#go-client), maintenance commands (`verify`, `prune`, `verdicts`,
`adversarial`), and 114 seed functions in [`burrow/library/`](burrow/library/) covering strings, lists, numbers,
dates, money, parsing, encoding and hashing.

The [design](burrow/docs/design.md) goes further than the code: usage telemetry, ratings and more languages are
plans.

API reference: [burrow/docs/api.md](burrow/docs/api.md). Commands: [burrow/README.md](burrow/README.md).
