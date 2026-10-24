# Burrow HTTP API

Burrow serves lookup, store and asynchronous builds over HTTP for GopherMind. Only loopback is supported: the service listens on
`127.0.0.1:8085` on devbox, next to GopherMind. There is no TLS and no public listener.

All requests and responses are JSON, UTF-8. Every response carries `Content-Type: application/json; charset=utf-8`,
`Cache-Control: no-store`, `X-Content-Type-Options: nosniff` and `X-Request-Id` (16 hex characters, also in the
server log, so a failure can be matched to a log line).

## Authentication

Every endpoint except `GET /healthz` needs `Authorization: Bearer <token>`. The token is the contents of
`/etc/burrow-token/token` by default (override with `BURROW_TOKEN_FILE`; on devbox the token file is `/etc/burrow-token/token`, root:gophermind 640, readable by the `gophermind` user; the service reads its own private copy through systemd `LoadCredential`). The scheme name is case-insensitive (`Bearer`, `bearer`), followed by exactly one space or tab. A missing,
malformed or wrong token gets 401 with `WWW-Authenticate: Bearer`. A wrong method on a known path is 405 with an
`Allow` header; callers without a valid token get 401 first.

```
Authorization: Bearer 0123456789abcdef0123456789abcdef0123456789
```

`POST` requests must send `Content-Type: application/json` (an optional `; charset=utf-8` is fine). Anything else
is 415 with code `invalid_request`.

## Limits

- Request body: 4 MiB (4194304 bytes). A larger body is 413 with code `invalid_request`.
- A stored Go body must be shorter than 1 MiB (1048576 bytes).
- A type string in a contract is at most 1024 bytes and nests at most 32 levels (`list`, `optional`, `map`, `record`); a longer or deeper one is 400.
- Request JSON is strict: unknown fields, trailing data after the JSON object and a missing required field are 400.
- Vectors: at most 1000 entries.
- At most 4 stores run at once. A fifth gets 429.
- At most 4 builds are held at once: one runs and three wait (one worker; at most one build uses the model and the
  database pool at a time). A build for a fifth distinct function and language gets 429 `busy`, `too many builds
  queued, retry later`, with `Retry-After: 30`. A repeat request for a build already waiting or running is not a new
  build and gets its id. A build runs for at most 45 minutes (worst case:
  4 attempts of up to 300 s of translation plus up to 180 s of sandbox run, plus backoffs).
- A request is cut off after 6 minutes. A store can wait for the host-wide sandbox lock, so allow up to 6 minutes
  on the client side for `POST /v1/store`.

## Error envelope

Every non-2xx response has this shape:

```json
{"error":{"code":"invalid_request","message":"contract: verb must not be empty"}}
```

| Status | code | When | What to do |
|---|---|---|---|
| 400 | `invalid_request` | bad JSON, unknown or missing field, invalid contract, vectors or body, malformed or ambiguous key, a body that fails to compile | fix the request, do not retry as is |
| 401 | `unauthorized` | missing or wrong token | check the token file |
| 404 | `not_found` | unknown route, unknown key, unknown build id, or a known key with no verified Go rendering (key endpoint) or no stored suite (vectors endpoint) | treat as a miss |
| 405 | `invalid_request` | wrong method for a known path | fix the call |
| 409 | `conflict` | build: `function has no verified go rendering to translate from` (store the Go body first); store: the function already has a different vector suite, or the stored suite was replaced while the body was being verified (`stored vectors changed during verification; retry`; nothing was stored as verified, resend the same request) | vectors are write-once: fetch the stored suite with `GET /v1/functions/{key}/vectors` and resubmit your body against it; if the function has no verified rendering, ask the operator to replace the suite (`burrow vectors --replace`) |
| 413 | `invalid_request` | body over 4 MiB | send less |
| 415 | `invalid_request` | wrong content type | send `application/json` |
| 429 | `busy` | too many stores in flight (`too many stores in flight, retry later`) or too many builds queued (`too many builds queued, retry later`); carries `Retry-After: 30` | retry after 30 seconds |
| 500 | `internal` | a bug (panic, or a matched function that vanished); message is generic | report with the `X-Request-Id` |
| 502 | `upstream` | embedder, LLM, sandbox (podman error, timeout, output too large) or database failure; message is always `upstream failure`, details only in the server log | retry with backoff (for example 5 s, 15 s, 45 s, then give up); a lookup that keeps failing is a miss |

