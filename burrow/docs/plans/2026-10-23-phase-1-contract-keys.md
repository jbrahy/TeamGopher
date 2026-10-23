# Phase 1: Contract and Intent Key

Spec: `docs/design.md` (sections "Data model" and "Keys").

Goal: a Go library that parses a language-neutral function contract, validates it, canonicalizes
it, and derives an intent key, so that the same leaf worded two different ways produces the same
key and a meaningfully different leaf does not. Plus a small CLI to print the key for a contract file.

## Global Constraints

- Module path: `github.com/TeamGopher/burrow`. Go 1.27. Standard library only, no third-party modules.
- Library code lives in package `contract` at `contract/`. CLI lives at `cmd/burrow/`.
- Tests are table-driven `_test.go` files in the same package; run with `go test ./...`.
- `go vet ./...` and `gofmt -l .` must both be clean after every task.
- Comments: a doc comment on every exported identifier, little else. No em dashes, no emojis.
- Errors are returned, never panicked; error messages are lowercase with no trailing punctuation.
- Commit after each task. Commit message ends with:
  `Co-Authored-By: Claude Opus 5.5 <noreply@anthropic.com>`

## Task 1: Neutral type system

Create `contract/types.go` and `contract/types_test.go`.

Type grammar (whitespace anywhere between tokens is allowed and ignored):

```
type      = scalar | list | map | optional | record
scalar    = "string" | "int64" | "float64" | "bool" | "bytes"
list      = "list<" type ">"
map       = "map<" type "," type ">"
optional  = "optional<" type ">"
record    = "record{" field ("," field)* "}"
field     = name ":" type
name      = [a-z][a-z0-9_]*
```

API:

- `type Kind int` with constants `KindString, KindInt64, KindFloat64, KindBool, KindBytes, KindList, KindMap, KindOptional, KindRecord`.
- `type Type struct { Kind Kind; Elem *Type; Key *Type; Fields []Field }`. `Elem` is used by list,
  optional, and map (value); `Key` by map; `Fields` by record.
- `type Field struct { Name string; Type Type }`
- `func ParseType(s string) (Type, error)`
- `func (t Type) String() string` returns the canonical form: no whitespace, record fields sorted
  by name. Example: `record{ b:int64, a:list< string > }` becomes `record{a:list<string>,b:int64}`.

Rules:
- Type keywords are case-insensitive on input (`String`, `LIST<INT64>` are accepted) and always
  lowercase on output. Field names must already match `[a-z][a-z0-9_]*`; reject otherwise.
- Reject: unknown scalar names, empty input, trailing garbage, empty record `record{}`, duplicate
  field names in one record, map key types that are not scalar.

Tests must cover: every scalar; nested `list<map<string,optional<int64>>>`; record field sorting;
case-insensitive keywords; whitespace tolerance; round trip (`ParseType(t.String())` equals `t`);
and each rejection case above.

## Task 2: Contract struct, JSON loading, validation

Create `contract/contract.go` and `contract/contract_test.go`.

```go
type Param struct {
    Name string `json:"name"`
    Type string `json:"type"`
}

type Contract struct {
    Verb     string   `json:"verb"`
    Object   string   `json:"object"`
    Inputs   []Param  `json:"inputs"`
    Outputs  []string `json:"outputs"`
    Effects  []string `json:"effects"`
    Traits   []string `json:"traits"`
    Failures []string `json:"failures"`
}

func Load(r io.Reader) (Contract, error)   // json.Decoder with DisallowUnknownFields, then Validate
func (c Contract) Validate() error
```

Validation (return the first error found, mentioning the offending field):
- `Verb`: non-empty after trimming.
- `Object`: non-empty, one or more dot-separated segments, each matching `[A-Za-z][A-Za-z0-9_]*`
  (case is normalized later, in Task 3).
- `Inputs`: may be empty; each `Name` non-empty, each `Type` parses with `ParseType`; input names
  unique within the contract (case-insensitive).
- `Outputs`: may be empty; each parses with `ParseType`.
- `Effects`: each must be one of `network, fs, db, clock, random, env, process` (case-insensitive).
  Empty means pure.
- `Traits`: each non-empty after trimming.
- `Failures`: each, after trimming, matches `[A-Za-z][A-Za-z0-9_]*`.

Add `contract/testdata/retry_a.json` with this exact content:

```json
{
  "verb": "Retry",
  "object": "HTTP.Request",
  "inputs": [
    {"name": "req", "type": "record{url:string,method:string,body:bytes}"},
    {"name": "policy", "type": "record{max_attempts:int64,base_delay_ms:int64}"}
  ],
  "outputs": ["record{status:int64,body:bytes}"],
  "effects": ["network"],
  "traits": ["Exponential Backoff", "idempotent only"],
  "failures": ["timeout", "max_attempts_exceeded"]
}
```

Tests: `retry_a.json` loads and validates; unknown JSON field rejected; one table case per
validation rule above.

## Task 3: Canonicalizer

Create `contract/canonical.go`, `contract/synonyms.go`, and `contract/canonical_test.go`.

`func (c Contract) Canonical() (string, error)` validates, then returns this exact line format
(lines joined with `\n`, no trailing newline):

```
burrow-contract/v1
verb:<verb>
object:<object>
inputs:<comma-joined>
outputs:<comma-joined>
effects:<comma-joined>
traits:<comma-joined>
failures:<comma-joined>
```

Normalization:
- verb: trim, lowercase, then map through the synonym table below (unmapped verbs pass through).
- object: lowercase.
- inputs: the canonical `Type.String()` of each input type, sorted. Parameter names are
  excluded from the key (wording-independent). Note: record types contain commas; that is fine
  because the format is only hashed, never parsed back.
- outputs: canonical type strings, sorted.
- effects: lowercase, deduplicated, sorted.
- traits: lowercase, trim, collapse every run of spaces, underscores, or hyphens into a single `-`,
  then deduplicate and sort. `"Exponential Backoff"` becomes `exponential-backoff`.
- failures: lowercase, deduplicated, sorted.
- Empty lists render as nothing after the colon, e.g. `effects:`.

Synonym table in `synonyms.go` as an unexported `map[string]string`, exactly:

| canonical | synonyms |
|---|---|
| get | fetch, retrieve, load, read, obtain |
| create | make, new, build, generate, add |
| delete | remove, destroy, drop, erase |
| update | modify, edit, change, patch |
| validate | check, verify, assert |
| convert | transform, translate, map |
| send | post, emit, publish, dispatch |
| parse | decode, deserialize, unmarshal |
| format | encode, serialize, marshal, render |
| retry | reattempt |

Tests: a fixed canonical string for `retry_a.json` (assert exact text); each synonym group maps
to its canonical verb; trait normalization; ordering independence (shuffled inputs, effects,
traits, failures produce identical output).

## Task 4: Intent key

Create `contract/key.go` and `contract/key_test.go`.

```go
type IntentKey struct {
    Path string // object with "." replaced by "/", then "/" + canonical verb, e.g. "http/request/retry"
    Hash string // full lowercase hex sha256 of the Canonical() string
}

func (c Contract) Key() (IntentKey, error)
func (k IntentKey) String() string // Path + "@" + first 12 hex chars of Hash
```

Add `contract/testdata/retry_b.json`: the same leaf as `retry_a.json` worded differently. Use
verb `reattempt`, object `http.request`, input names `request` and `retry_policy`, inputs in the
opposite order, record fields in a different order, traits `["idempotent-only", "exponential_backoff"]`,
failures in the opposite order, effects `["NETWORK"]`.

Add `contract/testdata/retry_c.json`: identical to `retry_a.json` except traits
`["Exponential Backoff", "idempotent only", "jitter"]`.

Tests: `retry_a` and `retry_b` produce equal keys; `retry_c` produces a different key from
`retry_a` with the same `Path`; `String()` format; hash is 64 hex chars.

## Task 5: `burrow key` CLI

Create `cmd/burrow/main.go` and `cmd/burrow/main_test.go`.

Usage: `burrow key <contract.json>`. Prints to stdout:

```
<IntentKey.String()>

<Canonical() output>
```

Exit 0 on success. On a bad argument count or unknown subcommand, print
`usage: burrow key <contract.json>` to stderr and exit 2. On a load or validation error, print
`burrow: <error>` to stderr and exit 1.

Structure `main` as `func run(args []string, stdout, stderr io.Writer) int` so the test can call
it directly. Tests: success on `../../contract/testdata/retry_a.json` (stdout starts with
`http/request/retry@`); usage error; invalid file error.

Add a "Phase 1" section to `README.md` showing the command and its output for `retry_a.json`.
