# Design: Burrow, the gophermind function library (leaf tasks become reusable, multi-language functions)

Repo: `~/Projects/TeamGopher/burrow`

## Context

gophermind's planner breaks a brief into a tree of tasks; PhaseFlow executes them. Today every
brief rebuilds generic plumbing (retry, CSV parse, HMAC verify) from scratch. Goal: every generic
leaf the planner produces becomes a stored, tested, multi-language library function that later
briefs find and reuse, with ratings and a usage graph so changes and optimizations are tested
across the whole dependency tree.

Status: design only. Nothing built. The local folder `~/Projects/gophermind.com` holds only
`.remember/`; the code location must be confirmed before implementation.

## Decisions made (with John, 2026-10-23)

1. Every generic leaf becomes a library function as soon as the planner conceives it, and is stored.
2. The planner MUST emit each leaf as a typed, language-neutral contract (hard output requirement).
3. Language is a retrieval option: `$function->toGo()`, `toPerl()`, `build('rust')`.
4. A missing language is generated on demand, tested, stored, then returned. Unverified bodies are
   never returned.
5. The library is a standalone service with its own repo plus a catalog service on the server.
   gophermind (planner/PhaseFlow) and other tools are clients. Language sandboxes run beside it.
6. Usage is static + runtime: the call graph comes from assembly/imports, and deployed projects
   also report call counts and timings. Each language plug-in gets a 5th part: a telemetry wrapper
   (sampled, batched, async, never blocks or fails the call; counts and durations only, never
   argument values, so no PII leaves a project). Optimization scores use real traffic when
   present, static fan-in otherwise.
7. Catalog storage is Postgres + pgvector: relational tables, recursive CTEs for tree walks,
   pgvector for contract embedding search, and a separate rollup table for telemetry.
8. First languages: Go (reference), PHP, Python, Perl, Rust, and SQL. SQL is a different kind of
   rendering: dialect counts as the language (`sql/mysql`, `sql/postgres`), the contract declares
   `effects: [db]` plus a schema fixture, and the harness runs the vectors against a seeded
   throwaway database container, comparing result sets.

## Data model

```
Function (intent_key)
  contract       verb, object, inputs, outputs, effects, traits, failure modes (neutral types)
  test_vectors   JSON input -> expected output / failure kind, each with a rating
  renderings[lang][version]
    body, imports, deps, content_hash, behavior_hash, status (candidate|verified|retired)
    metrics: exec time p50/p95, memory, coverage, mutation score, last verified
  edges          calls -> [Function], called_by -> [Function], used_by -> [Project@pin]
```

Neutral types: `string, int64, float64, bool, bytes, list<T>, map<K,V>, record{name:T,...}, optional<T>`; `record{}` (no fields, the value `{}`) is valid since Phase 4i (`docs/plans/2026-10-26-phase-4i-empty-record.md`).
Failure modes are abstract kinds (`timeout`, `invalid_input`); each language renders them idiomatically.

## Keys

| Key | Built from | Purpose |
|---|---|---|
| Intent key | Canonicalized contract (synonym map, sorted, lowercased), sha256 + readable path like `net/http/retry` | Lookup before code exists; one key across all languages |
| Content key | Per language: normalized AST (comments stripped, locals alpha-renamed, formatted), hashed | Merge duplicate bodies |
| Behavior key | Hash of outputs on the shared test vectors | Proves renderings in different languages are the same function |

Lookup: exact intent key -> embedding top 3 -> LLM verifies contract trait by trait -> else build new.
Contracts are immutable; a different contract is a new key.

## Language plug-in (one per language)

1. Type mapping table
2. Failure-mode mapping
3. Hand-written test harness template (reads JSON vectors, emits JSON results)
4. Toolchain sandbox container (no network unless contract declares `effects: [network]`), on the
   server, never the laptop

## On-demand build flow

```
build(lang): verified exists? return
  -> lock (intent_key, lang)
  -> reference = original first-verified body (avoid translation chains)
  -> LLM translates contract + reference into idiomatic target
  -> compile -> run vectors -> pass: store + return; fail: feed errors back, retry N; else error
```

## Ratings (new)