Requests with unusual paths such as `//` or `..` may get a 307 redirect with an empty body from the Go router.
Clients should not generate such paths. Keys over 512 bytes, keys that are not valid UTF-8 and keys containing
control characters (including NUL and newline) are 400 `invalid_request`. A client that disconnects gets no
response; the server logs it as status 499, class `canceled`. A request that runs past the 6 minute limit (the handler timeout) is 502
`upstream`.

A body that fails to compile is the caller's fault, so it is 400 with the compiler output (capped at 2048 bytes,
control characters other than newline and tab removed):

```json
{"error":{"code":"invalid_request","message":"body failed to compile: main.go:12:9: undefined: foo"}}
```

## GET /healthz

No auth. Reveals nothing else.

```
GET /healthz
200 {"status":"ok"}
```

## POST /v1/lookup

Request: `{"contract": <burrow-contract/v1 JSON>}`. The contract is parsed strictly (unknown fields rejected).

```json
{"contract":{
  "verb":"Verify","object":"HMAC.Signature",
  "inputs":[{"name":"key","type":"bytes"},{"name":"message","type":"bytes"},{"name":"signature","type":"bytes"}],
  "outputs":["bool"],"effects":[],"traits":["constant time","sha256"],"failures":["invalid_input"]}}
```

Response 200, a hit with a verified Go rendering:

```json
{"outcome":"exact","key":"hmac/signature/validate@bc103e9a75b9",
 "contract":{"verb":"Verify","object":"HMAC.Signature","inputs":[{"name":"key","type":"bytes"},{"name":"message","type":"bytes"},{"name":"signature","type":"bytes"}],"outputs":["bool"],"effects":[],"traits":["constant time","sha256"],"failures":["invalid_input"]},
 "rendering":{"lang":"go","version":1,"body":"package main\n...","behavior_hash":"<64 hex>","content_hash":"<64 hex>","verified_at":"2026-10-24T18:30:00Z"},
 "considered":[],"eligible":true}
```

- `outcome` is `exact` (same intent key), `similar` (a near match the verifier approved) or `none`.
- For `none`, `key`, `contract` and `rendering` are `null` and `considered` lists the candidate keys that were checked.
- The request may carry an optional `"lang"` (default `"go"`; an empty string or an unregistered language is 400,
  `unknown language "<lang>"`). `rendering` is the served rendering in that language.
- `rendering` is `null` when the function is known but has no verified rendering in the requested language. Treat it as a miss.
- `considered` is always an array, never `null`.
- `verified_at` is RFC 3339 in UTC with `Z`.
- `eligible` is `false` when the queried or the stored contract has a non-empty `effects` list. It is informational:
  lookups are never blocked.
- A non-Go rendering is never needed for a pure Go leaf: eligibility (`eligible`, `origin`) depends on the contract's
  effects only, as before, and a Go rendering alone is enough to reuse. Ask for another language only when the caller
  needs it, and start `POST /v1/build` when `rendering` is `null` for it.
- Candidates (renderings whose vectors failed) are never returned by lookup. A function is embedded, and so found by
  similarity, only once it has a verified rendering in some language: a function with only candidates is neither
  embedded nor offered as a similar match (an exact key hit still finds it, with `rendering: null`).
- `rendering` is the served rendering: the FIRST verified body for the function and language. A later passing body
  that differs is stored as verified but not served until a promotion step exists (Phase 6).

```json
{"outcome":"none","key":null,"contract":null,"rendering":null,"considered":["hmac/signature/validate@bc103e9a75b9"],"eligible":true}
```

### Use the stored contract's parameter order

The intent key ignores both the order of `inputs` and the order of `outputs` (`Canonical()` sorts them). After a
hit, the stored rendering takes its inputs and returns its outputs in the order of the STORED contract in the
response, which can differ from the order you asked with. Call the rendering with the stored `contract.inputs`
order and read results in the stored `contract.outputs` order.

