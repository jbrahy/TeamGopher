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

## Type grammar

A contract type (an input, an output, and every type inside a vector value) is one of `string`, `int64`, `float64`,
`bool`, `bytes`, `list<T>`, `optional<T>`, `map<K,V>` (the grammar takes any scalar key `K`; only `string` keys are
supported downstream, so write `map<string,V>`) and `record{name:T,...}`. Keywords are
case-insensitive and whitespace between tokens is ignored; the canonical spelling (what the intent key hashes) has
neither: lowercase keywords, no spaces, record fields sorted by name.

`record{}` is the empty record: a record with no fields, canonical spelling `record{}` (so `record{ }` and `Record{}`
name the same type and the same key). Its one value is the JSON object `{}`. A vector value for it that is `null`, an
array, a scalar, or an object with any member is refused (`want object, got ...`, `unexpected field "x"`, `null for
non-optional record`); `optional<record{}>` also takes `null`, `list<record{}>` a list of `{}`, and `map<string,record{}>`
an object whose values are `{}`. A stored function whose output is `record{}` returns `{}` and nothing else, so its
vectors expect `{"output":[{}]}`; `examples/logline` is a worked example. The empty record is not any other type: a
request for `record{}` and a stored function with `record{a:int64}`, `map<string,string>` or `optional<record{}>` at that
position differ in signature. Generated Go spells it `struct{}`. No contract that parsed before this type was accepted
changes its key.

## Limits

- Request body: 4 MiB (4194304 bytes). A larger body is 413 with code `invalid_request`.
- A stored Go body must be shorter than 1 MiB (1048576 bytes).
- A type string in a contract is at most 1024 bytes and nests at most 32 levels (`list`, `optional`, `map`, `record`); a longer or deeper one is 400.
- Request JSON is strict: unknown fields, trailing data after the JSON object and a missing required field are 400.
- Vectors: at most 1000 entries on store and generate. A gate lookup takes at most 64 (see `POST /v1/lookup`
  "Request caps").
