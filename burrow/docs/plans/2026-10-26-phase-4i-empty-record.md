# Phase 4i: the empty record `record{}` is a valid type

Date: 2026-10-26. Asked by the Gopher session (John chose form (a)): Gopher builds `out=record{}` on top of Burrow, so a
contract whose one output (or input) is the empty record, with the JSON object `{}` as its vector value, must work
across Burrow. Today `ParseType` rejects `record{}` (the grammar needs at least one field), and
`contract/types_test.go` pins that rejection.

## Decisions (mine, to be checked in review)

1. Grammar: `record{}` and `record{ }` (any whitespace between the braces) parse as a record with no fields. The
   canonical spelling is `record{}` (what `Type.String()` already writes for a record with no fields, with no change
   to the writer). A trailing or leading comma (`record{,}`) stays an error, as does `record{a:string,}`.
2. Existing keys must not change. No contract that parsed before parses differently, and no canonical string of one
   changes, so every intent hash is stable. A regression test pins the keys of every contract under `library/` and
   `examples/` to a golden file made from the code before this change.
3. Value rule: the value of a `record{}` position is the JSON object `{}` and nothing else. `null`, an array, a
   scalar and an object with any field are refused, as a record with fields already refuses missing and unexpected
   fields. `optional<record{}>` accepts `null` or `{}`, `list<record{}>` a list of `{}`, `map<string,record{}>` an object
   whose values are `{}`.
4. Generated Go for the empty record is unchanged in kind: `struct{}` (what `GoType` already writes for a record with
   no fields, `struct{ }` after gofmt). Other languages follow what each plugin does with other records, and where a
   language cannot hold it the type mapping refuses explicitly with a test.
5. The shared spec is not edited here; what would need John's word is listed in `CONTEXT.md`.

## Tasks (test first; one local commit per task; no push; nothing on the box; DB tests on the local throwaway Postgres only)

1. `contract`: parser accepts `record{}`; canonical form; the key golden over `library/` and `examples/`; type equality;
   nesting depth accounting; `vector` shape validation for `{}` (null, arrays, objects with fields refused, also inside
   optional, list and map). Verify: `go test ./contract/ ./vector/`; the golden test fails if any existing key changes.
2. `gate`: type gate and parameter mapping with `record{}` inputs and outputs, `PrepareVectors` with
   `outputs ["record{}"]` and `expect.output [{}]`, the generator (`gen/v1`) draws and edge values, a lookup of a
   `record{}` contract against stored candidates. Verify: `go test ./gate/`.
3. `plugin/gocode` and `client/glue.go`: generated types and glue, JSON round trip of `{}` in the harness, comparison,
   byte parity of the client's glue copy (the parity tests cover `record{}` contracts), `GenerateBundle` and helper glue.
   Verify: `go test ./plugin/gocode/ ./client/ ./gate/`.
4. The other plugins (`pycode`, `perlcode`, `phpcode`, `rustcode`): the empty record works or is refused explicitly,
   following what each does with other records. Verify: `go test ./plugin/...`.
5. End to end: `examples/log/line` (a Go leaf `Log.Line`, one string in, `record{}` out) goes store, verify, lookup hit
   with the local runner. Not stored live. Verify: `go test ./verify/ ./gate/ ./server/ ./internal/localrun/` (DB tests on
   the local throwaway Postgres).
6. Docs (`docs/api.md` type grammar, README, `CONTEXT.md` Phase 4i status and the spec text that needs John's word), the
   adversarial pair tests and the full suite. Verify: `go vet ./...`, `gofmt -l .`, `go test ./...`.

Review points: nothing that parsed before changes; no silent miscompile in a language that cannot hold the type; the
client's glue copy and the server's agree byte for byte; `{}` and `null` are never confused (a Go `nil` map or a Python
`None` must not pass as the empty record).
