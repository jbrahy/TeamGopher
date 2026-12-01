# Local setup

## What runs where

| Service | Address | Runs as |
|---|---|---|
| Language model (Gemma 4 26B-A4B) | `127.0.0.1:8081` | native, launchd agent `com.gophermind.local.llm` |
| Embedder (nomic-embed-text v1.5) | `127.0.0.1:8083` | native, launchd agent `com.gophermind.local.embedder` |
| GopherMind server | `127.0.0.1:8090` | native, launchd agent `com.gophermind.local.server` |
| Menu bar app | none | native, launchd agent `com.gophermind.local.menubar` |
| Burrow server | `127.0.0.1:8085` | OrbStack container |
| Postgres with pgvector | `127.0.0.1:5433` | OrbStack container |

The models run natively to use the Mac's GPU. GopherMind runs natively because it sandboxes the code it runs with
the macOS sandbox. Everything listens on the loopback address only.

## Requirements

- An Apple silicon Mac. The setup was developed on one with 48 GB of memory.
- The language model file is 14.4 GB. On a Mac with less memory, lower the context size:
  `GM_LLM_CTX=65536 gophermind/scripts/local-llm.sh install`.
- Go, llama.cpp (`/opt/homebrew/bin/llama-server`), OrbStack and the Xcode command line tools.

## Models

`scripts/install.sh` downloads these if they are missing and checks their SHA-256. Both are published under
Apache-2.0.

| File | Source | Location |
|---|---|---|
| `gemma-4-26B_q4_0-it.gguf` | `google/gemma-4-26B-A4B-it-qat-q4_0-gguf` on Hugging Face | `~/.gophermind/local/models/` |
| `nomic-embed-text-v1.5.f16.gguf` | `nomic-ai/nomic-embed-text-v1.5-GGUF` on Hugging Face | `~/.cache/burrow-models/nomic/` |

## What the installer changes

- Sets OrbStack to start at login.
- Writes the launchd agents above to `~/Library/LaunchAgents/`.
- Keeps GopherMind state, including its access token, in `~/.gophermind/local/`.
- Writes the Burrow API token to `burrow/.local/token`.
- Builds the menu bar app in `menubar/`.

The services run from this checkout. If you move it, run the installer again.

GopherMind is installed offline: a brief run does not download Go modules. To allow downloads, install it with
`GM_LOCAL_ONLINE=1 gophermind/scripts/local-service.sh install`.

## Status and logs

```sh
gophermind/scripts/local-llm.sh status
burrow/scripts/local-service.sh status
gophermind/scripts/local-service.sh status
docker compose -f burrow/deploy/local/compose.yaml logs
```

The native services log to `~/Library/Logs/gophermind-local/`.

## Updating

```sh
git pull
scripts/install.sh
```

## Removing

```sh
gophermind/scripts/local-service.sh uninstall
burrow/scripts/local-service.sh uninstall
gophermind/scripts/local-llm.sh uninstall
launchctl bootout "gui/$(id -u)/com.gophermind.local.menubar"
rm ~/Library/LaunchAgents/com.gophermind.local.menubar.plist
```

Models, state, tokens and the database volume are kept.

`docker compose -f burrow/deploy/local/compose.yaml down -v` deletes the Burrow database. The compose project is
named `local`, so any other checkout of Burrow on the same Mac shares that database.

## Limits

- A new Burrow catalog is empty, and the installer does not load the seed functions, so the chat's `burrow_lookup`
  finds nothing until functions are stored.
- `go build ./...` in `gophermind/` fails on the desktop app until its frontend is built (`npm install && npm run build`
  in `gophermind/desktop/frontend`). The installer does not build the desktop app.
- Burrow's sandboxed builds need Podman, which the Burrow container does not include. Lookup and browsing run in the
  container; building and verifying new functions there is not supported.