### The `origin` mapping for GopherMind

| Situation | origin |
|---|---|
| `exact` or `similar`, and `rendering` is not null | `reused` |
| `none`, or a hit with `rendering: null` | `lookup_missed` |
| the contract has a non-empty `effects` list (`eligible: false`) | `not_eligible` |

## POST /v1/store

Request: the contract, a positional vector suite and the body as one JSON string. An optional `"lang"` names the body's language (default `"go"`; empty or unregistered is 400).

```json
{"contract":{...},"vectors":[{"name":"rfc4231 case 1 valid","category":"happy","input":["CwsLCwsLCwsLCwsLCwsLCwsLCws=","SGkgVGhlcmU=","sDRMYdjbOFNcqK/OrwvxK4gdwgDJgz2nJuk3bC4yz/c="],"expect":{"output":[true]}}],
 "body":"package main\n\nfunc Run(in In) (Out, error) {\n\t...\n}\n"}
```

Response 200 (verified):

```json
{"key":"hmac/signature/validate@bc103e9a75b9","created":true,"status":"verified","version":1,"behavior":"0123456789ab","embedded":true,"reused":false,"served":true,"failures":[]}
```

A body that fails some vectors is a normal 200 with `status` `candidate` and up to 10 failures (texts capped at 200
bytes). It is stored as a candidate and never returned by lookup. It is embedded only when the function already has a
verified rendering:

```json
{"key":"hmac/signature/validate@bc103e9a75b9","created":false,"status":"candidate","version":2,"behavior":"","embedded":false,"reused":false,"served":false,
 "failures":[{"vector":"rfc4231 case 1 valid","expected":"true","actual":"false"}]}
```

`embedded: false` on a verified store means the embedder failed; the function is stored and verified but will not
be found by similarity until `burrow embed` is run (an exact lookup still finds it). `created` says whether the
contract was new.

`reused: true` means the submitted body was byte-identical to ANY verified Go rendering of the function, so
no sandbox run happened and no new rendering was written (the contract and vectors are still saved
idempotently): `status` is `verified` and `version` and `behavior` are those of that rendering.
A changed body, and any body that was only ever a candidate, always goes through verification (`reused: false`). A
reused store still embeds the function if it has no embedding for the current model.

`served: true` means the returned `version` is the one lookups return, the first verified body for the function and
language. A second, different body that also passes is stored as verified (`status` `verified`, `served: false`)
but lookups keep returning the first one; promotion of a later body is Phase 6. A candidate is never served. The live
`hmac/signature/validate` function serves v1.

A non-Go body (`"lang"` other than `go`) must reproduce the behavior of the function's verified Go rendering, so the Go
body has to be stored first. It is verified against the same vectors, and its behavior hash must equal the Go one. A
body that passes every vector but behaves differently is a normal 200 candidate with one failure
`{"vector":"(behavior)","expected":"<12 hex>","actual":"<12 hex>"}`. A function with no verified Go rendering is 409
`conflict`, `function has no verified go rendering; store the go body first`, and nothing is stored.

Errors: 400 for an invalid contract, vectors or body (including a compile failure), 409 when vectors differ from the
stored suite (see the 409 row above for how to recover) or a non-Go store has no Go reference, 429 when busy, 502 for upstream failures.

A store that is rejected with 400 for its body (compile failure, forbidden import, wrong `Run` signature) or for its
contract (effects, an unsupported type) still leaves the contract and its vectors stored, because they are saved
before the body is checked. Vectors are write-once, so a retry with the same contract and DIFFERENT vectors returns
409: retry with the same vectors and a fixed body. A contract with effects can therefore later be returned by lookup
with `rendering: null` and `eligible: false`.

### Pure-leaf eligibility (what the Go plug-in accepts)

- The contract's `effects` must be empty. A contract with effects is rejected by store (400) and reported
  `not_eligible` by lookup.
- Standard library only.
- The body is `package main` with exactly `func Run(in In) (Out, error)`, against the `In` and `Out` types generated
  from the contract (inputs become fields of `In`, outputs `R0`, `R1`, ... of `Out`). It must not declare `init` or
  `main`.