**Test vector ratings** (per vector and per suite):
- Category: happy path / edge / failure
- Kill count: how many mutants or bad translations this vector caught (vectors that never catch
  anything are weak)
- Suite mutation score: mutate the body, measure the share of mutants the suite kills; this is the
  real measure of whether `verified` means anything
- Coverage per rendering (branch coverage from the language's tooling)
- Weak suites (low mutation score) get flagged and new edge vectors generated

**Rendering metrics**:
- Execution time p50/p95 per vector via a benchmark mode in the harness
- Memory, dependency weight, complexity
- Flakiness (same vectors, different results across runs)

**Optimization opportunity score**:
`usage weight (how many functions/projects depend on it, transitively) x time share x headroom`
Headroom comes from: slower than the same function in another language, high complexity, heavy
deps. Ranked list drives what gets optimized first.

## Usage graph and tree testing (new)

- Edges recorded at assembly time (composition code calls library functions) and confirmed by
  static import analysis. Projects pin `(intent_key, lang, rendering version)`.
- When a rendering changes (optimization or fix), the new body is a **candidate** version:
  1. Down the line (callees): run the vectors of everything it calls, including any new
     dependency the change introduced
  2. Itself: behavior key must match the current version exactly; benchmark must beat it by a
     threshold
  3. Up the line (callers): walk `called_by` transitively and run every caller's vectors, then the
     test suites of every project that pins an affected function
  4. All green -> promote candidate to verified; anything red -> candidate rejected, with the
     failing node in the tree reported
- Pinned projects do not move automatically; promotion makes the new version available, and an
  upgrade reruns that project's tree test.

## Open questions (ask one at a time)

1. (Answered: standalone service.) Still open: where gophermind's code is today, for the client side
2. (Answered: static + runtime.)
3. (Answered: Postgres + pgvector.)
4. (Answered: Go, PHP, Python, Perl, Rust, SQL.)
5. (Answered: name Burrow, repo `~/Projects/TeamGopher/burrow`; hosted on cloud for now. Which cloud host, existing or new via `~/Projects/infra/oci`, is decided at Phase 2.) Originally open: which server hosts it (verify over SSH
   before deciding; never the laptop)

## Build order (each phase is shippable and tested before the next)

1. **Contract + keys**: neutral type system, contract schema, canonicalizer, intent key. Go library
   with unit tests (same leaf worded two ways gives the same key).
2. **Catalog**: Postgres + pgvector schema, store/lookup API (exact key, embedding top 3, LLM
   verify step).
3. **Go plug-in + sandbox**: type map, failure map, harness, container; store and verify a first
   hand-written function end to end.
4a. **Real lookup and service** (plan `docs/plans/2026-10-24-phase-4a-embedder-lookup-service.md`): an embedder and an
   LLM verifier on the Mac mini behind the existing lookup (exact key, embedding top 3, verify), embeddings written at
   store time with a backfill, and a loopback-only HTTP service for gophermind (`docs/api.md`).
4b. **On-demand build**: `build(lang)` flow with lock, reference selection, translate, test, retry;
   then add the PHP, Python, Perl, Rust and SQL plug-ins one at a time.
4c. **Feature library**: named bundles of functions, data models, neutral interface and style definitions with
   options and presets, a project-wide control dial, expansion at spec finalization (design:
   `docs/superpowers/specs/2026-10-24-feature-library-design.md`).
5. **Ratings**: benchmark mode, coverage, mutation testing, vector kill counts, opportunity score.
6. **Usage graph + tree testing**: edges, project pins, candidate/promote flow across callers and
   callees.
7. **Telemetry**: per-language wrapper, ingest endpoint, rollups feeding opportunity scores.
8. **gophermind client**: planner emits typed contracts; PhaseFlow resolves generic leaves through
   the service (needs gophermind's code location).

Execution: subagent-driven, one phase at a time, commit per completed step.

## Verification (once built)

- Same leaf worded two ways -> same intent key
- `build('perl')` on a Go-only function -> Perl body generated, passes vectors, stored, behavior key matches Go
- Deliberately broken optimization -> tree test rejects it and names the failing caller
- Mutation test on a weak suite -> flagged, new vectors generated, score rises
