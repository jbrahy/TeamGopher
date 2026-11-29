# TeamGopher

Two projects that work together, with a local setup for macOS.

| Directory | What it is |
|---|---|
| [`gophermind/`](gophermind/README.md) | An AI coding agent that works from a written brief, using a model you control. |
| [`burrow/`](burrow/README.md) | A library of tested, multi-language functions, keyed by a language-neutral contract, so later work reuses a stored function instead of rebuilding it. |
| `menubar/` | A menu bar app that starts, stops and shows the local services. |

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

Then open <http://127.0.0.1:8090/>. Example briefs, from hello world to a seven-feature system:
[`gophermind/examples/briefs/`](gophermind/examples/briefs/README.md).

Full details, ports, logs and removal: [docs/LOCAL-SETUP.md](docs/LOCAL-SETUP.md).
