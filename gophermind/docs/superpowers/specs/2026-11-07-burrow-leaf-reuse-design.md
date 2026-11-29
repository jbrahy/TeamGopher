# Burrow leaf reuse: design (draft for John, 2026-11-07)

Status: DRAFT, not approved. Written because John asked on 2026-11-07 that the local brief runs "make sure it's using the burrow", and nothing in the build pipeline calls Burrow today. The only Burrow caller in GopherMind is the chat's `burrow_lookup` tool (`gophermind-lib/serve/chattools_burrow.go`). The planner and executor have no Burrow code.

Sources this draft argues from: `docs/ROADMAP.md` section 3 (where Burrow plugs in; John allowed Burrow lookups on 2026-10-23), `docs/specs/gopher-burrow-gophermind-shared-spec.md` sections 4, 6 and 7.4, and Burrow's `docs/api.md` (`POST /v1/lookup`, `POST /v1/store`, the `origin` mapping for GopherMind, pure-leaf eligibility). The Gopher language and the import stage of the shared spec are out of scope here.

## Intent

Before the executor asks the model to build a pure leaf, ask Burrow for a verified function with the same contract. Use a hit as the leaf's implementation, verified by the same gates as a built one. After a built pure leaf is verified, store it in Burrow with its vectors so the next run can reuse it. Record per leaf where the code came from, and show it.

Why now: the example-brief lap started on 2026-11-07 03:12 PST is producing a bug list on the local laptop. John wants that lap, and every later one, to exercise Burrow. Without this work no run ever touches Burrow, so the reuse path has no bugs to find.

## Goals

- A pure leaf whose contract matches a stored Burrow function is not built by the model; its code comes from the bundle Burrow returns, and the leaf's own Go test must still pass against it.
- A pure leaf the model built, once verified, is stored in Burrow with its vectors and provenance (project, run id, leaf id).
- Every function node ends the run with an `origin`: `built`, `reused`, `lookup_missed` or `not_eligible`; the run report and the run page show it, and a reused leaf names the bundle id and version. The lookup trail is kept in the run folder.
- Burrow being down or slow never fails a run. A lookup error means `built`; a store error is logged and the leaf stays verified.

## Non-goals

- Gopher plan language, GBNF decompose, the import stage (`from=`, `burrow=`, `pin=`). Those stay in the shared spec for later.
- Bundles with helpers beyond what a hit returns. v1 consumes helpers as returned; it never stores a body that depends on another Burrow function.
- Non-Go renderings, `POST /v1/build`, `POST /v1/generate`.
- Changing which leaves the planner classes as `pure`.

## Anti-goals (a failure even if it works)

