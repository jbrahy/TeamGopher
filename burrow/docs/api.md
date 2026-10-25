# Burrow HTTP API

Burrow serves lookup, store, asynchronous builds and asynchronous generate-from-contract jobs over HTTP for GopherMind. Only loopback is supported: the service listens on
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
- Duplicate keys in a JSON object are accepted and the last one wins, on every route (Go's decoder).
- `POST /v1/generate` adds: a contract of at most 16384 bytes (as re-encoded), input names and the verb matching
  `^[A-Za-z][A-Za-z0-9_]{0,63}$`, and `correlation` of 1 to 128 printable ASCII characters (see that section).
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
| 400 | `invalid_request` | bad JSON, unknown or missing field, invalid contract, vectors or body, malformed or ambiguous key, a body that fails to compile; generate: a contract with effects, an input name or other contract word that is not a plain identifier, a missing or non-`go` `lang`, an empty `vectors` array, a bad `correlation`; confirm: a missing or malformed `suite_sha256` | fix the request, do not retry as is |
| 401 | `unauthorized` | missing or wrong token | check the token file |
| 404 | `not_found` | unknown route, unknown key, unknown build id, or a known key with no verified Go rendering (key endpoint) or no stored suite (vectors endpoint) | treat as a miss |
| 405 | `invalid_request` | wrong method for a known path | fix the call |
| 409 | `conflict` | generate: `a generate job for this function is running; retry when it ends` (vectors that differ from the running job's, or a job that just ended), or `vectors differ from the stored suite`; confirm: `stored vectors differ from suite_sha256; fetch them again`; build: `function has no verified go rendering to translate from` (store the Go body first); store: the function already has a different vector suite, or the stored suite was replaced while the body was being verified (`stored vectors changed during verification; retry`; nothing was stored as verified, resend the same request) | vectors are write-once: fetch the stored suite with `GET /v1/functions/{key}/vectors` and resubmit your body against it; if the function has no verified rendering, ask the operator to replace the suite (`burrow vectors --replace`) |
| 413 | `invalid_request` | body over 4 MiB | send less |
| 415 | `invalid_request` | wrong content type | send `application/json` |
| 429 | `busy` | too many stores in flight (`too many stores in flight, retry later`) or too many builds or generate jobs queued (`too many builds queued, retry later`; builds and generates share one queue); carries `Retry-After: 30` | retry after 30 seconds |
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
 "considered":[],"eligible":true,"awaiting_confirmation":false}
```

- `outcome` is `exact` (same intent key), `similar` (a near match the verifier approved) or `none`.
- For `none`, `key`, `contract` and `rendering` are `null` and `considered` lists the candidate keys that were checked.
- The request may carry an optional `"lang"` (default `"go"`; an empty string or an unregistered language is 400,
  `unknown language "<lang>"`). `rendering` is the served rendering in that language.
- `rendering` is `null` when the function is known but has no verified rendering in the requested language. Treat it as a miss.
- `considered` is always an array, never `null`.
- `awaiting_confirmation` is always present. It is `true` only for a hit in `go` with `rendering: null` when a body
  that Burrow generated exists but its model-written test vectors are not confirmed yet (see "Trust model for
  generated code"). Such a body is never returned. `false` in every other case.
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
{"outcome":"none","key":null,"contract":null,"rendering":null,"considered":["hmac/signature/validate@bc103e9a75b9"],"eligible":true,"awaiting_confirmation":false}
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
| `none`, or a hit with `rendering: null` (including a hit with `awaiting_confirmation: true`) | `lookup_missed` |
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

A function whose stored suite was written by the model and is not confirmed yet (see "Trust model for generated code")
is the one exception to write-once vectors. A store that sends the identical suite confirms it (the model's body
stays the served v1, and this store's own body is stored as the next version with `served: false`). A store that
sends a different suite supersedes it: the suite becomes the caller's, every rendering of the function in every
language is retired (status `retired`, not deleted) and the stored body is verified against the new suite. A
suite that is confirmed, or came from a caller, is fixed: a different one is 409 as above.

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
  translate from`. 429 `busy`: the queue is full (translate builds and generate jobs share one queue of 4 and one worker). 502 `upstream`: database failure.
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

## POST /v1/generate

Asks Burrow to write the Go body for a contract, test it in the sandbox and store it. It is asynchronous like
`POST /v1/build`: the call returns at once, then poll `GET /v1/builds/{id}`. Only `go` can be generated. The contract must
be a pure function (no effects). Use it after a lookup missed and before writing the function yourself.

Request (strict JSON, 4 MiB limit, `Content-Type: application/json`). Unknown fields, trailing data and a missing
required field are 400; a duplicate key is accepted and the last one wins:

| field | required | meaning |
|---|---|---|
| `contract` | yes | a `burrow-contract/v1` object, as in lookup |
| `lang` | yes | must be `"go"`; anything else is 400 `only go can be generated` |
| `vectors` | no | a vector suite, the same format as `POST /v1/store`. Omitted or `null`: Burrow proposes a suite. `[]` is 400 |
| `correlation` | no | your own label for the job, 1 to 128 printable ASCII characters (`!` to `~`, no spaces). Echoed in responses and kept on the job, never logged. The value of the first POST stays with the job |

```json
{"contract":{"verb":"Clamp","object":"Number.Range","inputs":[{"name":"value","type":"int64"},{"name":"low","type":"int64"},{"name":"high","type":"int64"}],"outputs":["int64"],"effects":[],"traits":["inclusive bounds","low above high is invalid input"],"failures":["invalid_input"]},
 "lang":"go",
 "vectors":[
  {"name":"inside","category":"happy","input":[5,0,10],"expect":{"output":[5]}},
  {"name":"below","category":"edge","input":[-3,0,10],"expect":{"output":[0]}},
  {"name":"low above high","category":"failure","input":[1,10,0],"expect":{"failure":"invalid_input"}}],
 "correlation":"gm-42/leaf-7"}
```

### Validation

Everything is checked before anything is written, so a 400 stores nothing (unlike `POST /v1/store`, which saves the
contract and vectors before it checks the body). A 409 may still follow a contract write. A 400 is the caller's fault;
do not retry as is. The rules are those of lookup and store, plus these, because the contract text is shown to the model:

- `effects` must be empty.
- The contract as re-encoded must be at most 16384 bytes.
- `verb` and every failure kind match `^[A-Za-z][A-Za-z0-9_]{0,63}$`. `object` is dotted identifiers (each
  `[A-Za-z][A-Za-z0-9_]*`) of at most 128 characters.
- Every input `name` matches `^[A-Za-z][A-Za-z0-9_]{0,63}$` (names are also unique ignoring case). Input types, output
  types and traits are each one printable line of at most 200 characters (a type is also limited to 1024 bytes and
  32 levels as everywhere; a trait has no comma and no control characters).
- The Go plug-in must be able to render the contract (a type it cannot render is 400 `contract: ...`).
- `vectors`, when sent: 1 to 1000 entries, each valid for the contract (non-empty unique `name`, `category` `happy`,
  `edge` or `failure`, positional `input` and `expect.output` matching the contract, bytes as base64, integers within
  2^53), and at least one failure vector when the contract lists failures.
- `correlation` as in the table; an empty string is 400.

### Responses

202 with `Location: /v1/builds/<id>`: a job was queued, or one is already queued or running for this function (you get its
id and real status back; no second job is created). `vectors_source` is the source of the suite the job will use when one
is stored already (`caller`, or `model` for an earlier model-written suite) and `null` while Burrow is still to propose
one; the job row gets it when the suite is settled, so read it from `GET /v1/builds/{id}`:

```json
{"id":"0123456789abcdef0123456789abcdef","key":"number/range/clamp@4dc240937753","lang":"go","kind":"generate","status":"queued","vectors_source":"caller","rendering":null,"correlation":"gm-42/leaf-7"}
```

```json
{"id":"0123456789abcdef0123456789abcdef","key":"number/range/clamp@4dc240937753","lang":"go","kind":"generate","status":"running","vectors_source":null,"rendering":null,"correlation":null}
```

200 with `status` `verified`: the function already has a served Go rendering (or the repeated POST found the job just
verified). `id` is `null`, nothing was queued, and `rendering` is the served body:

```json
{"id":null,"key":"number/range/clamp@4dc240937753","lang":"go","kind":"generate","status":"verified","vectors_source":"caller",
 "rendering":{"lang":"go","version":1,"body":"package main\n...","behavior_hash":"<64 hex>","content_hash":"<64 hex>","verified_at":"2026-10-25T18:30:00Z"},
 "correlation":null}
```

200 with `status` `unconfirmed`: a body exists that passed only a model-written suite that nobody has confirmed. There is
never a body in this answer. `id` is the latest unconfirmed job (or `null` if none can be found). Confirm the suite or
send a different one (see "Trust model for generated code"); sending the same request again changes nothing:

```json
{"id":"0123456789abcdef0123456789abcdef","key":"number/range/clamp@4dc240937753","lang":"go","kind":"generate","status":"unconfirmed","vectors_source":"model","rendering":null,"correlation":"gm-42/leaf-7"}
```

Errors (envelope as above):

- 400 `invalid_request`: see "Validation".
- 409 `conflict`: the request sent `vectors` that differ from the function's stored suite and cannot replace it. Either a job
  for the function is waiting or running (`a generate job for this function is running; retry when it ends`, also
  returned in the short window where a job has just ended and its slot is not released yet), or the stored suite is a
  caller's or a confirmed one (`vectors differ from the stored suite`; fetch it with `GET /v1/functions/{key}/vectors`).
  A different suite replaces only an UNCONFIRMED model suite, and only when no job is active.
- 429 `busy`, `Retry-After: 30`: the queue holds 4 jobs and this request would need a new one.
  A full queue still answers a request that needs no new job: `verified` (200) or `unconfirmed` (200).
  Different `vectors` on a full queue are 409 when a body is served or unconfirmed and 429 when a new job would be needed.
- 502 `upstream`: database failure, or the service has no model server configured.

A repeated POST for a function whose last job `failed` starts a new job (202). At most one generate job exists per
function at a time.

### What a job does

1. Takes the stored suite. With no stored suite and no `vectors`, calls the model to propose one (at most 12 vectors, at
   most 2 calls) and keeps the vectors that pass Burrow's checks. With `vectors` or a stored suite no proposer call is made.
   A model-proposed suite needs at least 3 acceptable vectors, one of them expecting an output, or the job ends `no_vectors`.
2. Asks the model for a body (up to 4 attempts), shows it the suite as examples and, after a failed attempt, feedback
   from the sandbox. Each body must pass a stricter lint, then the sandbox runs every vector. A passing body is run a
   second time with the vector order reversed and must pass again (`nondeterministic` otherwise).
3. A body that verified against a caller suite (or a confirmed model suite) is stored as verified and served: status
   `verified`. A body that verified only against an unconfirmed model suite is stored but not served: status
   `unconfirmed`.

The import allowlist for generated bodies (standard library only): `bytes`, `cmp`, `container/heap`, `container/list`,
`crypto/hmac`, `crypto/md5`, `crypto/sha1`, `crypto/sha256`, `crypto/sha512`, `crypto/subtle`, `encoding/base64`,
`encoding/binary`, `encoding/hex`, `encoding/json`, `errors`, `fmt`, `hash/crc32`, `hash/fnv`, `maps`, `math`, `math/big`,
`math/bits`, `regexp`, `slices`, `sort`, `strconv`, `strings`, `unicode`, `unicode/utf16`, `unicode/utf8`. Also no
goroutines, channels, printing or reading standard input, function literals in package variable initializers, or writes to
package variables. The lint is not a sandbox: it makes generated code pure only to the extent of those rules. The container
is the real boundary, and nondeterminism is checked by the second, reverse-order run, which is a weak sample for
map-order effects. Bodies stored with `POST /v1/store` keep the older, wider import rules.

### Timing and the queue

- A job makes up to 6 model calls (2 proposer, 4 writer), each stopped after 300 seconds. Typical calls take 20 to 250
  seconds on the shared model. The worst case is about 41 minutes of the 45 minute budget; waiting for the model slot or the
  build lock counts against the 45 minutes, and a job that passes the budget ends `failed` with class `canceled`.
- Generate jobs and translate builds share one queue of 4 held jobs and one worker. A burst of generates delays builds and
  the other way round. The model slot is shared with lookup verification too (see the note under `POST /v1/build`).
- Poll as described under `GET /v1/builds/{id}`: every 10 seconds, until `verified`, `unconfirmed` or `failed`, with a
  client-side cap of about 185 minutes.

## GET /v1/builds/{id}

`{id}` is the 32 lowercase hex characters returned by `POST /v1/build` or `POST /v1/generate`; anything else is 400, an unknown id 404.
It reports translate builds and generate jobs alike.

```json
{"id":"0123456789abcdef0123456789abcdef","key":"hmac/signature/validate@bc103e9a75b9","lang":"python","status":"running",
 "attempts":1,"error":null,"rendering":null,"created_at":"2026-10-25T18:30:00Z","finished_at":null,
 "kind":"translate","vectors_source":null,"vectors_proposed":null,"vectors_accepted":null,"correlation":null,
 "history":[{"attempt":1,"status":"candidate","duration_ms":81234}]}
```

```json
{"id":"0123456789abcdef0123456789abcdef","key":"hmac/signature/validate@bc103e9a75b9","lang":"python","status":"failed",
 "attempts":4,"error":{"class":"attempts_exhausted"},"rendering":null,"created_at":"2026-10-25T18:30:00Z","finished_at":"2026-10-25T18:41:12Z",
 "kind":"translate","vectors_source":null,"vectors_proposed":null,"vectors_accepted":null,"correlation":null,"history":[]}
```

A generate job that ended `unconfirmed` (no body is shown):

```json
{"id":"0123456789abcdef0123456789abcdef","key":"number/range/clamp@4dc240937753","lang":"go","status":"unconfirmed",
 "attempts":2,"error":null,"rendering":null,"created_at":"2026-10-25T18:30:00Z","finished_at":"2026-10-25T18:36:40Z",
 "kind":"generate","vectors_source":"model","vectors_proposed":7,"vectors_accepted":6,"correlation":"gm-42/leaf-7",
 "history":[{"attempt":1,"status":"candidate","duration_ms":81234},{"attempt":2,"status":"verified","duration_ms":5000}]}
```

- `status` is `queued`, `running`, `verified`, `unconfirmed` or `failed`. `unconfirmed` only occurs for generate jobs.
  `attempts` is the number of attempts recorded so far (0 to 4; for a generate job these are body-writing attempts,
  the proposer calls are not counted).
- `error` is `null` unless `status` is `failed`, then `{"class":"<class>"}` (a machine word, never free text).
- `rendering` is filled only for `verified` and `unconfirmed`, and only with the rendering THIS job produced, when it is
  the one lookups serve now (the same object as in `GET /v1/functions/{key}/{lang}`). An `unconfirmed` job shows `rendering: null`
  until its suite is confirmed; after the confirmation the status stays `unconfirmed` (terminal) and `rendering` is the
  served body. If a later store replaced the served body, or the suite was superseded, `rendering` is `null`.
- `kind` is `translate` or `generate`. For translate builds `vectors_source`, `vectors_proposed`, `vectors_accepted` and
  `correlation` are `null`.
- `vectors_source` is `caller` or `model` once the job has settled which suite it checks bodies against, else `null`.
  `vectors_proposed` and `vectors_accepted` are set only when the proposer ran: how many vectors the model proposed and
  how many Burrow kept after its own checks (at most 12 proposed; the job ends `no_vectors` unless at least 3 are accepted, at least one expecting an output, and at least one failure vector when the contract lists failures).
- `correlation` is the string sent with `POST /v1/generate`, or `null`.
- `history` is always an array (never `null`), one entry per recorded attempt in order: `attempt`, `status` and
  `duration_ms`. Attempt statuses: `verified`, `candidate`, `behavior_mismatch`, `compile_error`, `lint_error`, `timeout`,
  `sandbox_error`, `translator_error` (translate), `generator_error` (generate). No code, prompt or error text.
- `created_at` and `finished_at` are RFC 3339 in UTC; `finished_at` is `null` until the job ends.
- Error classes, translate: `attempts_exhausted` (four attempts, none verified), `contract` (the contract cannot be rendered in
  this language), `translator_transport`, `translator_parse`, `translator_timeout`, `translator_canceled`,
  `translator_too_large`, `translator_error` (two translator calls failed in a row), `suite_changed` (the stored
  vectors were replaced during the build), `canceled` (server shutdown or the 45 minute limit), `interrupted` (the
  server restarted or crashed while the build was queued or running), `upstream` (database, sandbox or model-slot
  failure), `internal`, `lock_timeout` (another build of the same function and language held the lock for 15
  minutes), `no_reference` (the Go rendering vanished), `invariant` (a verifier reported a success that does not hold).
- Error classes, generate: `no_vectors` (no vectors were supplied and the model proposed none Burrow could accept),
  `vectors_rejected` (the stored suite is not valid for the contract), `generation_exhausted` (four writing attempts, none
  verified), `nondeterministic` (a body passed every vector once and did not pass a second run in reverse order),
  `generator_transport`, `generator_parse`, `generator_timeout`, `generator_canceled`, `generator_too_large`,
  `generator_error` (two model calls in a row failed to produce usable code), `proposer_transport`, `proposer_parse`,
  `proposer_timeout`, `proposer_canceled`, `proposer_too_large`, `proposer_error` (both proposer calls failed),
  plus these shared with translate: `contract`, `suite_changed`, `canceled`, `interrupted`, `upstream`, `internal`,
  `lock_timeout`, `invariant`. A deadline (the 45 minute limit) is recorded as `canceled`.
- Polling: poll every 10 seconds until `status` is `verified`, `unconfirmed` or `failed`; those are the only terminal
  statuses. The 45 minute limit starts when the single worker picks the job up, not when it is queued. At most 4 jobs
  (builds and generates together) are held, so a job can wait behind 3 others for up to 3 x 45 = 135 minutes before it
  starts and then run for up to 45 more: 180 minutes from the request at the very worst. Set a client-side cap on
  polling of about 185 minutes (180 plus a few minutes of slack) and treat hitting it as an unknown outcome, not a
  failure; the row still ends in a terminal status (class `interrupted` after a restart). A `failed` job is a miss for that
  language; the caller may start a new one later, since a failed job leaves nothing served. Typical times are far
  shorter (see "Timing" under `POST /v1/generate`).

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
200 {"key":"hmac/signature/validate@bc103e9a75b9","vectors":[{"name":"rfc4231 case 1 valid","category":"happy","input":[...],"expect":{"output":[true]}}, ...],
     "source":"caller","confirmed":true,"suite_sha256":"<64 hex>"}
```

- `source` is `caller` or `model` (who wrote the suite). `confirmed` is `true` for every caller suite and for a model suite
  that was confirmed; `false` for a model suite nobody has confirmed. `suite_sha256` is the sha256 (64 lowercase hex) of the
  JSON encoding of the stored suite, taken from the database copy, so it does not depend on the key order or whitespace
  you sent. Pass it to `POST /v1/functions/{key}/vectors/confirm`. The digest is read before the suite, so a suite replaced
  in between gives a digest that the confirm refuses as stale.

400 for a malformed or ambiguous key, 404 for an unknown key or a function with no stored suite.

Recovering from a 409: fetch the stored suite here and resubmit your body against it. When a first store failed
(for example the vectors were wrong) and the function has no verified rendering, the operator can replace the
stored suite with `burrow vectors --replace <key> <vectors.json>`; that is refused once any language has a verified
rendering. This is best effort for GopherMind: an agent that gets a 409 should use the fetched suite, and fall back
to a new contract if the suite cannot test its body.

## POST /v1/functions/{key}/vectors/confirm

Confirms the model-written suite of a function so that its generated body can be served. Same `{key}` forms, URL
encoding and validation as `GET /v1/functions/{key}/vectors`, with `/vectors/confirm` as the suffix. Same bearer token as
every route: any token holder can confirm a suite, so confirming is the caller's responsibility.

Request, one required field: the `suite_sha256` of the suite you fetched with `GET /v1/functions/{key}/vectors`
(64 lowercase hex characters). The server confirms only if the stored suite still has that digest, so you cannot confirm a
suite you did not read.

```json
{"suite_sha256":"0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"}
```

Response 200:

```json
{"key":"number/range/clamp@4dc240937753","source":"model","confirmed":true,"served":true,"embedded":true}
```

- `source` is the suite's source, `confirmed` is `true` afterwards. Confirming an already confirmed suite, or a caller
  suite, changes nothing and answers 200 as well.
- `served` is `true` when a verified Go rendering is served after the confirmation (the model-written body that passed the
  suite, now returned by lookup and `GET /v1/functions/{key}/go`). `false` when no rendering exists yet (a job is still running).
- `embedded` is `true` when the function now has an embedding, so similarity lookups can find it. It is best effort:
  `false` with `served: true` means the embedder failed; `burrow embed --all` repairs it.
- 400: bad key, a missing or malformed `suite_sha256`, unknown field. 404: unknown key or no stored suite. 409 `conflict`:
  `stored vectors differ from suite_sha256; fetch them again` (the suite was replaced since you fetched it).
  Other statuses as in the error table. `POST` on any other `/v1/functions/...` path is 405 with `Allow: GET`.

## Trust model for generated code

In plain words. Burrow never serves code that was checked only by tests nobody trusts.

- Vectors you send are trusted. The suite stays write-once: a stored suite from a caller (`POST /v1/store`,
  `POST /v1/generate` or `burrow vectors`) is fixed, and a different one is 409.
- With no vectors anywhere, Burrow asks the model to propose a suite. That suite is `source: "model"`, low trust and
  unconfirmed. Caller and model vectors are never mixed in one suite.
- A body that passed only an unconfirmed model suite is stored but hidden. The job ends `unconfirmed`, a terminal status.
  Lookup does not return it (`rendering: null`, `awaiting_confirmation: true`), similarity search does not offer it, and
  `GET /v1/functions/{key}/go` is 404. No response carries its body, and a job status shows no `rendering` for it until
  the suite is confirmed.
- To get the body, read the suite (`GET /v1/functions/{key}/vectors` returns `source`, `confirmed` and `suite_sha256`), decide
  whether it is a fair test of the contract, and then do one of:
  1. Confirm it: `POST /v1/functions/{key}/vectors/confirm` with the digest. The body that passed it is served from then on.
  2. Send the identical suite through `POST /v1/store` or `POST /v1/generate`. That also confirms it, and the model-written
     v1 stays the served rendering (a store of your own body then returns `served: false` for it).
  3. Send a different suite. It supersedes the model suite: it becomes the caller's suite and every rendering of the function,
     in every language, is retired (status `retired`, not deleted). A store verifies your body against it; a generate starts
     a new job. This works only while the suite is unconfirmed and no job is active.
- A confirmed model suite is as fixed as a caller suite. After a confirmation the build job's status stays `unconfirmed`
  and its `rendering` becomes the served body.
- The operator can do the same from the box: `burrow vectors --show <key>` and `burrow vectors --confirm <key> <digest>`.
- For GopherMind: a lookup hit with `awaiting_confirmation: true` still counts as `lookup_missed` (origin `lookup_missed`);
  there is nothing to reuse yet. Do not wait on it silently: confirm, or supersede, or write the function yourself.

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
- `burrow generate <contract.json> [<vectors.json>]` runs the same job in the foreground with origin `cli` (timeout 45
  minutes) after the same validation as the HTTP route; nothing is written when it is invalid. It reads `BURROW_LLM_URL` and
  `BURROW_LLM_MODEL` like `burrow build`, shares no model slot with a running `burrow serve`, and does not embed (run
  `burrow embed --all`). Stdout is one line, stderr carries `vectors: proposed <n> accepted <m>` (only when the model proposed)
  and one `attempt <n>: <status>` line per attempt:
  `generated <key> go v<N> behavior <12 hex> attempts <n> vectors <caller|model>` (a body verified and served),
  `exists <key> go v<N>` (a rendering was already served), or
  `unconfirmed <key> go v<N> vectors model suite <64 hex>` (exit 3, stderr
  `confirm with: burrow vectors --confirm <key> <digest>`). A failure prints `burrow: generate failed: <class> after <n> attempts (build <id>)`
  and exits 1. SIGINT or SIGTERM cancels the job: `burrow: build canceled (build <id>)`, exit 130. A second active generate
  job for the function (for example one killed with SIGKILL) fails with a hint to run `burrow build --sweep`, which also
  fails stray `cli` generate rows.
- `burrow vectors --show <key>` prints the stored suite as JSON on stdout and `source <s> confirmed <bool> suite <64 hex>` on stderr.
  `burrow vectors --confirm <key> <64 hex digest>` confirms the model suite when the digest matches and prints
  `confirmed <key> suite <12 hex> served go v<N>` or `confirmed <key> suite <12 hex> not served`; a stale digest is
  `burrow: stored vectors differ from the given digest; run burrow vectors --show again`. Exit codes of the CLI: 0 success,
  1 failure, 3 generate ended `unconfirmed`, 130 canceled.
- A panic is logged with its request id, route and stack trace, never request data.
- Manual maintenance on the box (nothing schedules these; run them by hand or add a timer):
  `burrow prune [<key>] [--keep N]` deletes old candidate renderings, `burrow sweep-test-schemas` drops leftover
  `burrow_test_*` schemas, `burrow verdicts [--clear] [--verifier NAME]` lists or clears the cached verifier
  verdicts, `burrow vectors --replace <key> <vectors.json>` replaces a stored suite while the function has no verified
  rendering. A `nomatch` verdict stays cached until it is cleared or `llm.PromptVersion` changes (the cache key
  includes the prompt version), so a wrong `nomatch` needs `burrow verdicts --clear`.

## Go client

Import `github.com/TeamGopher/burrow/client`. It is a package of the main Burrow module, not a module of its own, and it
compiles only the standard library plus Burrow's `contract` and `vector` packages (a test keeps that import set
honest). The repository is private: set `GOPRIVATE=github.com/TeamGopher` and fetch over SSH, or use a `replace` to a local
checkout. Burrow has no tag yet, so pin a commit. The module requires Go 1.27 or later (`go 1.27` in `go.mod`).

```go
cl, err := client.NewFromTokenFile("http://127.0.0.1:8085", "/etc/burrow-token/token")
res, err := cl.Lookup(ctx, c, "go")
switch res.Origin() {
case client.OriginReused: // res.Rendering is a verified body; call it in res.Contract's input order
case client.OriginNotEligible:
case client.OriginLookupMissed: // start Generate for a pure contract
}
```

`NewFromTokenFile(baseURL, path, opts...)` reads the token with `ReadTokenFile`, which refuses a symlink, a file that
is not regular, a file readable or writable by others, and a token outside 32 to 4096 printable ASCII bytes.
`New(baseURL, token, opts...)` takes the token directly. Options: `WithHTTPClient`, `WithBackoff` (no arguments turns
retries off), `WithPolling(interval, limit)` for `Wait`.

| Method | Endpoint | Retried |
|---|---|---|
| `Health` | `GET /healthz` | yes |
| `Lookup(ctx, contract, lang)` | `POST /v1/lookup` | yes |
| `Store(ctx, StoreRequest)` | `POST /v1/store` | never |
| `GetFunction(ctx, key, lang)` | `GET /v1/functions/{key}/{lang}` | yes |
| `Vectors(ctx, key)` | `GET /v1/functions/{key}/vectors` | yes |
| `ConfirmVectors(ctx, key, suiteSHA256)` | `POST /v1/functions/{key}/vectors/confirm` | yes |
| `Build(ctx, key, lang)` | `POST /v1/build` | yes |
| `Generate(ctx, GenerateRequest)` | `POST /v1/generate` | yes |
| `BuildStatus(ctx, id)` | `GET /v1/builds/{id}` | yes |
| `Wait(ctx, id)` | polls `GET /v1/builds/{id}` | per poll |

Retries apply only where a repeat is safe (a repeat build or generate POST returns the existing job) and only on 429,
502 and transport errors, after 5 s, 15 s and 45 s, honoring `Retry-After` up to 60 s. `Store` is tried once because
a store can run a sandbox verification and its 502 can follow a partial write.

Timeouts are per attempt and are not retried: 7 minutes for `Lookup` and `Store`, 60 seconds for the other calls, 10
seconds for `Health`, each also bounded by the caller's context. With no context deadline the worst case for `Lookup`
is about 29 minutes (4 attempts of 7 minutes plus 65 s of waits). Pass a context with a deadline to bound a call
tighter.

`Wait` polls every 10 seconds for at most 185 minutes (180 plus a few minutes of slack, above the longest a generate job can queue and run). A job that ends
`failed` is a result, not an error: `Wait` returns the status with a nil error, so read `Status` and `Error.Class`.
`ErrWaitCapped` means the cap passed with the job still queued or running: the outcome is unknown, not failed, and
the job can still finish. `Wait` does not treat `unconfirmed` specially: read the suite with `Vectors`, decide, and
call `ConfirmVectors` with its `SuiteSHA256` (see "Trust model for generated code").

Errors. A non-2xx answer with a valid envelope is a `*client.Error` with `Code`, `Message` (token redacted),
`RequestID` (the id in the server log), `RetryAfter` (from a 429) and `StatusCode`. Match it with `errors.Is` against
the sentinels `ErrInvalidRequest`, `ErrUnauthorized`, `ErrNotFound`, `ErrConflict`, `ErrBusy`, `ErrInternal` and
`ErrUpstream`, or with `errors.As` for the fields. A response that does not match this document is a
`*client.ProtocolError` (also `errors.Is(err, client.ErrProtocol)`): wrong status or content type, oversize, not one
JSON value, an unknown or missing field, or a value that breaks a documented rule. Its `Reason` names a JSON path or a
rule and never repeats response bytes. A key, language or id that cannot be sent safely is a `*client.ArgumentError`
before any request is made.

Strict decoding and compatibility. Responses are decoded strictly, so a field the client does not know is a
`*ProtocolError`, not something silently ignored. The consequence: an additive server field needs a client update in
the same Burrow commit. Callers pin a Burrow commit and update it when Burrow tells them a wire change landed (Burrow
tells the GopherMind session about every wire change). The conformance suite below turns drift into a failing check.

Token rules. A plain `http://` base URL is accepted only for a loopback host (127.0.0.0/8, `::1` or the name
`localhost`, which the hosts file resolves); anything else needs `https://`. The client uses no proxy and follows no
redirects, so the bearer token only ever goes to the address you gave it. The token lives in a redacting type, is
absent from every error, `%v`, `%+v` and `%#v` output, and the package has no logger. Read it from a mode-600 file,
never from argv, and do not print it.

