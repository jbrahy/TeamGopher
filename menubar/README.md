# TeamGopher menubar

A macOS menu bar app that shows, starts, stops and restarts the local services.

| Row | Port | Runs as | Installed by |
|---|---|---|---|
| Postgres (Burrow catalog) | 5433 | container (OrbStack) | `burrow/deploy/local/compose.yaml` |
| LLM (Gemma 4) | 8081 | launchd agent | `gophermind/scripts/local-llm.sh install` |
| Embedder (nomic) | 8083 | launchd agent | `burrow/scripts/local-service.sh install` |
| Burrow server | 8085 | container (OrbStack) | `burrow/scripts/local-service.sh install` |
| Gophermind (local site) | 8090 | launchd agent | `gophermind/scripts/local-service.sh install` |

Model files are not in this repository.

## Build and run

Needs macOS 13 or later and the Swift compiler (`xcode-select --install`).

```sh
menubar/build.sh
open menubar/TeamGopherMenu.app
```

The build records the path of this checkout. Rebuild if you move it.

`scripts/install.sh` builds this app, starts it at login and installs the services. Stopping Postgres while the
Burrow server is running leaves Burrow without its database.
For Burrow and Postgres logs, run `docker compose -f burrow/deploy/local/compose.yaml logs`.