- Duplicate keys in a JSON object are accepted and the last one wins, on every route (Go's decoder). One exception:
  inside a gate lookup's `vectors`, a duplicate key is 400.
- `POST /v1/generate` adds: a contract of at most 16384 bytes (as re-encoded), input names and the verb matching
  `^[A-Za-z][A-Za-z0-9_]{0,63}$`, and `correlation` of 1 to 128 printable ASCII characters (see that section).
- At most 4 stores run at once. A fifth gets 429.
- At most 2 gate lookups (lookups with `vectors`) run at once. A third gets 429 `busy`, `too many gate lookups in
  flight, retry later`, with `Retry-After: 30`.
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
| 400 | `invalid_request` | bad JSON, unknown or missing field, invalid contract, vectors or body, malformed or ambiguous key, a body that fails to compile; generate: a contract with effects, an input name or other contract word that is not a plain identifier, a missing or non-`go` `lang`, an empty `vectors` array, a bad `correlation`; confirm: a missing or malformed `suite_sha256`; lookup: vectors over a cap or invalid, `burrow`/`pin` problems, a non-`go` `lang` with vectors (see `POST /v1/lookup` "Errors"); store and generate: a malformed `provenance` (`provenance.<field> is invalid`) | fix the request, do not retry as is |
| 401 | `unauthorized` | missing or wrong token | check the token file |
| 404 | `not_found` | unknown route, unknown key, unknown build id, or a known key with no verified Go rendering (key endpoint) or no stored suite (vectors endpoint) | treat as a miss |
| 405 | `invalid_request` | wrong method for a known path | fix the call |
| 409 | `conflict` | generate: `a generate job for this function is running; retry when it ends` (vectors that differ from the running job's, or a job that just ended), or `vectors differ from the stored suite`; confirm: `stored vectors differ from suite_sha256; fetch them again`; build: `function has no verified go rendering to translate from` (store the Go body first); store: the function already has a different vector suite, or the stored suite was replaced while the body was being verified (`stored vectors changed during verification; retry`; nothing was stored as verified, resend the same request) | vectors are write-once: fetch the stored suite with `GET /v1/functions/{key}/vectors` and resubmit your body against it; if the function has no verified rendering, ask the operator to replace the suite (`burrow vectors --replace`) |
| 413 | `invalid_request` | body over 4 MiB | send less |
| 415 | `invalid_request` | wrong content type | send `application/json` |
| 429 | `busy` | too many stores in flight (`too many stores in flight, retry later`) or too many builds or generate jobs queued (`too many builds queued, retry later`; builds and generates share one queue) or two gate lookups already running (`too many gate lookups in flight, retry later`); carries `Retry-After: 30` | retry after 30 seconds |
| 500 | `internal` | a bug (panic, or a matched function that vanished); message is generic; a gate lookup whose trail could not be stored (`the lookup trail could not be stored`) | report with the `X-Request-Id` |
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

One endpoint, two modes, chosen by the request:

- **Gate mode** (`vectors` present): the requester sends its own test vectors. Every candidate function (the exact
  intent key, up to 3 nominated by embedding, or one pinned bundle) is run in the sandbox against those vectors, and
  the answer is `hit` (with a bundle) or `miss` (with a reason). Every answer carries a lookup trail, which Burrow
  stores before it answers. This is the mode GopherMind uses for the 100 percent path.
- **Legacy mode** (`vectors` absent or `null`): the exact intent key only, as before Phase 4g. No embedder, no
  verifier, no sandbox run, never `similar`. A legacy hit was verified against the STORED suite, not against the
  caller's vectors, so it is not the 100 percent path.

### Request

<!-- wire: lookup_request.json -->
```json
{
  "contract": {"verb":"Count","object":"Text.Words","inputs":[{"name":"text","type":"string"}],"outputs":["int64"],"effects":[],"traits":[],"failures":[]},
  "lang": "go",
  "vectors": [{"name":"empty","category":"edge","input":[""],"expect":{"output":[0]}},{"input":["two words"],"expect":{"output":[2]}},{"input":[" "],"expect":{"output":[0]}}],
  "burrow": "text/words/count@d10b1d2a09aa586baa543c152689d330e9fa931de4f9d8c7ab61a3659e4c8f9f",
  "pin": "bv1-5e55c10daeb666dddf63445822238c688e8d3e8798b3ee75b617358fefea3ce7"
}
```

| field | required | meaning |
|---|---|---|
| `contract` | yes | a `burrow-contract/v1` object, parsed strictly (unknown fields are 400) |
| `lang` | no | default `"go"`. With `vectors` it must be `"go"` (anything else, `""` included, is 400 `vectors require lang "go"`). Without `vectors` any registered language, as before |
| `vectors` | no | absent or `null`: legacy mode. `[]` is 400. Otherwise 1 to 64 vectors (see below) |
| `burrow` | no | a bundle id, as returned in an earlier hit. Only together with `pin`, and only with `vectors` |
| `pin` | no | a bundle version, as returned in an earlier hit. Only together with `burrow`, and only with `vectors` |

There is no `key` field: Burrow derives the intent key from the contract, and any unknown field, `key` included, is
400.

Vectors use the stored suite shape, with inputs and expected outputs in the REQUESTER contract's order:

- `input`: an array with one JSON value per contract input.
- `expect`: exactly one of `output` (an array with one value per contract output) or `failure` (a name listed in the
  contract's `failures`).
- `name`: optional. When absent it defaults to `v<index>` (0-based). Given names must be unique, and a default never
  takes a name given explicitly: if vector 1 is named `v0`, the unnamed vector 0 becomes `v1` (the next free `v<n>`)
  and later defaults continue after it. Names never appear in the trail; a failing vector is reported by its index.
- `category`: optional. Default `failure` when `expect.failure` is set, else `happy`. When given it must be `happy`,
  `edge` or `failure`.
- Field names are exact and lowercase (`Input` is 400), and a duplicate key anywhere inside one vector is 400 (unlike
  the rest of the API, where the last duplicate wins).
- Values use the vector encoding of `POST /v1/store`: bytes as canonical padded standard base64, integers within plus
  or minus 2^53, no `-0` for `int64`, no `float64` that overflows.
- A contract with `failures` needs at least one failure vector (the suite rule of store).

`burrow` and `pin` come from an import (copied from an archived hit, never written by a model). `burrow` must match
`<intent path>@<64 lowercase hex>` and `pin` must match `bv1-<64 lowercase hex>`; anything else is 400.

### Request caps

Everything below is checked before any candidate is looked up or run; a violation is 400 `invalid_request` naming the
first problem, and no trail is stored.

- At most 64 vectors; at most 16384 bytes per vector (its JSON as sent); at most 262144 bytes (256 KiB) for the whole
  `vectors` value. The request body as a whole is still capped at 4 MiB (413 above that).
- Stored-size caps (a miss stores the contract and vectors as jsonb, so what the database would refuse is a 400 here,
  never a 500 after the run):
  - no string or object key anywhere in `vectors` may contain a NUL (`\u0000`), an unpaired UTF-16 surrogate escape
    (`"\ud800"`) or invalid UTF-8;
  - no number in `vectors` may be longer than 1024 characters when written in plain notation (`1e308` prints as 309
    digits and is accepted; `1e-16384` is refused; every `float64` and `int64` value fits);
  - the prepared vectors (defaults applied) must be at most 524288 bytes (512 KiB) as jsonb text;
  - the contract must be at most 16384 bytes as jsonb text, and its intent path (object and verb) at most 512 bytes;
  - the path of `burrow` must be at most 512 bytes.

### Response 200, gate mode, hit

<!-- wire: lookup_hit.json -->
```json
{
  "gate": "vectors",
  "result": "hit",
  "reason": null,
  "bundle": {
    "id": "text/words/count@d10b1d2a09aa586baa543c152689d330e9fa931de4f9d8c7ab61a3659e4c8f9f",
    "version": "bv1-5e55c10daeb666dddf63445822238c688e8d3e8798b3ee75b617358fefea3ce7",
    "root": {"key":"text/words/count@d10b1d2a09aa","contract":{"verb":"Count","object":"Text.Words","inputs":[{"name":"text","type":"string"}],"outputs":["int64"],"effects":[],"traits":[],"failures":[]},"lang":"go","rendering_version":1,"behavior_hash":"501553ae9e592e33ea72536ab25b2afe5e489be5e0d63b9090126ebabf30f62b","content_hash":"1e9cc2ba839ca1317c5cbc71ffda24f72049310293ff047dc81f1fa841a5e578"},
    "files": [{"path":"body.go","role":"root","content":"package main\n\nimport \"unicode\"\n\nfunc Run(in In) (Out, error) {\n\tvar n int64\n\tinWord := false\n\tfor _, r := range in.Text {\n\t\tif unicode.IsSpace(r) {\n\t\t\tinWord = false\n\t\t} else if !inWord {\n\t\t\tinWord = true\n\t\t\tn++\n\t\t}\n\t}\n\treturn Out{R0: n}, nil\n}\n"},{"path":"types.go","role":"glue","content":"package main\n\n// In holds the positional inputs of Run.\ntype In struct {\n\tText string \"json:\\\"text\\\"\"\n}\n\n// Out holds the positional outputs of Run. Output lists are never null: the\n// harness encodes nil slices as [], nil maps as {} and nil bytes as an empty\n// string at any depth; optional (pointer) outputs stay null when nil.\ntype Out struct {\n\tR0 int64\n}\n\n// Failure kinds declared by the contract.\nconst ()\n\ntype failure struct{ kind string }\n\nfunc (f *failure) Error() string { return f.kind }\n\n// Fail returns an error that the harness reports as a contract failure of the given kind.\nfunc Fail(kind string) error { return &failure{kind: kind} }\n"}],
    "helpers": [],
    "param_order": ["text"],
    "input_map": [0],
    "output_map": [0]
  },
  "trail": {
    "id": 4711,
    "request_id": "0123456789abcdef",
    "key": "text/words/count@d10b1d2a09aa",
    "key_hash": "d10b1d2a09aa586baa543c152689d330e9fa931de4f9d8c7ab61a3659e4c8f9f",
    "pinned": null,
    "embedding": "used",
    "candidates": [{"key":"text/words/count@d10b1d2a09aa","found_by":"exact","rank":0,"served":true,"type_gate":"pass","prefilter":"skipped","vector_gate":{"status":"pass","passed":3,"total":3,"first_failed":null,"error":null,"ms":412},"bundle_version":"bv1-5e55c10daeb666dddf63445822238c688e8d3e8798b3ee75b617358fefea3ce7","body_bytes":245}],
    "cross_check": null,
    "verdict": {"result":"hit","reason":null,"chosen":"text/words/count@d10b1d2a09aa","rule":"only_pass"},
    "ms": 1830
  },
  "outcome": "exact",
  "key": "text/words/count@d10b1d2a09aa",
  "contract": {"verb":"Count","object":"Text.Words","inputs":[{"name":"text","type":"string"}],"outputs":["int64"],"effects":[],"traits":[],"failures":[]},
  "rendering": {"lang":"go","version":1,"body":"package main\n\nimport \"unicode\"\n\nfunc Run(in In) (Out, error) {\n\tvar n int64\n\tinWord := false\n\tfor _, r := range in.Text {\n\t\tif unicode.IsSpace(r) {\n\t\t\tinWord = false\n\t\t} else if !inWord {\n\t\t\tinWord = true\n\t\t\tn++\n\t\t}\n\t}\n\treturn Out{R0: n}, nil\n}\n","behavior_hash":"501553ae9e592e33ea72536ab25b2afe5e489be5e0d63b9090126ebabf30f62b","content_hash":"1e9cc2ba839ca1317c5cbc71ffda24f72049310293ff047dc81f1fa841a5e578","verified_at":"2026-10-25T18:30:00Z"},
  "considered": ["text/words/count@d10b1d2a09aa"],
  "eligible": true,
  "awaiting_confirmation": false
}
```

The bundle:

- `bundle.id` is `<intent path>@<full 64 hex intent hash>` of the root function.
- `bundle.version` is `"bv1-"` followed by the lowercase hex sha256 of the UTF-8 text
  `"burrow-bundle/v1\nroot go <content_hash>\n"`, where `<content_hash>` is `bundle.root.content_hash` (the sha256 hex
  of the stored body). For a root with helpers (Phase 4h), one line `"helper <64 hex intent hash> <helper bundle
  version>\n"` follows for each DIRECT helper, sorted by intent hash (bytewise); a repeated hash is an error. A
  helper's own bundle version is computed the same way from its content hash and its own direct helpers, so the
  version is a Merkle chain over every body that runs. The line carries the helper's intent hash as well as its
  version so that two helpers that swap bodies cannot keep the root's version. With no helpers the text is exactly
  the one above, so every Phase 4g version stays valid in 4h. No column stores it; it is computed from the served
  rendering's content hash and its pins.
- `bundle.root` describes the stored function: its key, its STORED contract, `lang` (always `go`), the rendering
  version, the behavior hash and the content hash.
- `bundle.files` holds two files for the root (and two more for each helper, see "A hit with helpers"):
  `{"path":"body.go","role":"root"}`, the stored body verbatim
  (`package main`, declaring `Run(in In) (Out, error)`), and `{"path":"types.go","role":"glue"}`, the declarations the
  body needs (`In`, `Out`, `Fail`, the `Fail*` failure constants) generated from the STORED contract by the same
  generator the sandbox uses. The harness `main.go` and `go.mod` are not returned. The glue is derived from the root
  contract, so it does not change the bundle version; the client binds it instead (see "The glue rule").
- `bundle.helpers` is `[]` for a self-contained root, and the closure of its helpers otherwise.
- `bundle.param_order`, `bundle.input_map` and `bundle.output_map`: see "Calling a hit" below.

The legacy fields describe the winner: `key`, `contract` (the stored contract, the same as `bundle.root.contract`) and
`rendering` (the served Go rendering, whose `body` equals `files[0].content`). `outcome` is `exact` when the winner is
the exact-key candidate, or a pinned candidate with the requester's own key, else `similar`. `considered` lists every
candidate key in trail order. `eligible` is `true` for every answer except a `not_eligible` miss.
`awaiting_confirmation` keeps its meaning (the exact-key function's only body waits for a model suite to be
confirmed); it can be `true` on a gate hit (another function passed) and on a gate miss.

### A hit with helpers (bundles)

A stored function may import other stored functions (see "Helpers (bundles)" under `POST /v1/store`). A hit on such a
root, a bundle, returns the root's code together with the code of every function it needs. A hit without helpers is
byte-identical to the one above.

<!-- wire: hit_bundle.json -->
```json
{
  "gate": "vectors",
  "result": "hit",
  "reason": null,
  "bundle": {
    "id": "string/bundleroot/convert@318c73656a5b00baa575264b6b9e2278addc6b79cfe6baed8d974c31a8496691",
    "version": "bv1-1bf12b5fdb95b519b9df942fc2da07827933a302f8f7d44da6b465400ff01df1",
    "root": {"key":"string/bundleroot/convert@318c73656a5b","contract":{"verb":"Convert","object":"String.BundleRoot","inputs":[{"name":"text","type":"string"}],"outputs":["string"],"effects":[],"traits":[],"failures":[]},"lang":"go","rendering_version":1,"behavior_hash":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","content_hash":"a93553e7855f93ce7aa1f3acd2284b3267224bb0a71334baccd10a61068b0ace"},
    "files": [
      {"path":"body.go","role":"root","content":"package main\n\nimport one \"burrowfn/h/c5136173151ff95bfb5e559bbf292ab9bd725d071931011883828f9d60d1aee3\"\n\nfunc Run(in In) (Out, error) {\n\to, err := one.Run(one.In{Text: in.Text})\n\treturn Out{R0: o.R0}, err\n}\n"},
      {"path":"types.go","role":"glue","content":"package main\n\n// In holds the positional inputs of Run.\ntype In struct {\n\tText string \"json:\\\"text\\\"\"\n}\n\n// Out holds the positional outputs of Run. Output lists are never null: the\n// harness encodes nil slices as [], nil maps as {} and nil bytes as an empty\n// string at any depth; optional (pointer) outputs stay null when nil.\ntype Out struct {\n\tR0 string\n}\n\n// Failure kinds declared by the contract.\nconst ()\n\ntype failure struct{ kind string }\n\nfunc (f *failure) Error() string { return f.kind }\n\n// Fail returns an error that the harness reports as a contract failure of the given kind.\nfunc Fail(kind string) error { return &failure{kind: kind} }\n"},
      {"path":"h/c5136173151ff95bfb5e559bbf292ab9bd725d071931011883828f9d60d1aee3/body.go","role":"helper","content":"package helper\n\nfunc Run(in In) (Out, error) { return Out{R0: in.Text}, nil }\n// one\n"},
      {"path":"h/c5136173151ff95bfb5e559bbf292ab9bd725d071931011883828f9d60d1aee3/types.go","role":"helper_glue","content":"package helper\n\n// In holds the positional inputs of Run.\ntype In struct {\n\tText string \"json:\\\"text\\\"\"\n}\n\n// Out holds the positional outputs of Run. Output lists are never null: the\n// harness encodes nil slices as [], nil maps as {} and nil bytes as an empty\n// string at any depth; optional (pointer) outputs stay null when nil.\ntype Out struct {\n\tR0 string\n}\n\n// Failure kinds declared by the contract.\nconst ()\n\ntype failure struct{ kind string }\n\nfunc (f *failure) Error() string { return f.kind }\n\n// Fail returns an error that the harness reports as a contract failure of the given kind.\nfunc Fail(kind string) error { return &failure{kind: kind} }\n"},
      {"path":"h/16ed73ae2eaad4a248adb92e2380bd18c2546fefd7b0981798b443c5193b2862/body.go","role":"helper","content":"package helper\n\nfunc Run(in In) (Out, error) { return Out{R0: in.Text}, nil }\n// two\n"},
      {"path":"h/16ed73ae2eaad4a248adb92e2380bd18c2546fefd7b0981798b443c5193b2862/types.go","role":"helper_glue","content":"package helper\n\n// In holds the positional inputs of Run.\ntype In struct {\n\tText string \"json:\\\"text\\\"\"\n}\n\n// Out holds the positional outputs of Run. Output lists are never null: the\n// harness encodes nil slices as [], nil maps as {} and nil bytes as an empty\n// string at any depth; optional (pointer) outputs stay null when nil.\ntype Out struct {\n\tR0 string\n}\n\n// Failure kinds declared by the contract.\nconst ()\n\ntype failure struct{ kind string }\n\nfunc (f *failure) Error() string { return f.kind }\n\n// Fail returns an error that the harness reports as a contract failure of the given kind.\nfunc Fail(kind string) error { return &failure{kind: kind} }\n"}
    ],
    "helpers": [
      {"id":"string/bundleone/convert@c5136173151ff95bfb5e559bbf292ab9bd725d071931011883828f9d60d1aee3","version":"bv1-b378a6b3f090326e694be388eb5359e349b34b9e37b69e0d2fe585e5d8c5a4d7","key":"string/bundleone/convert@c5136173151f","contract":{"verb":"Convert","object":"String.BundleOne","inputs":[{"name":"text","type":"string"}],"outputs":["string"],"effects":[],"traits":[],"failures":[]},"lang":"go","rendering_version":1,"behavior_hash":"eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee","content_hash":"233b09da2fc581a5b92a6f9f2bfa2f8dbe18af49bc44749b65e6aaeee6b3f8cb","import_path":"burrowfn/h/c5136173151ff95bfb5e559bbf292ab9bd725d071931011883828f9d60d1aee3","direct":true,"requires":["string/bundletwo/convert@16ed73ae2eaad4a248adb92e2380bd18c2546fefd7b0981798b443c5193b2862"]},
      {"id":"string/bundletwo/convert@16ed73ae2eaad4a248adb92e2380bd18c2546fefd7b0981798b443c5193b2862","version":"bv1-a88cd214dd6190d073ac161bb957195292561e33a903d53da6ce2d5c791b5450","key":"string/bundletwo/convert@16ed73ae2eaa","contract":{"verb":"Convert","object":"String.BundleTwo","inputs":[{"name":"text","type":"string"}],"outputs":["string"],"effects":[],"traits":[],"failures":[]},"lang":"go","rendering_version":1,"behavior_hash":"eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee","content_hash":"30b2b35e0fdac91c5210b201a31ad785eedac44307dbdd95a1e61ec016fb5f01","import_path":"burrowfn/h/16ed73ae2eaad4a248adb92e2380bd18c2546fefd7b0981798b443c5193b2862","direct":false,"requires":[]}
    ],
    "param_order": ["text"],
    "input_map": [0],
    "output_map": [0]
  },
  "trail": {"id":4712,"request_id":"0123456789abcdef","key":"string/bundleroot/convert@318c73656a5b","key_hash":"318c73656a5b00baa575264b6b9e2278addc6b79cfe6baed8d974c31a8496691","pinned":null,"embedding":"used","candidates":[{"key":"string/bundleroot/convert@318c73656a5b","found_by":"exact","rank":0,"served":true,"type_gate":"pass","prefilter":"skipped","vector_gate":{"status":"pass","passed":1,"total":1,"first_failed":null,"error":null,"ms":3},"bundle_version":"bv1-1bf12b5fdb95b519b9df942fc2da07827933a302f8f7d44da6b465400ff01df1","body_bytes":372}],"cross_check":null,"verdict":{"result":"hit","reason":null,"chosen":"string/bundleroot/convert@318c73656a5b","rule":"only_pass"},"ms":9},
  "outcome": "exact",
  "key": "string/bundleroot/convert@318c73656a5b",
  "contract": {"verb":"Convert","object":"String.BundleRoot","inputs":[{"name":"text","type":"string"}],"outputs":["string"],"effects":[],"traits":[],"failures":[]},
  "rendering": {"lang":"go","version":1,"body":"package main\n\nimport one \"burrowfn/h/c5136173151ff95bfb5e559bbf292ab9bd725d071931011883828f9d60d1aee3\"\n\nfunc Run(in In) (Out, error) {\n\to, err := one.Run(one.In{Text: in.Text})\n\treturn Out{R0: o.R0}, err\n}\n","behavior_hash":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","content_hash":"a93553e7855f93ce7aa1f3acd2284b3267224bb0a71334baccd10a61068b0ace","verified_at":"2026-10-26T01:30:00Z","helpers":[{"burrow":"string/bundleone/convert@c5136173151ff95bfb5e559bbf292ab9bd725d071931011883828f9d60d1aee3","pin":"bv1-b378a6b3f090326e694be388eb5359e349b34b9e37b69e0d2fe585e5d8c5a4d7"}],"bundle_version":"bv1-1bf12b5fdb95b519b9df942fc2da07827933a302f8f7d44da6b465400ff01df1"},
  "considered": ["string/bundleroot/convert@318c73656a5b"],
  "eligible": true,
  "awaiting_confirmation": false
}
```

(The example is `server/testdata/gate_wire/hit_bundle.json`, the handler's own answer for a derived bundle; its
bodies are tiny stand-ins.)

`bundle.helpers` lists every function of the closure exactly once, sorted by `id`. An entry has these 11 fields:

| Field | Meaning |
|---|---|
| `id` | the helper's bundle id, `<intent path>@<64 hex intent hash>` |
| `version` | the helper's own bundle version; this is the pin a parent stores for it |
| `key` | the `path@12hex` key (the id's path and the first 12 hex of its hash) |
| `contract` | the helper's stored contract; its intent key is the id |
| `lang` | always `go` |
| `rendering_version` | the served rendering's version |
| `behavior_hash` | the served rendering's behavior hash |
| `content_hash` | sha256 of the helper's STORED body (`package main`) |
| `import_path` | `burrowfn/h/` and the id's 64 hex hash |
| `direct` | true when the root imports it itself |
| `requires` | the ids of the helpers this helper imports, sorted |

`bundle.files` is the root's two files first, unchanged, then for each helper in `helpers` order two files:
`h/<64 hex hash>/body.go` (role `helper`) and `h/<64 hex hash>/types.go` (role `helper_glue`). The rule for the
plain files is strict: exactly one `body.go` (role `root`) and one `types.go` (role `glue`) at the top, nothing else.

- The helper body file is the stored body with ONLY the package clause's name changed from `main` to `helper`. Its
  sha256 after putting `main` back is the entry's `content_hash`. The helper glue is `types.go` for the helper's
  stored contract, in `package helper`.
- The root imports a helper as `burrowfn/h/<hash>` with an explicit alias and calls its generated API:
  `alias.Run(alias.In{...})` returns `(alias.Out, error)`. A helper's failure is the helper package's own
  `*failure`, a different type from the root's, so a root translates it (`return Out{}, Fail(FailX)`).
- `bundle.version` is the Merkle version defined above: the root's version is `BundleVersionOf(root.content_hash,
  the (intent hash, version) pair of each entry with direct true)`, and every entry's `version` is the same over its
  `requires`. The `rendering` object of the answer describes the root: its `helpers` are the direct pins and its
  `bundle_version` equals `bundle.version`.
- Write the files as they are (the module is `burrowfn`, with the harness main you supply), or relocate them under
  your own module: the Go client's `Bundle.Relocate(importPrefix, rootPackage)` renames the root's package clause and
  rewrites every `burrowfn/h/<hash>` import to `importPrefix/h/<hash>`; write each file at its path under the
  directory whose import path is `importPrefix`.
- Limits: at most 8 direct helpers, 16 functions in the closure, 4 levels of helpers below the root and 2 MiB of
  bodies. A closure with any function that is not served (retired, a candidate, or under an unconfirmed model
  suite, or not the lowest verified version) makes the root unserved (`served: false` in the trail, nothing runs).
  A closure that fails an integrity check (a body that is not its content hash, a pin that is not the version of
  what it names, a cycle, a missing function) is catalog corruption: a 500 `internal`, never a hit and never a miss.
- A pinned lookup (`burrow` and `pin`) of a bundle root needs the pin to equal the root's bundle version, helpers
  included. The version of the root alone (the Phase 4g formula) does not resolve: `miss` `no_candidate`.
- The gate runs the whole bundle against the requester's vectors, and the cross-check runs whole bundles too. Helpers
  are not run on their own against the requester's vectors (they have other contracts); the requester's vectors judge
  the root's outputs, which is what the helpers contribute to. `body_bytes` and `smallest_bundle` count every body of
  the bundle.

#### The glue rule

The bundle version binds the stored bodies, not the generated glue (`types.go` and each `h/<hash>/types.go`), which is
derived from the stored contracts by `types.go.tmpl`. A client therefore rebuilds every glue file itself: the root
`types.go` from `bundle.root.contract` in `package main`, and each `h/<hash>/types.go` from that entry's `contract` in
`package helper`, with the same template and type mapping the server uses (stdlib `text/template` and `go/format`
only). The served file is passed through `go/format` and must equal the rebuilt file, so formatting alone may differ
(a gofmt change between Go versions cannot reject a valid hit) while any other change is a protocol error. This holds
for hits with and without helpers. The contracts are bound to their ids: the root contract's intent key must have the
path and hash of `bundle.id` (and a hash starting with the suffix of `bundle.root.key`), as each helper contract's
key must have the path and hash of its id; the top-level `contract` of the answer must equal the root contract.

What this does not bind, honestly: the intent key ignores input names, input order, output order and the case and
whitespace of failure names, the order of failure names and repeated failure names (the key lowercases, trims,
deduplicates and sorts them: `contract/canonical.go` `joinSet`), so two contracts that differ only there have one key.
The glue is bound to the contract only as strongly as the key binds it; those fields stay unbound (the order of the
`Fail*` constants with them, which is harmless in Go), and a server could serve a glue for a contract that differs from
the stored one only in them. Closing that needs a `bv2` that covers the glue (residual, open with John).

Template-sync hazard: the Go client's copy of the template and type mapping lives in `client/glue.go`, and
`TestGlueParityWithGocode` and `TestGlueParityEdgeContracts` compare it with `plugin/gocode`. Any change to
`plugin/gocode/templates/types.go.tmpl`, `GoType`, `Pascal` or `FailConst` changes the glue the server emits, so every
deployed client would refuse hits until it is updated. Such a change needs a version signal (a new rendering or
bundle version) and a client release before the server deploys it. Other clients must do the same rebuild.

### Calling a hit: the parameter mapping

The intent key ignores input names, input order and output order, so the stored function can take its parameters in
another order, with types in another order, than the requester asked for. Call it like this:

- Call the root with the stored parameter order, `bundle.param_order` (the stored contract's input names in stored
  order).
- `bundle.input_map[i]` is the index in the REQUESTER's `contract.inputs` of the value to pass as stored input `i`.
- `bundle.output_map[i]` is the index in the REQUESTER's `contract.outputs` that stored output `i` corresponds to.

Both maps are permutations. They are the exact mapping the vector gate used to run the requester's vectors against the
stored function, so a hit is proven under that mapping and no other. Do not map by name: names can differ, and the
mapping may have been found by position or by type.

How Burrow finds the mapping (a candidate with no unambiguous mapping fails the type gate with `params`): inputs by
name (case-insensitive) when the requester's and the stored name sets are equal; else by position when the types
match position by position; else by type when every input type is distinct. Outputs by position, else by distinct
type.

Failure names are compared lowercased and trimmed: the requester's failure-name set must equal the stored contract's
under that normalization, else the candidate fails the type gate with `failures`. A requester vector that expects
`{"failure":"Invalid_Input"}` is checked against the stored failure that normalizes to the same name.

### Response 200, gate mode, miss

<!-- wire: lookup_miss.json -->
```json
{
  "gate": "vectors",
  "result": "miss",
  "reason": "all_failed",
  "bundle": null,
  "trail": {
    "id": 4712,
    "request_id": "fedcba9876543210",
    "key": "text/words/count@d10b1d2a09aa",
    "key_hash": "d10b1d2a09aa586baa543c152689d330e9fa931de4f9d8c7ab61a3659e4c8f9f",
    "pinned": null,
    "embedding": "used",
    "candidates": [{"key":"text/words/count@d10b1d2a09aa","found_by":"exact","rank":0,"served":true,"type_gate":"pass","prefilter":"skipped","vector_gate":{"status":"fail","passed":2,"total":3,"first_failed":1,"error":null,"ms":398},"bundle_version":null,"body_bytes":null},{"key":"string/whitespace/trim@58ab01cd9e22","found_by":"embedding","rank":1,"served":true,"type_gate":"signature","prefilter":"skipped","vector_gate":{"status":"skipped","passed":0,"total":0,"first_failed":null,"error":null,"ms":0},"bundle_version":null,"body_bytes":null}],
    "cross_check": null,
    "verdict": {"result":"miss","reason":"all_failed","chosen":null,"rule":null},
    "ms": 905
  },
  "outcome": "none",
  "key": null,
  "contract": null,
  "rendering": null,
  "considered": ["text/words/count@d10b1d2a09aa","string/whitespace/trim@58ab01cd9e22"],
  "eligible": true,
  "awaiting_confirmation": false
}
```

`reason` is exactly one of:

| reason | when |
|---|---|
| `not_eligible` | the requester's contract has a non-empty `effects` list; nothing is looked up or run (`eligible` false, a trail with no candidates) |
| `no_candidate` | no candidate reached the vector gate: none found, none served, every one failed the type gate (or was removed by the pre-filter), or the pinned bundle does not resolve to the currently served rendering |
| `all_failed` | at least one candidate reached the vector gate and none passed every vector (a run that timed out or could not run counts as not passed) |
| `ambiguous` | two or more candidates passed and the cross-check found a disagreement or could not complete, or one candidate passed while another could not be decided (its vector gate run timed out, hit the budget or failed in the sandbox) |

### How a gate lookup decides

1. **Candidates.** With `burrow`/`pin`: only the pinned candidate, and only when `pin` equals the bundle version of the
   function's currently served Go rendering (a superseded, retired or unconfirmed version is `no_candidate`, with
   `pinned.resolved` false). Otherwise the exact intent key (if stored), then the embedding's nearest functions with a
   served Go rendering, the exact key removed, at most 3 kept: at most 4 candidates. One exception: a contract with
   NO OBSERVABLE RESULT (at least one output, every output type has exactly one value, that is `record{}` alone or
   only as fields of records, and no declared failure) takes only the exact key, never an embedding nominee. Every
   function with that signature passes every vector of such a contract, so the vectors cannot tell two functions apart
   and a nominee could be a false accept. A miss is `no_candidate`, the trail has `embedding: "skipped"` and
   `note: "unobservable_output: only the exact key is considered"`. A pinned request is an explicit choice and is not
   limited to the exact key: the pin is considered (a pin to a same-signature function of another intent can be a hit,
   with outcome `similar`), and its trail has `note: "unobservable_output: a pin is an explicit choice and is not limited
   to the exact key"`. The operator-only paths (`burrow find`, `burrow seed --eval`, `Service.Lookup` with the model
   verifier) do not apply the rule; they are not on the HTTP API. Any observable output (a second output, a declared failure, `optional<record{}>`, `list<record{}>`,
   `map<string,record{}>`) keeps the normal path.
2. **Served gate.** A candidate with no served Go rendering (an unconfirmed model suite, only candidate or retired
   renderings) is listed with `served` false and goes no further. Requester vectors never unlock an unserved function.
3. **Type gate.** Stored effects must be empty, the sorted input and output types must equal the requester's, the
   failure-name sets must be equal, and a parameter mapping must exist (see above).
4. **Pre-filter** (embedding candidates only, OFF on the service): a model check that can only remove a candidate,
   never accept one. It is enabled only by `burrow lookup --prefilter` on the box.
5. **Vector gate.** The requester's vectors are mapped into the candidate's stored order and run in the sandbox in one
   harness run per candidate (expectations never reach the sandbox). Every vector must pass.
6. **Cross-check.** When two or more candidates pass, each runs once on the same 200 inputs generated from the
   requester's input types (generator `gen/v1`, seed derived from the requester's key hash, recorded in the trail),
   and their outputs are compared per input in the requester's output order. Any disagreement, or any error result,
   is `ambiguous`.
7. **Decision.** One pass and nothing undecided: hit (`only_pass`). Several passes that agree: the exact-key candidate
   if it is among them (`exact_preferred`), else the smallest bundle (`smallest_bundle`: fewest body bytes, then key,
   then rendering version). The exact-key preference differs from shared spec 6.2 step 5, which says smallest bundle:
   if the cross-check missed a real difference, the exact key is the function the requester's contract named, so the
   preference can only remove false accepts.
8. **Trail.** The answer is stored as a trail row before it is returned; if that write fails the answer is 500 and is
   never returned without its record.

**The guarantee and its limit.** No path returns a body that did not pass the requester's vectors, and two passing
candidates that disagree on the cross-check are never resolved by picking one. The guarantee holds over the
candidates the gate is shown: the exact key plus at most 3 embedding nominees. Nominees with the requester's verb and
object (compared canonically, as in the key path) are ranked before every other function, then the rest by
embedding distance, so unrelated functions with the requester's signature cannot crowd the true near-twin out of
those 3 slots (with an adversarial order behind that rule the adversarial catalog shows no false accepts locally;
with the real embedder it is measured on the box). Three or more other functions with the requester's own verb and
object, nearer than the twin, can still crowd it out; then a function the requester's vectors do not rule out can
be returned without the cross-check ever seeing the twin. Strong requester vectors are the defense: a vector that
tells the twins apart turns a wrong hit into a miss.

### The trail

Returned in `trail` in gate mode (it is `null` in legacy mode) and stored in `lookup_trails.trail`; at most 64 KiB.
The hit and miss examples above show trails. A miss with a cross-check:

<!-- wire: trail_cross_check.json -->
```json
{
  "id": 4713,
  "request_id": "0123456789abcdef",
  "key": "text/words/count@d10b1d2a09aa",
  "key_hash": "d10b1d2a09aa586baa543c152689d330e9fa931de4f9d8c7ab61a3659e4c8f9f",
  "pinned": null,
  "embedding": "used",
  "candidates": [
    {"key":"text/words/count@d10b1d2a09aa","found_by":"exact","rank":0,"served":true,"type_gate":"pass","prefilter":"skipped","vector_gate":{"status":"pass","passed":3,"total":3,"first_failed":null,"error":null,"ms":412},"bundle_version":"bv1-5e55c10daeb666dddf63445822238c688e8d3e8798b3ee75b617358fefea3ce7","body_bytes":245},
    {"key":"string/whitespace/trim@58ab01cd9e22","found_by":"embedding","rank":1,"served":true,"type_gate":"pass","prefilter":"skipped","vector_gate":{"status":"pass","passed":3,"total":3,"first_failed":null,"error":null,"ms":412},"bundle_version":"bv1-000000000000000000000000000000000000000000000000000000000000beef","body_bytes":301}
  ],
  "cross_check": {"generator":"gen/v1","seed":"0123456789abcdef","inputs":200,"candidates":["text/words/count@d10b1d2a09aa","string/whitespace/trim@58ab01cd9e22"],"status":"disagree","first_disagreement":17,"error":null},
  "verdict": {"result":"miss","reason":"ambiguous","chosen":null,"rule":null},
  "ms": 2210
}
```

A pinned lookup whose pin does not resolve:

<!-- wire: trail_pinned.json -->
```json
{
  "id": 4714,
  "request_id": "0123456789abcdef",
  "key": "text/words/count@d10b1d2a09aa",
  "key_hash": "d10b1d2a09aa586baa543c152689d330e9fa931de4f9d8c7ab61a3659e4c8f9f",
  "pinned": {"id":"text/words/count@d10b1d2a09aa586baa543c152689d330e9fa931de4f9d8c7ab61a3659e4c8f9f","version":"bv1-5e55c10daeb666dddf63445822238c688e8d3e8798b3ee75b617358fefea3ce8","resolved":false},
  "embedding": "skipped",
  "candidates": [],
  "cross_check": null,
  "verdict": {"result":"miss","reason":"no_candidate","chosen":null,"rule":null},
  "ms": 3
}
```

- `id` is the stored row id; `request_id` equals the response's `X-Request-Id`. `key` and `key_hash` are the
  REQUESTER's intent key.
- `pinned`: `null`, or `{"id","version","resolved"}` with `resolved` true when the pin named the served rendering.
- `note`: present on ANY lookup whose request contract is unobservable (a miss with nothing stored included), pinned or
  not: `unobservable_output: ...` (see "How a gate lookup decides"); absent otherwise. A client older than this field,
  which decodes strictly, refuses the trail of such a lookup.
- `embedding`: `used`, `skipped` (pinned, `not_eligible` and unobservable-contract lookups) or `unavailable` (no embedder configured, CLI or
  test only; production always has one, and an embedder failure is a 502, never a partial candidate set).
- Per candidate: `found_by` is `exact`, `embedding` or `pinned`; `rank` is 0 for exact and pinned, 1 to 3 for
  embedding. `served` is false when the function has no served Go rendering; every later field is then `skipped`.
  `type_gate` is `pass`, `effects` (stored effects not empty), `signature` (sorted input or output types differ),
  `failures` (failure-name sets differ), `params` (no unambiguous parameter mapping) or `skipped`. `prefilter` is
  `skipped`, `pass`, `reject` (removed before the vector gate) or `error` (the model failed; the candidate proceeds).
- `vector_gate.status` is `pass`, `fail`, `error` or `skipped`. `passed` and `total` count the requester's vectors.
  `first_failed` is the 0-based index of the first failing REQUESTER vector (the only per-vector detail returned).
  `error` is `null` or one of `timeout`, `sandbox`, `compile`, `harness`, `budget`. A lint or generate failure of
  the stored body (`compile`, found before any run) counts as failed for the reason; a compile failure reported by the
  sandbox (also `compile`) and the other errors leave the candidate undecided. `ms` is the candidate's wall time.
- `bundle_version` and `body_bytes` are set only for candidates that passed the vector gate.
- `cross_check` is `null` unless two or more candidates passed (and none was undecided); else `generator` (`gen/v1`),
  `seed` (16 hex), `inputs` (200), `candidates` (the passing keys), `status` (`agree`, `disagree` or `error`),
  `first_disagreement` (input index or `null`) and `error` (`null`, `timeout`, `sandbox`, `harness` or `budget`).
- `verdict`: `result`, `reason` (`null` for a hit), `chosen` (the winner's key or `null`) and `rule` (`only_pass`,
  `exact_preferred` or `smallest_bundle` for a hit, `null` for a miss).
- `ms` is the lookup's total time.
- The trail never contains an input, output or expected value, or a body. Apart from the requester's key it holds
  keys, statuses, counts, indexes, hashes, the seed and timings.

What is stored: every gate answer becomes one `lookup_trails` row. A miss also keeps the requester's contract and
prepared vectors (the miss log, view `miss_log`); a hit keeps neither. Two cases store nothing: a request refused with
400 (it is not a lookup) and a request cancelled while the engine runs (the client went away; no answer, no trail).
Retention is manual: `burrow prune --trails --older-than <days>` (30 days minimum, see `docs/deploy.md`).

### Response 200, legacy mode (no `vectors`)

<!-- wire: lookup_legacy.json -->
```json
{
  "gate": "legacy",
  "result": null,
  "reason": null,
  "bundle": null,
  "trail": null,
  "outcome": "exact",
  "key": "text/words/count@d10b1d2a09aa",
  "contract": {"verb":"Count","object":"Text.Words","inputs":[{"name":"text","type":"string"}],"outputs":["int64"],"effects":[],"traits":[],"failures":[]},
  "rendering": {"lang":"go","version":1,"body":"package main\n\nimport \"unicode\"\n\nfunc Run(in In) (Out, error) {\n\tvar n int64\n\tinWord := false\n\tfor _, r := range in.Text {\n\t\tif unicode.IsSpace(r) {\n\t\t\tinWord = false\n\t\t} else if !inWord {\n\t\t\tinWord = true\n\t\t\tn++\n\t\t}\n\t}\n\treturn Out{R0: n}, nil\n}\n","behavior_hash":"501553ae9e592e33ea72536ab25b2afe5e489be5e0d63b9090126ebabf30f62b","content_hash":"1e9cc2ba839ca1317c5cbc71ffda24f72049310293ff047dc81f1fa841a5e578","verified_at":"2026-10-25T18:30:00Z"},
  "considered": [],
  "eligible": true,
  "awaiting_confirmation": false
}
```

The fields before Phase 4g, unchanged, plus `"gate":"legacy"` and `result`, `reason`, `bundle` and `trail` set to
`null`. A miss:

```json
{"gate":"legacy","result":null,"reason":null,"bundle":null,"trail":null,"outcome":"none","key":null,"contract":null,"rendering":null,"considered":[],"eligible":true,"awaiting_confirmation":false}
```

- `outcome` is `exact` (the same intent key is stored) or `none`. The legacy mode never runs the embedder or the
  verifier, so it never answers `similar`, and `considered` is always `[]`.
- `rendering` is the served rendering in `lang` (default `"go"`; an empty string or an unregistered language is 400,
  `unknown language "<lang>"`). It is `null` when the function is known but has no verified rendering in that
  language. Treat that as a miss.
- `awaiting_confirmation` is always present. It is `true` only for a hit in `go` with `rendering: null` when a body
  that Burrow generated exists but its model-written test vectors are not confirmed yet (see "Trust model for
  generated code"). Such a body is never returned. `false` in every other case.
- `verified_at` is RFC 3339 in UTC with `Z`.
- `eligible` is `false` when the queried or the stored contract has a non-empty `effects` list. It is informational:
  legacy lookups are never blocked.
- A non-Go rendering is never needed for a pure Go leaf: eligibility (`eligible`, `origin`) depends on the contract's
  effects only, and a Go rendering alone is enough to reuse. Ask for another language only when the caller needs it,
  and start `POST /v1/build` when `rendering` is `null` for it.
- Candidates (renderings whose vectors failed) are never returned.
- `rendering` is the served rendering: the FIRST verified body for the function and language. A later passing body
  that differs is stored as verified but not served until a promotion step exists (Phase 6).

### Use the stored contract's parameter order

The intent key ignores both the order of `inputs` and the order of `outputs` (`Canonical()` sorts them). After a
legacy hit, call the rendering with the stored `contract.inputs` order and read results in the stored
`contract.outputs` order, which can differ from the order you asked with. After a gate hit, use `bundle.param_order`,
`bundle.input_map` and `bundle.output_map` (see "Calling a hit").

### Errors

Envelope and status codes as in the error table. For lookups:

- 400 `invalid_request`: vectors that fail validation (the message names the first problem, for example
  `vectors has 65 vectors, the limit is 64`), any request cap above, `vectors: []`, `burrow` without `pin` or the
  reverse (`burrow and pin must be given together`), `burrow`/`pin` without `vectors` (`burrow and pin require
  vectors`), a malformed bundle id or version, `lang` other than `go` with vectors, an invalid contract.
- 413: a request body over 4 MiB.
- 429 `busy`, `too many gate lookups in flight, retry later`, with `Retry-After: 30`: two gate lookups are already
  running. Keep at most 2 gate lookups in flight and back off by `Retry-After`. Legacy lookups are not limited this
  way.
- 500 `internal`, `internal error`: a served rendering or a stored closure fails an integrity check (a body that is
  not its content hash, a helper edge that does not match its rendering, a missing helper function). It is never a
  hit and never a quiet miss. Phase 4g answered a served body whose sha256 was not its content hash with 502
  `upstream`; Phase 4h answers 500 `internal`, as for every corrupt rendering.
- 500 `internal`, `the lookup trail could not be stored`: the answer is never returned without its record. A 500
  `internal error` can also follow a hit whose bundle files could not be built after the trail was stored; that trail
  then says `hit` for an answer the caller never got (near-unreachable: the same body was linted and generated from
  the same contract moments before).
- 502 `upstream`: the embedder failed (no partial candidate set is ever judged), a database failure, the handler's
  6 minute limit, or the engine built a trail over 64 KiB (after
  the request caps only catalog keys longer than a request may carry can cause that, so it is catalog state, not a bad
  request).

### Timing and concurrency (gate mode)

- At most 2 gate lookups run at once; a third is 429 at once. Gate lookups do not go through the build queue.
- Each sandbox run has a 30 s limit. All sandbox work of one lookup, including waits for the host-wide sandbox lock
  (shared with stores and builds), shares a 200 s budget; a candidate that runs out of budget is undecided
  (`budget`). At most 8 sandbox runs per lookup (4 vector gate runs plus 4 cross-check runs).
- The embedder call (one call, cut off after 30 s by the embedder client) comes before the budget. The pre-filter is off on the service; on the CLI
  (`--prefilter`) its model calls also run outside the budget.
- Worst case stays inside the 6 minute handler limit. A typical warm lookup takes a few seconds (a warm Go compile and
  run in the sandbox is about 0.3 s; a cold one about 18 s). Give gate lookups a client timeout of at least 6 minutes.

### The `origin` mapping for GopherMind

| Answer | origin |
|---|---|
| gate `hit` (even with `awaiting_confirmation: true`: the exact-key function waits for a model suite while another function passed the requester's vectors) | `reused` |
| gate `miss` with reason `not_eligible` | `not_eligible` |
| any other gate `miss` (`no_candidate`, `all_failed`, `ambiguous`) | `lookup_missed` |
| legacy: the contract has a non-empty `effects` list (`eligible: false`) | `not_eligible` |
| legacy: `exact` with a rendering and `awaiting_confirmation: false` | `reused` |
| legacy: `none`, or a hit with `rendering: null` (including `awaiting_confirmation: true`) | `lookup_missed` |

Legacy answers are not the 100 percent path: a legacy hit was verified against the stored suite, not against the
caller's vectors. For an eligible leaf with vectors, use the gate mode.

## POST /v1/store

Request: the contract, a positional vector suite and the body as one JSON string. An optional `"lang"` names the body's language (default `"go"`; empty or unregistered is 400).
An optional `"provenance"` names who stored it (see "Provenance" below).

```json
{"contract":{"verb":"Verify","object":"HMAC.Signature","inputs":[{"name":"key","type":"bytes"},{"name":"message","type":"bytes"},{"name":"signature","type":"bytes"}],"outputs":["bool"],"effects":[],"traits":["constant time","sha256"],"failures":["invalid_input"]},
 "vectors":[{"name":"rfc4231 case 1 valid","category":"happy","input":["CwsLCwsLCwsLCwsLCwsLCwsLCws=","SGkgVGhlcmU=","sDRMYdjbOFNcqK/OrwvxK4gdwgDJgz2nJuk3bC4yz/c="],"expect":{"output":[true]}}],
 "body":"package main\n\nfunc Run(in In) (Out, error) {\n\t...\n}\n",
 "provenance":{"project":"news-site","run_id":"20261025T1830Z-7","leaf_id":"l12"}}
```

Response 200 (verified):

```json
{"key":"hmac/signature/validate@bc103e9a75b9","created":true,"status":"verified","version":1,"behavior":"0123456789ab","embedded":true,"reused":false,"served":true,"failures":[],
 "provenance":{"project":"news-site","run_id":"20261025T1830Z-7","leaf_id":"l12"}}
```

A body that fails some vectors is a normal 200 with `status` `candidate` and up to 10 failures (texts capped at 200
bytes). It is stored as a candidate and never returned by lookup. It is embedded only when the function already has a
verified rendering:

```json
{"key":"hmac/signature/validate@bc103e9a75b9","created":false,"status":"candidate","version":2,"behavior":"","embedded":false,"reused":false,"served":false,
 "failures":[{"vector":"rfc4231 case 1 valid","expected":"true","actual":"false"}],"provenance":null}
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

Errors: 400 for an invalid contract, vectors, body (including a compile failure) or provenance, 409 when vectors differ from the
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

### Helpers (bundles)

A Go body may import other stored Burrow functions, each pinned by bundle version. The request gains an optional
`helpers` array (absent, `null` and `[]` mean none, exactly as before Phase 4h):

```json
{"contract":{"verb":"Convert","object":"String.ScreamingSnakeCase","inputs":[{"name":"text","type":"string"}],"outputs":["string"],"effects":[],"traits":["upper case of the snake case form of the text"],"failures":[]},
 "vectors":[{"name":"two words","category":"happy","input":["Hello World"],"expect":{"output":["HELLO_WORLD"]}}],
 "body":"package main\n\nimport (\n\t\"strings\"\n\n\tsnake \"burrowfn/h/<64 hex>\"\n)\n\nfunc Run(in In) (Out, error) {\n\to, err := snake.Run(snake.In{Text: in.Text})\n\tif err != nil {\n\t\treturn Out{}, err\n\t}\n\treturn Out{R0: strings.ToUpper(o.R0)}, nil\n}\n",
 "helpers":[{"burrow":"string/snakecase/convert@<64 hex>","pin":"bv1-<64 hex>"}]}
```

(This request is checked by hand, not by `TestWireExamplesDecode`; the placeholders stand for real hashes.)

- `helpers`: 1 to 8 objects with exactly `burrow` (a bundle id) and `pin` (a bundle version); unknown fields are
  rejected, names are exact and each appears once. A bundle id may appear once, and no function may appear under two
  ids. `lang` must be `go` (absent or `"go"`).
- Import convention: the body imports each helper as `burrowfn/h/<64 lowercase hex>`, the helper's intent hash (the
  hash in its bundle id), with an explicit alias that is a Go identifier. The alias may not be `_` or `.`, may not be
  `In`, `Out`, `Run`, `failure`, `main`, `helper`, `Fail...` or `harness...` or a Go predeclared name, and must be
  unique. A hash may be imported once. The set of imported hashes must EQUAL the set declared in `helpers`. Any other
  import under `burrowfn` is refused. The root calls `alias.Run(alias.In{...})` and gets `(alias.Out, error)`.
- A store with no `helpers` parses every Go body: any `burrowfn` import, however its path is spelled (an escape such
  as `"\x62urrowfn/..."` included), is 400 before anything is written. A body that does not parse takes the
  Phase 4g path unchanged.
- Order of the checks, all before the contract and vectors are written (a refused store writes nothing): `lang`; at
  most 8 entries; each id and pin well formed and each intent hash once; a function is not its own helper; the
  imports equal the declared set. Then, against the catalog, taking the direct helpers in hash order: the helper has a
  served Go rendering (else 409); the id is the one its stored contract has (a mismatch of the id's path or hash
  with the stored function answers 400 `helpers[i].burrow is malformed`); the helper's closure is read and merged with
  the others, one rendering version per function (else 400 `helper version conflict`). After all helpers are read:
  the root is not in the closure (400 `helper cycle`); every function of the closure is served (else 409); each
  helper's stored closure passes its integrity checks (else 500) and its computed bundle version equals the pin (else
  409, the stale pin); the whole closure keeps the caps, 16 functions, depth 4 and 2 MiB of bodies (400); and no live
  rendering makes the root reachable from its helpers (400 `helper cycle`). Only then are the contract and vectors saved, the reuse check made (a reuse needs the same body
  AND the same pin set) and the composed bundle compiled and run against the stored vectors, as for any store. A
  compile failure of the composed bundle keeps the Phase 4g behavior: the contract and vectors are stored and the body
  is 400. The write of the rendering re-checks the pins and the function-level cycle rule inside its transaction, under
  a global lock for stores with helpers, so two concurrent stores cannot close a cycle.
- Pins are frozen. A pin must equal the bundle version of the helper's CURRENTLY SERVED Go rendering. Once stored, a
  root rendering's pins never change, and a newer helper never moves an existing root; it takes a new root
  rendering (promotion of a newer helper is Phase 6). A pinned rendering can be neither retired nor pruned.
- Response: the Phase 4g fields, and, only when helpers were declared, `"helpers":[{"burrow":"...","pin":"..."}]`
  (the declared pins, sorted by bundle id) and `"bundle_version":"bv1-<64 hex>"` (the stored rendering's bundle
  version, also for a candidate), added at the end.
- Errors:

| Status | Message (examples) | When |
|---|---|---|
| 400 `invalid_request` | `helpers[1].burrow is malformed`; `helpers[0].pin is malformed`; `helpers has more than 8 entries`; `helpers[1] is repeated`; `helpers require lang "go"` | request-intrinsic |
| 400 | `body imports helper <12 hex> that is not declared in helpers`; `helpers[0] (<12 hex>) is declared but not imported`; `helper import must have an alias`; `helper alias In is reserved`; `import burrowfn/x is not allowed` | the import lint, before any write |
| 400 | `a function cannot be its own helper`; `helper cycle: the root function is reachable from its helpers`; `helper version conflict: <12 hex> is pinned at two versions`; `bundle too deep (max 4)`; `bundle has more than 16 helper functions`; `bundle bodies over 2 MiB` | structural, before any write |
| 409 `conflict` | `helper <12 hex> is not the served version; look it up again` | a pin is not the helper's currently served bundle version, or the helper has no served rendering |
| 409 | `a helper changed during verification; retry` | the helper stopped being the served rendering between the check and the write; nothing was stored as verified |
| 409 | `a rendering of this function is pinned as a helper; its vectors cannot change while a live bundle pins it` | a store that would supersede the suite of a function whose rendering a live bundle pins |
| 500 `internal` | `internal error` | a stored closure fails an integrity check |

### Provenance

`POST /v1/store` and `POST /v1/generate` accept an optional `"provenance"` object naming who stored the function:

<!-- wire: provenance.json -->
```json
{"project":"news-site","run_id":"20261025T1830Z-7","leaf_id":"l12"}
```

- All three fields are required when the object is present; absent or `null` means none. Unknown fields inside it are
  400.
- `project` and `leaf_id` match `^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`; `run_id` matches `^[A-Za-z0-9][A-Za-z0-9._:-]{0,63}$`
  (no `@`, so `<project>@<runid>` stays parseable). A violation is 400 `provenance.<field> is invalid`, checked before
  anything is written.
- Provenance never changes acceptance: a store is accepted or refused exactly as without it.
- The store response echoes the object (`null` when none was sent). It is recorded for the resulting rendering
  version, whether verified, reused or candidate (a reused body adds a record to the existing version; the same
  three values for the same version are recorded once).
- `GET /v1/functions/{key}/{lang}` returns the newest 20 records of the served rendering in `provenance`;
  `POST /v1/generate` and `GET /v1/builds/{id}` echo the job's provenance (see those sections).
- Provenance values are never logged.

### Pure-leaf eligibility (what the Go plug-in accepts)

- The contract's `effects` must be empty. A contract with effects is rejected by store (400) and reported
  `not_eligible` by lookup.
- Standard library, or pinned Burrow functions imported through `burrowfn/h/<hash>` (see "Helpers (bundles)"). A body
  generated by `POST /v1/generate` and a translated body stay standard library only.
- The body is `package main` with exactly `func Run(in In) (Out, error)`, against the `In` and `Out` types generated
  from the contract (inputs become fields of `In`, outputs `R0`, `R1`, ... of `Out`). It must not declare `init` or
  `main`.
- Failures are returned with `Fail(FailXxx)` using the constants generated from the contract's `failures` list
  (`invalid_input` becomes `FailInvalidInput`).
- Forbidden imports: `os`, `net`, `net/http`, `os/exec`, `syscall`, `unsafe`, `plugin`, `runtime/debug`, and every
  import under `burrowfn` that is not a declared helper.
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
  translate from`; and `function's go rendering has helpers; bundles cannot be translated` for a function whose served
  Go rendering imports helpers (no job is created). 429 `busy`: the queue is full (translate builds and generate jobs share one queue of 4 and one worker). 502 `upstream`: database failure.
- A build is held in memory by one `burrow serve` process. Run a single `burrow serve` per database: at startup the
  server marks every build of origin `http` that is still `queued` or `running` as failed with class `interrupted`
  (a crash or restart lost it), so a second live instance would have its builds failed. A graceful shutdown (SIGINT
  or SIGTERM) cancels the running build and fails the waiting ones with class `canceled`.
- The model slot is shared between builds and generate jobs. Since Phase 4g no HTTP lookup uses the model: the
  legacy mode is exact key only and the gate's pre-filter is off on the service. A gate lookup can still wait for the
  host-wide sandbox lock while a build or store runs its sandbox (counted against the lookup's 200 s budget), so give
  gate lookups a client timeout of at least 6 minutes (the server's own request limit).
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
| `provenance` | no | who asked, as on `POST /v1/store` (see "Provenance" there). Echoed in every generate response (`null` when none was sent), stored on a new job and shown by `GET /v1/builds/{id}`, and recorded for the rendering the job stores (source `generate`); a 200 `verified` answer also records it on the served version. Full-queue and `unconfirmed` answers record none |

```json
{"contract":{"verb":"Clamp","object":"Number.Range","inputs":[{"name":"value","type":"int64"},{"name":"low","type":"int64"},{"name":"high","type":"int64"}],"outputs":["int64"],"effects":[],"traits":["inclusive bounds","low above high is invalid input"],"failures":["invalid_input"]},
 "lang":"go",
 "vectors":[
  {"name":"inside","category":"happy","input":[5,0,10],"expect":{"output":[5]}},
  {"name":"below","category":"edge","input":[-3,0,10],"expect":{"output":[0]}},
  {"name":"low above high","category":"failure","input":[1,10,0],"expect":{"failure":"invalid_input"}}],
 "correlation":"gm-42/leaf-7",
 "provenance":{"project":"news-site","run_id":"20261025T1830Z-7","leaf_id":"l12"}}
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
{"id":"0123456789abcdef0123456789abcdef","key":"number/range/clamp@4dc240937753","lang":"go","kind":"generate","status":"queued","vectors_source":"caller","rendering":null,"correlation":"gm-42/leaf-7","provenance":{"project":"news-site","run_id":"20261025T1830Z-7","leaf_id":"l12"}}
```

```json
{"id":"0123456789abcdef0123456789abcdef","key":"number/range/clamp@4dc240937753","lang":"go","kind":"generate","status":"running","vectors_source":null,"rendering":null,"correlation":null,"provenance":null}
```

200 with `status` `verified`: the function already has a served Go rendering (or the repeated POST found the job just
verified). `id` is `null`, nothing was queued, and `rendering` is the served body:

```json
{"id":null,"key":"number/range/clamp@4dc240937753","lang":"go","kind":"generate","status":"verified","vectors_source":"caller",
 "rendering":{"lang":"go","version":1,"body":"package main\n...","behavior_hash":"<64 hex>","content_hash":"<64 hex>","verified_at":"2026-10-25T18:30:00Z"},
 "correlation":null,"provenance":null}
```

200 with `status` `unconfirmed`: a body exists that passed only a model-written suite that nobody has confirmed. There is
never a body in this answer. `id` is the latest unconfirmed job (or `null` if none can be found). Confirm the suite or
send a different one (see "Trust model for generated code"); sending the same request again changes nothing:

```json
{"id":"0123456789abcdef0123456789abcdef","key":"number/range/clamp@4dc240937753","lang":"go","kind":"generate","status":"unconfirmed","vectors_source":"model","rendering":null,"correlation":"gm-42/leaf-7","provenance":null}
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
  the other way round. HTTP lookups do not use the model (see the note under `POST /v1/build`).
- Poll as described under `GET /v1/builds/{id}`: every 10 seconds, until `verified`, `unconfirmed` or `failed`, with a
  client-side cap of about 185 minutes.

## GET /v1/builds/{id}

`{id}` is the 32 lowercase hex characters returned by `POST /v1/build` or `POST /v1/generate`; anything else is 400, an unknown id 404.
It reports translate builds and generate jobs alike.

```json
{"id":"0123456789abcdef0123456789abcdef","key":"hmac/signature/validate@bc103e9a75b9","lang":"python","status":"running",
 "attempts":1,"error":null,"rendering":null,"created_at":"2026-10-25T18:30:00Z","finished_at":null,
 "kind":"translate","vectors_source":null,"vectors_proposed":null,"vectors_accepted":null,"correlation":null,
 "history":[{"attempt":1,"status":"candidate","duration_ms":81234}],"provenance":null}
```

```json
{"id":"0123456789abcdef0123456789abcdef","key":"hmac/signature/validate@bc103e9a75b9","lang":"python","status":"failed",
 "attempts":4,"error":{"class":"attempts_exhausted"},"rendering":null,"created_at":"2026-10-25T18:30:00Z","finished_at":"2026-10-25T18:41:12Z",
 "kind":"translate","vectors_source":null,"vectors_proposed":null,"vectors_accepted":null,"correlation":null,"history":[],"provenance":null}
```

A generate job that ended `unconfirmed` (no body is shown):

```json
{"id":"0123456789abcdef0123456789abcdef","key":"number/range/clamp@4dc240937753","lang":"go","status":"unconfirmed",
 "attempts":2,"error":null,"rendering":null,"created_at":"2026-10-25T18:30:00Z","finished_at":"2026-10-25T18:36:40Z",
 "kind":"generate","vectors_source":"model","vectors_proposed":7,"vectors_accepted":6,"correlation":"gm-42/leaf-7",
 "history":[{"attempt":1,"status":"candidate","duration_ms":81234},{"attempt":2,"status":"verified","duration_ms":5000}],
 "provenance":{"project":"news-site","run_id":"20261025T1830Z-7","leaf_id":"l12"}}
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
- `provenance` is the provenance stored with a generate job (`{"project","run_id","leaf_id"}`), or `null` for translate
  builds and for jobs started without one.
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
  minutes), `no_reference` (the Go rendering vanished), `invariant` (a verifier reported a success that does not hold),
  `bundle_not_translatable` (the function's Go rendering became a bundle root, with helpers, after the job was queued;
  no other language can build it).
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
 "rendering":{"lang":"go","version":1,"body":"package main\n...","behavior_hash":"<64 hex>","content_hash":"<64 hex>","verified_at":"2026-10-24T18:30:00Z"},
 "provenance":[{"project":"news-site","run_id":"20261025T1830Z-7","leaf_id":"l12","recorded_at":"2026-10-25T18:30:00Z"}]}
```

A rendering of a bundle root (a Go rendering with helpers) carries two more fields at the end of the `rendering`
object: `"helpers":[{"burrow":"<bundle id>","pin":"<bundle version>"}]`, its direct pins sorted by id, and
`"bundle_version":"bv1-<64 hex>"`. They are absent for every self-contained rendering, so the Phase 4g bytes are
unchanged. The same two fields appear in the `rendering` object of the legacy lookup, the build and generate
answers and the gate hit. A rendering is never shown without its pins, and never with its helpers' code: to get the
code, do a pinned gate lookup.

`provenance` is always an array (never `null`): the newest 20 provenance records of the served rendering in `{lang}`,
newest first, each with `project`, `run_id`, `leaf_id` and `recorded_at` (RFC 3339 UTC). Empty when nobody sent
provenance for that rendering.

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
- For GopherMind: a LEGACY lookup hit with `awaiting_confirmation: true` still counts as `lookup_missed` (origin
  `lookup_missed`); there is nothing to reuse yet. Do not wait on it silently: confirm, or supersede, or write the
  function yourself. A gate lookup never returns the unconfirmed body either (the function is not served, so it is no
  candidate); a gate HIT with `awaiting_confirmation: true` means another function passed your vectors, and it is
  `reused`.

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
- Each gate lookup also logs one line: `gate id=<request id> result=<hit|miss> reason=<reason> candidates=<n> runs=<n>
  ms=<n>` (or `gate id=<request id> trail_failed`). No contract, vector, provenance, key or body text. Gate failures
  use the request log classes `busy` (429), `gate_trail_failed` (500) and `upstream:<class>` (502).
- `burrow lookup`, `burrow lookup --stats`, `burrow adversarial` and `burrow prune --trails` are the operator commands
  for the gate; see `docs/deploy.md` "Operator commands".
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
res, err := cl.LookupWithVectors(ctx, client.LookupRequest{Contract: c, Vectors: leafVectors})
switch res.Origin() {
case client.OriginReused: // res.Bundle.Files hold the code; call the root with ParamOrder, InputMap and OutputMap
case client.OriginNotEligible:
case client.OriginLookupMissed: // res.Reason says why; start Generate for a pure contract
}
```

The legacy call `cl.Lookup(ctx, c, "go")` still exists (exact key only, not the 100 percent path); its result has the
same `Origin()` method with the legacy mapping.

`NewFromTokenFile(baseURL, path, opts...)` reads the token with `ReadTokenFile`, which refuses a symlink, a file that
is not regular, a file readable or writable by others, and a token outside 32 to 4096 printable ASCII bytes.
`New(baseURL, token, opts...)` takes the token directly. Options: `WithHTTPClient`, `WithBackoff` (no arguments turns
retries off), `WithPolling(interval, limit)` for `Wait`.

| Method | Endpoint | Retried |
|---|---|---|
| `Health` | `GET /healthz` | yes |
| `Lookup(ctx, contract, lang)` | `POST /v1/lookup` (legacy mode) | yes |
| `LookupWithVectors(ctx, LookupRequest)` | `POST /v1/lookup` (gate mode) | yes |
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

Timeouts are per attempt and are not retried: 7 minutes for `Lookup`, `LookupWithVectors` and `Store`, 60 seconds for
the other calls, 10 seconds for `Health`, each also bounded by the caller's context. With no context deadline the worst
case for `Lookup` or `LookupWithVectors` is about 29 minutes (4 attempts of 7 minutes plus 65 s of waits). Pass a context with a deadline to bound a call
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

Stored order, repeated. After a legacy hit, call the rendering with the stored `res.Contract.Inputs` order and read
its results in the stored `res.Contract.Outputs` order, not the order you asked with. After a gate hit, use
`res.Bundle.ParamOrder`, `InputMap` and `OutputMap` (see "Calling a hit").

### Gate lookups and provenance in the client (Phase 4g)

- `LookupWithVectors(ctx, LookupRequest)` sends a gate lookup. `LookupRequest` has `Contract`, `Vectors`
  (`vector.Suite`, inputs in `Contract`'s order; `Name` and `Category` may be empty and are then omitted, so the
  server applies its defaults), `Lang` (`""` or `"go"`) and `Burrow`, `Pin` (both or neither, as returned in an
  earlier hit). It checks the request before sending (1 to 64 vectors, one input per contract input, `Lang`, the
  bundle id and version formats) and refuses a bad one as an `*ArgumentError` with nothing sent. It is retried like
  `Lookup` (429, 502 and transport errors; the server allows two gate lookups at a time and answers a third with
  `Retry-After`); a repeat only adds a trail row.
- `GateResult` embeds `LookupResult` (the legacy fields, filled for the winner) and adds `Result`, `Reason`, `Bundle`
  (`ID`, `Version`, `Root`, `Files`, `Helpers`, `ParamOrder`, `InputMap`, `OutputMap`) and `Trail` (with
  `TrailCandidate`, `VectorGate`, `CrossCheck`, `Verdict`, `TrailPin`). `LookupResult` gained `Gate` (`legacy` or
  `vectors`).
- `GateResult.Origin()` follows the gate rows of the origin table: `not_eligible` when `Eligible` is false, `reused`
  for a hit (also with `AwaitingConfirmation`), `lookup_missed` for every other miss (and a nil result).
- The decoder treats a gate answer as untrusted, because callers write the bundle's files to disk and call the code.
  A violation is `ErrProtocol`: `result` not `hit` or `miss`; a reason outside the four for a miss or not `null` for a
  hit; a bundle present on a miss or missing on a hit; `input_map` or `output_map` that is not a permutation pairing
  equal types between the stored and the requester's contract; a hit that disagrees with itself (`contract` not equal
  to `bundle.root.contract`, `files[0]` not the root or its content not `rendering.body`, `bundle.version` not the bv1
  formula of `root.content_hash`, `bundle.id` not the root key's path with a hash starting with its suffix) or with its
  trail (the winner must be a passing candidate that is `verdict.chosen` with `bundle_version` equal to
  `bundle.version`); miss candidates that do not fit the reason; the root file whose sha256 is not
  `bundle.root.content_hash`; plain files other than exactly `body.go` (role `root`, first) and `types.go` (role
  `glue`).
- Helpers (Phase 4h, below): the client accepts and validates a bundle with helpers. A 4g client refuses every hit
  with helpers as `ErrProtocol` (it knows no file role beyond `root` and `glue`), which is safe; every answer
  without helpers is identical to 4g, so a 4g client keeps working against a 4h server until it meets a bundle, and a
  4h client reaching a 4g server sees no helpers and works.
- Provenance: `Provenance{Project, RunID, LeafID}` on `StoreRequest` and `GenerateRequest` (nil is omitted; a
  malformed one is an `*ArgumentError` with nothing sent). `StoreResult`, `GenerateStart` and `BuildStatus` echo it;
  `FunctionResult.Provenance` is a `[]ProvenanceRecord` (with `RecordedAt`).
- Deploy order: server first, then clients. A 4g client refuses a lookup reply without `gate`, or a store, get,
  generate or build status reply without `provenance`, as a server that "predates the lookup gate" or "predates
  provenance", so a client must never reach a server older than itself.

### Helper bundles in the client (Phase 4h)

- Types: `BundleHelper` (the 11 fields above), `HelperRef{Burrow, Pin}`, `Bundle.Helpers []BundleHelper`,
  `StoreRequest.Helpers []HelperRef`, and the conditional `Helpers` and `BundleVersion` on `Rendering` and
  `StoreResult`.
- A bundle with helpers is validated before it is returned (all `ErrProtocol`): at most 16 helpers; ids sorted and
  unique; each field well formed; `lang` `go`; `import_path` equals `burrowfn/h/` and the id's hash; each helper's
  `contract` has the intent key (path and hash) of its id; an intent hash appears once, and never the root's;
  every `requires` names an entry; no cycle; at most 4 levels; at least one `direct` entry and every entry reached; the
  root `version` is `BundleVersionOf(root.content_hash, (intent hash, version) of the direct entries)` and each
  entry's `version` the same over its `requires`, with a repeated hash an error. The root file's sha256 must be
  `bundle.root.content_hash`. The files are exactly `body.go` (root) and `types.go` (glue) at the top and two files
  per helper at `h/<hash>/body.go` (role `helper`) and `h/<hash>/types.go` (role `helper_glue`), no other nested
  path; a helper body must parse as `package helper` and hash, after the package clause is `main` again, to the
  entry's `content_hash`. Every glue file (root `types.go` and each helper `types.go`) must equal the glue the client
  rebuilds from the contract it validates (see "The glue rule"). The rendering's `helpers` must equal the direct
  entries and its `bundle_version` must equal `bundle.version`. A hit without helpers validates as in Phase 4g, plus
  the glue check.
- `Bundle.Relocate(importPrefix, rootPackage string) ([]BundleFile, error)` returns the files ready to be written under
  your module: the package clause of the root and glue files renamed to `rootPackage`, and every import path
  starting with `burrowfn/h/` rewritten to `importPrefix + "/h/" + <hash>`. Only the package clause identifier and
  those import literals change; paths and roles stay. `importPrefix` must be a module-style import path whose
  elements Go accepts (they start with a letter or digit and hold letters, digits and `. _ -`, never end in `.` or
  hold `..`) and `rootPackage` a Go identifier; an unsafe path or a non-helper `burrowfn` import is refused.
- `Store` validates `Helpers` before sending (an `*ArgumentError` with nothing sent): `Lang` `""` or `"go"`, at most 8,
  each a bundle id and a bundle version, no intent hash twice, and not the function being stored. A stale pin is an
  `ErrConflict` (409) with the server's text `helper <12 hex> is not the served version; look it up again`: look the
  helper up again and retry. So is `a helper changed during verification; retry`.
- Conformance additions (each also run against the in-process server): `checkStoreHelpersRejectedNoWrite` (a store
  with an undeclared helper import, then one with a malformed pin, are 400 and the key is still 404, because helper
  checks run before any write), `checkGateBundleHit` (when the proof root `examples/bundle/screaming` is stored: a gate
  lookup returns a hit with one direct helper and the client's checks pass; skipped with a note otherwise),
  `checkGateBundlePinned` (that hit's id and version: hit; one hex digit changed: `no_candidate`),
  `checkGetBundleRootHasPins` (the rendering's pins and `bundle_version` are the hit's) and `checkBuildBundleRoot409`.
  With the proof root stored a read-only run adds 5 trail rows to the 7 of the Phase 4g checks.
- Deploy order stays server first, then clients.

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

- Default ("read-only" on functions): no function, suite or rendering is written and no qwen call is made. Lookups
  without vectors are the legacy mode (exact key only, no embedder). The `ConfirmVectors` check on `hmac` is a no-op
  for the suite (a caller suite is already confirmed), but the server may write an embedding for it if `hmac` has none
  for the current model. The gate checks add one `lookup_trails` row per gate lookup (7 per run; the refused requests
  of `checkGateInvalid` add none); 4 of them call the embedder and 4 run the hmac body in the sandbox.
- Gate checks (Phase 4g), each also run against the in-process test server: `checkGateHMACHit` (the first 4 vectors
  of the hmac suite, renamed `c0` to `c3`: `hit`, bundle id and version formats, `files[0].content` equals the body
  of `GET /v1/functions/<hmac>/go`, `trail.id` above 0, `X-Request-Id` equals `trail.request_id`),
  `checkGateHMACWrongVector` (one expected output flipped: `miss` `all_failed`, `first_failed` that index),
  `checkGatePinned` (the hit's id and version as `burrow`/`pin`: hit; a version with one hex digit changed: `miss`
  `no_candidate`, `pinned.resolved` false), `checkGateNoCandidate` (the miss contract with one vector:
  `no_candidate`, no candidate reaches the vector gate), `checkGateNotEligible` (the hmac contract with effects
  `["network"]`: `not_eligible`, `eligible` false), `checkGateInvalid` (`vectors: []`, `lang: "python"` with vectors,
  a pin without vectors: refused by the client, and 400 from the server) and `checkLegacyMarked` (the exact hmac
  lookup without vectors reports `gate:"legacy"`).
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