- Failures are returned with `Fail(FailXxx)` using the constants generated from the contract's `failures` list
  (`invalid_input` becomes `FailInvalidInput`).
- Forbidden imports: `os`, `net`, `net/http`, `os/exec`, `syscall`, `unsafe`, `plugin`, `runtime/debug`.
- Vectors are JSON with positional `input` and `expect.output` arrays in the contract's order, bytes as base64, and
  integers within 2^53 in magnitude. A vector that expects a failure uses `"expect":{"failure":"invalid_input"}`.
- Vectors are write-once per function: re-sending the same suite is fine, a different suite is 409.

## POST /v1/build

Registered languages: `go` (the reference, stored with `POST /v1/store`), `python`, `php`, `perl` and `rust` (built by this endpoint or stored with a body that
reproduces the Go behavior). `lang` defaults to `go` on lookup, store and `GET /v1/functions/{key}/{lang}`; `POST /v1/build` requires it. A build for `go`
returns the served Go rendering (200, `id` null) and never queues. Not every function has every language: a translation can fail (`attempts_exhausted`), and
only verified renderings are served. Poll as described under `GET /v1/builds/{id}`.

Builds the verified rendering of a function in another language, asynchronously. The server takes the function's
verified Go rendering as the reference, asks the model to translate it, checks each try in the sandbox against the
stored vectors and the Go behavior hash, and tries up to 4 times. The call returns at once; poll
`GET /v1/builds/{id}` for the result.

Request, both fields required (strict JSON, 4 MiB limit): `key` is `path@prefix` (12 to 64 hex characters after `@`)
or the full 64 hex hash, as text (no URL encoding in a JSON body); `lang` is a registered language other than the
one you already have (`go` itself cannot be built: it is the reference).

```json
{"key":"hmac/signature/validate@bc103e9a75b9","lang":"python"}
```

Response 202 with `Location: /v1/builds/<id>` when a build was queued (or one is already queued or running for this
function and language, in which case you get its id back and no second build is created):

```json
{"id":"0123456789abcdef0123456789abcdef","key":"hmac/signature/validate@bc103e9a75b9","lang":"python","status":"queued","rendering":null}
```

Response 200 when a served verified rendering in `lang` already exists; `id` is `null`, nothing was queued:

```json
{"id":null,"key":"hmac/signature/validate@bc103e9a75b9","lang":"python","status":"verified",
 "rendering":{"lang":"python","version":1,"body":"def run(...):\n ...","behavior_hash":"<64 hex>","content_hash":"<64 hex>","verified_at":"2026-10-25T18:30:00Z"}}
```

- `status` is `queued` or `running` (202) or `verified` (200). `key` is the canonical `path@12hex` key.
- 400: missing or empty `key` or `lang`, unknown field, malformed or ambiguous key, unknown language
  (`unknown language "<lang>"`). 404: unknown key. 409 `conflict`: `function has no verified go rendering to
  translate from`. 429 `busy`: the build queue is full. 502 `upstream`: database failure.
- A build is held in memory by one `burrow serve` process. Run a single `burrow serve` per database: at startup the
  server marks every build of origin `http` that is still `queued` or `running` as failed with class `interrupted`
  (a crash or restart lost it), so a second live instance would have its builds failed. A graceful shutdown (SIGINT
  or SIGTERM) cancels the running build and fails the waiting ones with class `canceled`.