`LookupResult.Origin()` returns `reused`, `lookup_missed` or `not_eligible` by the mapping in "The `origin` mapping
for GopherMind": `not_eligible` wins, then an exact or similar hit with a rendering and no `awaiting_confirmation` is
`reused`, everything else (including a nil result) is `lookup_missed`. `built` is the caller's own value for a leaf it
wrote itself; `Origin()` never returns it. Whether a body Burrow generated counts as `built` or `reused` is the
caller's call.

Stored order, repeated. After a hit, call the rendering with the stored `res.Contract.Inputs` order and read its
results in the stored `res.Contract.Outputs` order, not the order you asked with.

### Conformance suite and `scripts/run-conformance.sh`

`go test github.com/TeamGopher/burrow/client/conformance` checks a live service against this document through the real
client. The service listens on loopback on its own host, so run it on the box (a laptop tunnel is not a supported
target). Variables, read once and never printed:

| Variable | Meaning |
|---|---|
| `BURROW_URL` | base URL, for example `http://127.0.0.1:8085`; unset: every test skips |
| `BURROW_TOKEN_FILE` | path of the mode-600 token file; unset: every test skips |
| `BURROW_CONFORMANCE_MUTATE` | `1`: also run the mutation checks |
| `BURROW_CONFORMANCE_QWEN` | `1`: also run the generate check; ignored unless `MUTATE` is `1` |
| `BURROW_CONFORMANCE_STATE` | path of the qwen failure marker |
| `BURROW_CONFORMANCE_QWEN_RETRY` | `1`: run the generate check although the marker exists |