- A reused body that bypasses any executor gate (reply gate, scan, the leaf's Go test, acceptance). The shared spec's rule stands: a reused body passes the same checks as a built one.
- A store of a body whose vectors were not proven against it. Burrow refuses that itself (the body becomes a `candidate`), but GopherMind must not send vectors it did not run locally first.
- Burrow calls from the laptop harness that make a run wait more than a minute per leaf. Burrow caps gate lookups at 2 in flight and answers 429 `busy`; a 429 is a miss, not a retry loop.
- Any identifier special-cased in production code (no "hello", no brief names).

## Constraints

- Burrow URL and token: the server already reads `GOPHERMIND_BURROW_URL` and `GOPHERMIND_BURROW_TOKEN_FILE` (`~/.gophermind/local/run-server.sh` sets them). `brief run` is a child process of the service, so the executor reads the same two variables; a `burrow:` section in `gophermind.yaml` with `url` and `token_file` is the equivalent for the CLI. Unset means Burrow off, origin `built` for every leaf, and no change in behaviour from today.
- Burrow is local on the laptop (127.0.0.1:8085, launchd `com.gophermind.local.burrow`) and on devbox (127.0.0.1:8085). Timeouts: 60 s for lookup, 6 minutes for store (Burrow's own cap), both in the background of the leaf's verification so the run does not sit on a store.
- U.S. models only; nothing here adds a model call except the testwriter's vectors (same local Gemma).
- No em dashes, no emojis in anything written.

## The parts already decided (roadmap and shared spec)

1. **Where Burrow plugs in:** the leaf stage of the executor, before the model builds a generic leaf (lookup) and after a built leaf is verified (store). Nowhere else.
2. **Eligibility:** pure Go, no effects, standard library only, no `os`, `net`, `net/http`, `os/exec`, `syscall`, `unsafe`, `plugin`, `runtime/debug` imports; tests expressible as input and output vectors.
3. **Origin values:** `built`, `reused` (with bundle id and version), `lookup_missed`, `not_eligible`. The web already reads an `origin` field from the function node document (`gophermind-lib/serve/briefstate.go`), today always empty.
4. **A hit is called with the stored contract's parameter order** using `bundle.param_order`, `input_map` and `output_map`, never by name.
5. **The accept path has no model.** Lookup in gate mode: Burrow runs the requester's vectors against every candidate in its sandbox and answers hit or miss.

## The how (my calls; marked so John can overrule)

### Eligible leaf (my call)

A function node is eligible when all of these hold: node `class` is `pure`; the contract's `side_effects` is empty; the signature's parameter and result types all map to Burrow's type grammar (`string`, `int64`, `float64`, `bool`, `bytes`, `list<T>`, `optional<T>`, `map<string,V>`, `record{...}` for a named struct declared in the plan's contracts); the result list is either values only, or values plus a final `error`; the node has no `uses` of another plan function. Anything else is `not_eligible` and is built as today. Go `int` maps to `int64`, `[]byte` to `bytes`, `*T` to `optional<T>`, `[]T` to `list<T>`, `map[string]T` to `map<string,T>`; a named struct from `contracts.json` maps to `record{}` with its exported fields; any other type (interfaces, channels, funcs, non-string map keys, types from other packages) makes the leaf `not_eligible`.

### Contract adapter (my call)

`burrow-contract/v1` is built mechanically from the node contract, no model: `verb` is the first CamelCase word of the function name, `object` is `<Package>.<rest of the name>` (`CountWords` in package `text` becomes verb `Count`, object `Text.Words`); `inputs` are the parameters in signature order with their names; `outputs` the non-error results; `effects` empty; `traits` empty in v1; `failures` one name per contract `errors` entry whose `returns` names a sentinel (`ErrInvalidInput` becomes `invalid_input`). A leaf whose errors are not all sentinels is still eligible for lookup (failures empty means no failure vectors) but not for store; see below. Naming differences between authors are what Burrow's embedding nomination is for, so a mechanical verb and object are enough for v1. Phase 8 of the roadmap (the contract stage emitting the Burrow contract) can replace this adapter later without changing anything downstream.

### Vectors (John decides; my recommendation is A)

Gate mode needs 1 to 64 vectors in the requester's contract order. The testwriter today writes a Go test file per node and no vectors.

- **A (recommended).** For eligible leaves the testwriter's reply carries, next to the fenced Go test, a fenced JSON block `vectors` in Burrow's suite shape (positional `input`, `expect.output` or `expect.failure`, optional `name` and `category`). The planner validates the JSON against the adapter's contract (count, types, failure names) and stores it as `_state/vectors/<node>.json`; a reply without valid vectors for an eligible leaf is not a refusal: the leaf keeps its Go test and becomes `lookup_missed` with reason `no_vectors`. The Go test and the vectors are two views of the same cases, and the planner asks for that in the prompt; it does not check they agree, because the store step proves the vectors against the built body before sending them.
- **B.** Vectors only, and GopherMind generates the Go table test from them. Fewer model tokens, but every pure leaf's test becomes a table test with no setup, which drops the testwriter's existing refusal rules for those leaves and changes what the hello and csvstat runs have passed on.
- **C.** Legacy lookup (no vectors, exact key only) and no store. Cheapest, but the catalog has 2 functions, so every lookup misses, nothing is ever stored, and the lap would "use Burrow" in name only.

### Lookup (my call)

In `runLeaf`, after the preflight and before the first model call: if the leaf is eligible, has vectors and Burrow is configured, `POST /v1/lookup` in gate mode with the adapter's contract and the vectors. On `hit`: write the bundle into the leaf's work tree as a subpackage `internal/burrowfn/<intent hash prefix>/` holding `body.go` and `types.go` as returned (package name rewritten from `main` to the directory name, and the same for each helper), and write the leaf's own file as a wrapper with the contract signature that builds `In` from the parameters in `input_map` order, calls `Run`, maps `Out` back through `output_map` and turns a `Fail` kind into the contract's sentinel error. The wrapper and the subpackage then go through the leaf's normal ladder as if a model had replied with them: reply gate, scan, compile, the leaf's Go test, and later acceptance. If any gate fails, the reuse attempt is discarded (files removed), the leaf is built by the model as today, and the origin is `lookup_missed` with reason `hit_failed_gates` so the mismatch is visible. On `miss`, 429, timeout or any error: `lookup_missed` (reason from Burrow, or `burrow_unavailable`) and build as today. `not_eligible` from Burrow maps to `not_eligible`.

### Store (my call)

After an eligible, built leaf reaches `verified` and has vectors: generate a Burrow body from the leaf's function (the function source verbatim, plus a `Run(in In) (Out, error)` that maps positional inputs to the call and the results to `Out`, with each sentinel error mapped to `Fail(FailXxx)`); run that body against the vectors locally with the same glue Burrow returns (a `go test` in a temp module); only when every vector passes, `POST /v1/store` with the contract, the vectors, the body and provenance `{project: <brief title slug>, run_id: <run id>, leaf_id: <node id>}`. A body that fails a local vector is not sent; the origin stays `built` and the leaf's Burrow record says `store_skipped: vectors_disagree`. A store that returns `candidate` or an error is logged the same way. The store runs after the leaf's result is written, so a slow Burrow never delays the wave.

### Record and display (my call)

- Per leaf, `_state/burrow/<node>.json`: the contract sent, origin, reason, bundle id and version on a hit, the lookup trail as Burrow returned it, the store response if any. The node document gets `origin` (and `burrow_bundle`, `burrow_version` on a hit) so the existing web field fills in.
- The run report (`report.json` and the page) lists origin counts and the reused leaves with their bundle id. The run page shows origin per node and links the trail.
- `brief diagnose` prints the Burrow line per leaf.

## Decisions for John

1. Vectors: A, B or C above.
2. Should the hello and the other example briefs' pure leaves be stored into the laptop Burrow during the bug-list lap, or lookup only until the design has run once end to end? (My recommendation: lookup and store both on from the first run with this code; the catalog is the point.)
3. Store eligibility when the contract's errors are not sentinels: skip the store (recommended) or ask the model to rewrite the leaf with sentinels.
4. Provenance `project`: the brief title slug (recommended) or the library brief id.

## Left to the builder

Package layout for the adapter and client (a new `gophermind-lib/build/burrow` package wrapping the serve client is the obvious shape); exact wrapper code generation; the vector JSON schema used to validate the testwriter block; the settings keys; the report fields; test fixtures from Burrow's wire examples in `docs/api.md` (`lookup_hit.json`, `lookup_miss.json`, `provenance.json`).