- The model slot is shared: while a build translates, lookup verification waits for the model, and the other way
  round. A lookup whose similar path needs a verification therefore waits for the slot and can wait up to about 300
  seconds while a translation holds it. With builds enabled, give lookups a client timeout of at least 6 minutes (the
  server's own request limit), or look up with exact keys, which never use the model.
- A duplicate `POST /v1/build` that lands just after the build ended but before its slot was released reports the
  row's real state: a verified build answers 200 with the rendering, a failed one 202 with `"status":"failed"` and the
  same id.

## GET /v1/builds/{id}

`{id}` is the 32 lowercase hex characters returned by `POST /v1/build`; anything else is 400, an unknown id 404.

```json
{"id":"0123456789abcdef0123456789abcdef","key":"hmac/signature/validate@bc103e9a75b9","lang":"python","status":"running",
 "attempts":1,"error":null,"rendering":null,"created_at":"2026-10-25T18:30:00Z","finished_at":null}
```

```json
{"id":"0123456789abcdef0123456789abcdef","key":"hmac/signature/validate@bc103e9a75b9","lang":"python","status":"failed",
 "attempts":4,"error":{"class":"attempts_exhausted"},"rendering":null,"created_at":"2026-10-25T18:30:00Z","finished_at":"2026-10-25T18:41:12Z"}
```

- `status` is `queued`, `running`, `verified` or `failed`. `attempts` is the number of attempts recorded so far (0 to 4).
- `error` is `null` unless `status` is `failed`, then `{"class":"<class>"}` (a machine word, never free text).
- `rendering` is filled only for `verified`, and is the rendering lookups serve in that language (the same object as
  in `GET /v1/functions/{key}/{lang}`), so it is the first verified body even if another build verified earlier.
- `created_at` and `finished_at` are RFC 3339 in UTC; `finished_at` is `null` until the build ends.
- Error classes: `attempts_exhausted` (four attempts, none verified), `contract` (the contract cannot be rendered in
  this language), `translator_transport`, `translator_parse`, `translator_timeout`, `translator_canceled`,
  `translator_too_large`, `translator_error` (two translator calls failed in a row), `suite_changed` (the stored
  vectors were replaced during the build), `canceled` (server shutdown or the 45 minute limit), `interrupted` (the
  server restarted or crashed while the build was queued or running), `upstream` (database, sandbox or model-slot
  failure), `internal`, `lock_timeout` (another build of the same function and language held the lock for 15
  minutes), `no_reference` (the Go rendering vanished), `invariant` (a verifier reported a success that does not hold).
- Polling: poll every 10 seconds until `status` is `verified` or `failed`; those are the only terminal statuses.
  The 45 minute limit starts when the single worker picks the build up, not when it is queued. At most 4 builds are
  held, so a build can wait behind 3 others for up to 3 x 45 = 135 minutes before it starts and then run for up to
  45 more: 180 minutes from the request at the very worst. Set a client-side cap on polling of about 185 minutes
  (180 plus a few minutes of slack) and treat hitting it as an unknown outcome, not a failure; the build row still
  ends in `verified` or `failed` (class `interrupted` after a restart). A
  `failed` build is a miss for that language; the caller may start a new build later, since a failed build leaves
  nothing served.

## GET /v1/functions/{key}/{lang}

Returns the served verified rendering in `{lang}` (the first verified body). `{lang}` is a registered language name such as `go`, which may itself contain `/`; the longest registered name that ends the path wins. `{key}` is `path@prefix` (a path, `@`, then 12 to 64 lowercase hex
characters) or the full 64 hex hash, URL-encoded once. The path contains `/` and the separator is `@`, so encode
them as `%2F` and `%40`:

```
GET /v1/functions/http%2Frequest%2Fretry%402199fcd9ca20/go
GET /v1/functions/<64 hex characters>/go
```

`/go` behaves exactly as it always has.

A key that still contains `%` after one decoding (double encoding), a missing or unregistered language suffix, a malformed key or an
ambiguous prefix is 400. An unknown key, or one without a verified rendering in that language, is 404 `no verified <lang> rendering`.

```json
{"key":"hmac/signature/validate@bc103e9a75b9",
 "rendering":{"lang":"go","version":1,"body":"package main\n...","behavior_hash":"<64 hex>","content_hash":"<64 hex>","verified_at":"2026-10-24T18:30:00Z"}}
```

## GET /v1/functions/{key}/vectors

Returns the stored vector suite for a function, semantically as stored (the suite is kept as jsonb, so object key order may differ from what was sent). Same auth, same `{key}` forms and validation as the
`/{lang}` endpoint, with `/vectors` as the suffix.

```
GET /v1/functions/hmac%2Fsignature%2Fvalidate%40bc103e9a75b9/vectors
200 {"key":"hmac/signature/validate@bc103e9a75b9","vectors":[{"name":"rfc4231 case 1 valid","category":"happy","input":[...],"expect":{"output":[true]}}, ...]}
```

400 for a malformed or ambiguous key, 404 for an unknown key or a function with no stored suite.

Recovering from a 409: fetch the stored suite here and resubmit your body against it. When a first store failed
(for example the vectors were wrong) and the function has no verified rendering, the operator can replace the
stored suite with `burrow vectors --replace <key> <vectors.json>`; that is refused once any language has a verified
rendering. This is best effort for GopherMind: an agent that gets a 409 should use the fetched suite, and fall back
to a new contract if the suite cannot test its body.

## Operating notes

- `burrow serve` reads `BURROW_DSN`, `BURROW_TOKEN_FILE` (default `/etc/burrow-token/token`), `BURROW_ADDR` (default
  `127.0.0.1:8085`), `BURROW_EMBED_URL` and `BURROW_EMBED_MODEL`, `BURROW_LLM_URL` and `BURROW_LLM_MODEL`. It refuses
  to start, before touching the database or the port, when the token file is missing, empty, under 32 bytes, readable
  by other users or a symlink, or when the address is not a loopback IP literal with a numeric port
  (`BURROW_ALLOW_NONLOOPBACK=1` overrides the address check; it is not supported on devbox).
- Each request logs one line: route, status, duration, remote address, request id and an error class. The key
  endpoints are logged as `GET /v1/functions/{key}/{lang}` and `GET /v1/functions/{key}/vectors`. Bodies, keys, contract text, the token and the DSN are never
  logged. The build endpoints are logged as `POST /v1/build` and `GET /v1/builds/{id}`; request log lines never
  carry a build id, key, code or prompt. The separate per-build completion line carries the build id, the outcome and the
  error class only (no key, code or prompt).
- SIGINT or SIGTERM shuts down gracefully: in-flight requests get 10 seconds to finish, the running build is canceled
  (it finishes `failed`, class `canceled`) and waiting builds are failed the same way. Shutdown waits for the
  running build, so it relies on the translator call and the sandbox honoring cancellation promptly. A hard kill
  (for example systemd after its stop timeout, or SIGKILL) leaves the row `running`; the next `burrow serve` start marks
  it `interrupted`.
- Builds need the sandbox image and the model server. The database pool (pgx default, at least 4 connections) is
  enough for the one running build, which uses 2 (its lock and its work), plus requests.
- `burrow build <key> <lang>` runs the same build in the foreground with origin `cli` (timeout 45 minutes) and prints
  `exists <key> <lang> v<N>`, `built <key> <lang> v<N> behavior <12 hex> attempts <n>` or fails with
  `burrow: build failed: <class> after <n> attempts (build <id>)`; stderr carries one `attempt <n>: <status>` line
  per attempt. It reads `BURROW_LLM_URL` (default `http://10.20.0.2:8082`) and `BURROW_LLM_MODEL`.
  SIGINT or SIGTERM cancels the build: the row finishes `failed` with class `canceled`, the build lock is released,
  and the command prints `burrow: build canceled (build <id>)` and exits 130. A SIGKILLed CLI build leaves its row
  `running` and nothing sweeps it automatically (`burrow serve` only sweeps origin `http`). Run `burrow build --sweep`
  to fail the origin `cli` rows still queued or running; it prints `interrupted <N>`. It cannot tell a live build from
  a dead one, so the operator must make sure no `burrow build` is running first.
- `burrow build` does not share the model slot with a running `burrow serve`, so a CLI translation and a server
  translation or lookup verification may call the model at the same time. Use the HTTP API while `burrow serve` is up.
- A panic is logged with its request id, route and stack trace, never request data.
- Manual maintenance on the box (nothing schedules these; run them by hand or add a timer):
  `burrow prune [<key>] [--keep N]` deletes old candidate renderings, `burrow sweep-test-schemas` drops leftover
  `burrow_test_*` schemas, `burrow verdicts [--clear] [--verifier NAME]` lists or clears the cached verifier
  verdicts, `burrow vectors --replace <key> <vectors.json>` replaces a stored suite while the function has no verified
  rendering. A `nomatch` verdict stays cached until it is cleared or `llm.PromptVersion` changes (the cache key
  includes the prompt version), so a wrong `nomatch` needs `burrow verdicts --clear`.