- Default ("read-only"): no catalog content is written. The miss lookup makes one embedder call and no qwen call. The
  `ConfirmVectors` check on `hmac` is a no-op for the suite (a caller suite is already confirmed), but the server may
  write an embedding for it if `hmac` has none for the current model.
- `MUTATE`: also stores one throwaway function, `BurrowConformance.StoreProbe`, with the same contract, vectors and body
  every run, so a repeat run reuses it and adds nothing. 0 qwen calls.
- `QWEN` (needs `MUTATE`): also starts at most one generate job for `BurrowConformance.GenerateProbe`, worst case 4
  qwen calls, and none once the probe is served (a read-only GET of its key comes first). A run whose job ends `failed`
  writes the marker file; while it exists a qwen run refuses to POST, because the server starts a new job on every
  repeat POST after a failure. Read the marker, then delete it or set `BURROW_CONFORMANCE_QWEN_RETRY=1`. A verified
  job removes the marker.

Burrow has no delete route, so the two probe functions stay in the catalog once stored.

On the box, as `ubuntu`: `/srv/burrow/scripts/run-conformance.sh [--mutate] [--qwen]` builds the test binary from the
checkout at `/srv/burrow` in the pinned golang image, runs it as `gophermind` against `http://127.0.0.1:8085` with
`/etc/burrow-token/token`, and removes it on exit. It refuses to start a mutation or qwen run while the one-minute
load is above 1.5, and `--qwen` without `--mutate`. `/srv/burrow/scripts/run-conformance.sh --example
/absolute/path/contract.json` builds and runs `examples/goclient` once the same way, with `-no-generate`.
`examples/goclient/main.go` is a worked example: lookup, origin, and on a miss `Generate`, `Wait` and the
`unconfirmed` hand-off (exit 3, it never confirms a suite itself).
