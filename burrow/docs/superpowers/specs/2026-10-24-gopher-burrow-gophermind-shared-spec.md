# Gopher, Burrow and GopherMind: Shared Spec

**Date:** 2026-10-24. **Status:** draft for John's approval (pasted into the Burrow session by John on 2026-10-24 with the instruction "add this to your goal. you are the burrow portion of this"). **Readers:** the Gopher session, the Burrow session, the GopherMind session, and John.

This is the one document all three components work from. Each section names its owner. A component may change only its own sections; a change that touches another component's section goes to that component's session as a message and is recorded in section 11. Where this spec and a component's own docs disagree, this spec wins until it is amended.

Related: `TeamGopher/gopher` plan `2026-10-24-gopher-core-language.md` (revision 2), GopherMind `docs/ROADMAP.md`, Burrow's design (private repo `TeamGopher/burrow`).

Burrow's portion is section 4 (schema owner), section 5 (the accuracy guarantee) and section 6 (Burrow). The Burrow session's gap analysis against this spec is in `docs/superpowers/specs/2026-10-24-shared-spec-burrow-gap-analysis.md`.

---

## 1. What each component is

| Component | Repo | Owner | Job |
|---|---|---|---|
| **Gopher** | `TeamGopher/gopher` | Gopher session | The plan language the model writes, and the Go library that parses, checks and derives from it. |
| **Burrow** | `TeamGopher/burrow` (private) | Burrow session | A library of verified functions keyed by language-neutral contract. Returns a function only when it is proven against the requester's vectors. |
| **GopherMind** | `TeamGopher/gophermind.com` | GopherMind session | The harness: planner stages, executor, run state, web interface, archive of finished runs. |

Gopher is the model's output format for the planner. Burrow never reads Gopher text. GopherMind is the only component that talks to both.

## 2. How they connect

```
brief
  -> GopherMind planner
       import stage: expand `reuse` from the archive        (section 7)
       decompose: model writes Gopher, GBNF-constrained      (section 3)
       gopher.Check, repair up to 2 rounds                   (section 3)
       testwriter: adds `t` vectors, edge rules enforced     (section 5)
  -> GopherMind executor, per leaf in wave order
       eligible leaf? gopher.Extract -> adapter -> Burrow lookup   (sections 4, 6)
         hit  -> write bundle, same gates as a built leaf
         miss -> build, then store in Burrow if eligible
  -> acceptance
  -> archive: canonical plan, origins, code refs              (section 7)
```

### Interfaces between components

| From | To | What | Defined in |
|---|---|---|---|
| model | GopherMind | Gopher text (optional think block first) | 3 |
| GopherMind | Gopher lib | `Parse`, `Check`, `Waves`, `Uncovered`, `Write`, `Extract`, `Eligible` | 3 |
| GopherMind | Burrow | lookup request: contract, key, requester vectors | 6.1 |
| Burrow | GopherMind | hit (bundle) or miss (with lookup trail) | 6.1 |
| GopherMind | Burrow | store request: contract, code, vectors, provenance | 6.4 |
| GopherMind | archive | final canonical plan, per-leaf origin, code refs | 7.1 |

---

## 3. Gopher language (owner: Gopher)

### 3.1 Document shape

- An optional `<think>...</think>` block, then the header `gopher 1`, then one record per line: `tag id field=value ...`.
- Record order is enforced: `brief`, `feat`, `reuse`, `req`, `comp`, `leaf`/`glue` (mixed), `uses`, `t`.
- Prose only in the rest of a `req` line and in `note=` (a JSON string).
- JSON values only in data fields: `given=`, `expect=`, `answers=`, `overrides=`, `note=`. No contract is ever written as JSON.
- Phases and waves are never written; they are derived.
- `uses A B C` means A depends on B and C.

### 3.2 Types

`string, int64, float64, bool, bytes, list<T>, map<string,V>, optional<T>, record{name:T,...}`. No spaces inside a type. Depth limit 32, length cap 1 KiB. `timestamp`, `decimal`, `enum` are reserved.

**Field order in a record is meaningful.** In `in=` it is the parameter order. `Type.String()` keeps source order. `Type.Key()` sorts fields by name and is used only for matching.

### 3.3 Leaf contract (one syntax for every leaf)

| Field | Required | Meaning |
|---|---|---|
| `in=` | yes | `record{...}` of inputs, in parameter order |
| `out=` | yes | `record{...}` of outputs |
| `effects=` | yes | `none`, or a list from `KnownEffects` (provisional: `db, net, fs, clock, rand, env, proc`) |
| `verb=`, `object=` | when `effects=none` | the intent, single identifiers |
| `traits=` | no | identifier list, for example `deterministic,total` |
| `failures=` | no | identifier list of named failure conditions |
| `burrow=`, `pin=` | see 3.5 | an exact Burrow function version |
| `from=` | see 3.5 | provenance of an imported record |
| `job=` | see 10 | unchanged from revision 1; meaning to be confirmed |

A leaf is **eligible for Burrow** when `effects=none` and `verb` and `object` are set. `gopher.Eligible` is the only definition; GopherMind and Burrow do not reimplement it.

### 3.4 Test vectors

`t <leaf> given={...} expect={...}`.
- `given` is a JSON object with one key per `in` field.
- `expect` is either a JSON object with one key per `out` field, or `{"fail":"<name>"}` where `<name>` is listed in the leaf's `failures=`.

### 3.5 Records the model may not write

- **`burrow=`/`pin=` and `from=` appear only on records inserted by the harness** (the import stage, section 7). A record without `from=` that carries `burrow=` or `pin=` is a `Check` error, so a model can never invent a Burrow key.
- The decompose grammar does not include `burrow`, `pin`, `from` or `reuse`.

### 3.6 `reuse` record

`reuse r1 from=<project>@<runid> reqs=q3,q4` asks the harness to import a feature from a finished run (section 7). It is written by the harness from the brief, never by the model, and is kept in the plan as a record of what was imported.

### 3.7 Reserved

`chain=` is reserved (deferred by John, 2026-10-24). `Check` rejects it with `chain is reserved`. Intended shape if revived: the leaf keeps its id and vectors, steps are exact type pipelines by `Key()`, the connector is generated by code, and the leaf's own vectors judge the result.

### 3.8 Library surface

`Parse(string) (*Doc, []Diag)`, `Check(*Doc) []Diag`, `Waves(*Doc) ([][]string, error)`, `Uncovered(*Doc) []string`, `Write(*Doc) string`, `Extract(Record) (BurrowFields, error)`, `Eligible(BurrowFields) bool`, `FromJSON([]byte) (*Doc, []Diag)` (experiment only). Diags carry a 1-based line number and a short fixed message, never more than 80 characters of input.

```go
type BurrowFields struct {
    Verb, Object string
    In, Out      []Field // source order
    Effects, Traits, Failures []string
}
```

`lang` never knows the `burrow-contract/v1` schema. The adapter (section 4) does.

---

## 4. Contract mapping (owner: GopherMind, adapter; schema owner: Burrow)

The adapter lives in GopherMind and is the only code that knows both sides.

| `BurrowFields` | `burrow-contract/v1` | Note |
|---|---|---|
| `Verb` | verb | |
| `Object` | object | |
| `In` | inputs | order preserved; Burrow's key ignores names and order |
| `Out` | outputs | |
| `Effects` | effects | must be `none` for lookup and store |
| `Traits` | traits | |
| `Failures` | failures | names compared exactly in v1 |

**Burrow to confirm:** exact field names, the effects vocabulary, the spelling rules for traits and failures, and the neutral type spelling Burrow uses. Until confirmed, the adapter is not built; Gopher's `KnownEffects` stays provisional.

**Parameter order:** the key ignores order, so a hit may store parameters in a different order. The executor calls a reused function with the stored contract's order, mapping by name (existing ROADMAP rule).

---

## 5. The accuracy guarantee (owner: all three; this section changes only with John's word)

### 5.1 What 100% means

- **Precision is 100%.** Burrow never returns a function that disagrees with the requester's vectors, and never returns one when two passing candidates disagree with each other.
- **Recall is not guaranteed.** A miss is always safe: the leaf is built as today.
- The guarantee is relative to the vectors. If the vectors cannot tell two behaviors apart, the cross-check (6.2 step 5) is the backstop. A wrong expected value in a vector causes a miss, never a false accept.

### 5.2 Edge vectors are required for eligible leaves (enforced by Gopher `Check`, written by GopherMind's testwriter)

For each `in` field, every edge value of its type appears in at least one vector (values may share a vector):

| Type | Edge values |
|---|---|
| `int64` | `0`, `1`, `-1`, min, max |
| `float64` | `0`, a negative fraction, a positive fraction |
| `string` | `""`, one character, `" "`, a non-ASCII string |
| `bytes` | empty, a single zero byte |
| `bool` | `true`, `false` |
| `list<T>` | empty, one element, three elements |
| `map<string,V>` | empty, one key |
| `optional<T>` | absent, present |
| `record{...}` | each field takes its edges in turn; no cross product |

Every name in `failures=` has at least one vector expecting it. `Check` verifies all of this by parsing `given` and `expect`. The model writes expected values; it cannot skip edges.

Burrow's cross-check generator (`gen/v1`, owner: Burrow) puts these edge rows first, then **relational edge rows**, then seeded random rows. Relational rows cover contracts with two or more top-level inputs of the same `string`, `bytes`, `int64` or `float64` type, because single-input edges cannot tell apart functions that compare inputs (byte equality vs case-folded equality, prefix vs contains). For each ordered pair (i, j) among the first 4 inputs of a type (at most 12 pairs per type), input j is derived from input i with every other input at its base value:

| Type | Input j |
|---|---|
| `string`, `bytes` | identical copy; ASCII case-swapped copy; Unicode case-swapped copy (each rune replaced by the next rune of its simple case folding orbit, Go's `unicode.SimpleFold`; bytes that are not valid UTF-8 kept); proper prefix (drop the last rune or byte); proper suffix (drop the first); middle (drop both); one byte appended (`x` for strings, a zero byte for bytes) |
| `int64`, `float64` | equal to i; `-i`; `i+1` |

The source for i is its base value, replaced by `aB1` when a string or bytes value is shorter than 3 or has no ASCII letter, and by 1 (or 2^53-1 for `int64` at 2^53) when a number is 0 or at the limit. Each `string` or `bytes` pair also gets one fold row: i is `"k\u00c9\u03c3s\u00df"` and j its Unicode case swap `"\u212a\u00e9\u03a3\u017f\u1e9e"` (Kelvin sign, e acute, capital sigma, long s, capital sharp s), equal under Unicode simple case folding and unequal under ASCII-only folding. Relational rows use no randomness, count against the row and total size caps (a row over the cap is reported as a skipped edge), and stop at the requested row count like the other edge rows.

The seeded random rows (amended 2026-10-25, approved by John) draw from these pools besides ASCII letters, digits, punctuation and the earlier non-ASCII runes:

- strings: the cased letters U+00C9, U+1E9E, U+03C3, U+03C2, U+03A3, U+0130, U+0131, U+212A (Kelvin sign) and U+017F (long s), and the combining marks U+0301 and U+0308; padding (25 percent of strings, 1 to 3 runes at either or both ends) from space, tab, `\n`, `\r`, `\v`, `\f`, U+00A0, U+0085, U+2000, U+2003, U+200A and U+3000; one draw in ten exactly 32, 33, 64 or 65 runes.
- bytes: one draw in ten exactly 32, 33, 64 or 65 bytes; 15 percent of non-empty draws start with a zero byte.
- float64: one draw in ten takes the next value, cycled, of `2147483647, 2147483647.5, 2147483648, -2147483648, -2147483648.5, -2147483649, 4294967295, 4294967296, -4294967296, 9007199254740991, 9007199254740992, -9007199254740991, -9007199254740992`.

Every generated value stays inside the vector encoding rules: canonical base64, integers within plus or minus 2^53, no `-0`, valid UTF-8 strings with no NUL.

### 5.3 Proof

Burrow keeps an **adversarial catalog** of near-twins (base62 vs base64url, ceil vs floor vs round, trim vs trim_left, stable vs unstable sort, and more as found). A test requests each twin and asserts it never receives the other. **False accepts must be exactly 0**; any false accept fails Burrow's build. Hit rate is tracked separately and has no target.

---

## 6. Burrow (owner: Burrow)

### 6.1 Lookup

**Request:** contract (`burrow-contract/v1`), key, requester vectors (from the leaf's `t` lines), and optionally an exact `burrow=` version with `pin=` (from an import).

**Response:** either
- **hit:** bundle id, bundle version, root contract, code files, the parameter order of the stored contract, and the lookup trail; or
- **miss:** the lookup trail and a reason (`no_candidate`, `all_failed`, `ambiguous`, `not_eligible`).

**Lookup trail** (stored by Burrow, shown by GopherMind): the key, the candidates considered and how each was found (exact key, embedding rank), each gate result, the cross-check result, and the verdict.

**Hit fields added by Burrow (Phase 4g; wire shapes in Burrow's `docs/api.md`, `POST /v1/lookup`):**
- `input_map`: `input_map[i]` is the index in the REQUESTER's contract inputs of the value to pass as stored input `i`.
- `output_map`: `output_map[i]` is the index in the REQUESTER's contract outputs that stored output `i` corresponds to.
- Both are permutations and are the mapping the vector gate ran the requester's vectors under. Call the root with the stored parameter order (`param_order`) and these maps.
- **Bundle id:** `<intent path>@<full 64 hex intent hash>` of the root function.
- **Bundle version:** `bv1-` followed by the lowercase hex sha256 of the UTF-8 text `"burrow-bundle/v1\nroot go <content_hash>\n"` (`content_hash` is the sha256 hex of the root's stored body), followed, for a root with helpers, by one line `"helper <64 hex intent hash> <helper bundle version>\n"` per DIRECT helper, sorted by intent hash (bytewise). Each helper's own bundle version is computed by the same formula over its content hash and its own direct helpers, so the version is a Merkle chain over every body that runs, and binding the intent hash as well as the version keeps two helpers that swap bodies from keeping the root's version. With no helpers the text is exactly the first part, so a version computed in Phase 4g stays valid. A `burrow=` value is a bundle id and a `pin=` value is a bundle version.
- **Hit fields added by Burrow (Phase 4h; wire shapes in Burrow's `docs/api.md`, "A hit with helpers"):** `bundle.helpers` lists every function of the closure once, sorted by `id`, each with `id`, `version` (its own bundle version, the pin its parent stores), `key`, `contract`, `lang` (`go`), `rendering_version`, `behavior_hash`, `content_hash` (sha256 of its stored body), `import_path` (`burrowfn/h/<64 hex>`), `direct` and `requires` (ids). `bundle.files` gains, per helper, `h/<hash>/body.go` (role `helper`, the stored body with only its package clause renamed from `main` to `helper`) and `h/<hash>/types.go` (role `helper_glue`). A rendering object of a bundle root carries `helpers` (its direct pins) and `bundle_version`.

### 6.2 The gate (every candidate, including exact-key hits and pinned versions)

1. **Candidates.** Exact key first, then top 3 by embedding (after Burrow phase 4). The embedding nominates; it never decides. With `burrow=` and `pin=`, only the pinned candidate is evaluated (no exact or embedding candidates), and only when `pin=` equals the bundle version of the function's currently served rendering; otherwise the lookup misses with `no_candidate` (rule R3 of Burrow's Phase 4g plan).
2. **Type gate.** Signature matches by `Key()`; effects `none`; failure names equal.
3. **Vector gate.** Run the candidate in the sandbox against the **requester's** vectors. Every vector must pass. The candidate's own stored tests are not used here (they would be circular).
4. **No model in the accept path.** A model check may filter candidates before step 3, never accept one.
5. **Cross-check.** If more than one candidate passes step 3, run all passing candidates on 200 inputs generated from the types (seed derived from the key, recorded in the trail) and compare outputs. Any disagreement: return miss with reason `ambiguous`. If all agree, return the one with the smallest bundle. Amended by Burrow (rule R4 of its Phase 4g plan): if all agree and the exact-key candidate is among them, return the exact-key candidate; only otherwise the smallest bundle. If the cross-check missed a real difference, the exact key is the function the requester's contract named, so this can only remove false accepts.

### 6.3 Bundles

- A stored function may call other stored functions. The unit returned is a **bundle**: the root plus its helpers, each pinned by version.
- **Bundle version** is a hash over the root's code and each direct helper's intent hash and bundle version, which is itself a hash of the same kind, so it covers every body in the closure (section 6.1). Updating a helper creates a new bundle version; a pinned version never changes.
- A helper is a stored function's served Go rendering, pinned by its bundle version. A store declares its helpers with `helpers: [{burrow, pin}]` (at most 8) and the body imports each as `burrowfn/h/<intent hash>`; a pin must equal the helper's currently served bundle version. Pins are frozen per root rendering: a newer helper never moves an existing root (promotion is Phase 6).
- The gate runs the whole bundle, the root together with its helpers, against the requester's vectors, and the cross-check runs whole bundles. So "only the root is verified against the requester's vectors" means that the requester's vectors judge the root's outputs, which is everything the helpers contribute to. Helpers are not run on their own against the requester's vectors, because they have other contracts; they were verified against their own vectors when stored.
- Eligibility widens from "stdlib only" to "stdlib or pinned Burrow functions". The catalog rejects a store that would create a dependency cycle: at function level, so a store that makes a function reachable from its own helpers (through any live rendering) is refused. Caps: 8 direct helpers, 16 functions in the closure, 4 levels, 2 MiB of bodies. A closure with any function that is not served is not served. Model-generated bodies (`POST /v1/generate`) and translations stay standard library only.
- Burrow does not search for or assemble compositions (section 3.7).

### 6.4 Store (on a miss)

Stored only when the built leaf is eligible, passed every gate, and its tests are expressible as vectors. The store request carries the contract, code, vectors, and provenance (project, run id, leaf id). Pure Go, no `os`, `net`, `os/exec`, `syscall` or `unsafe` imports (existing rule).

### 6.5 Miss log

Every miss is kept with its full contract, vectors and trail. This is the data for revisiting chains (section 3.7) and for tuning embeddings.

### 6.6 Burrow implementation notes (Phases 4g and 4h)

Where Burrow's implementation differs from the text of this spec. Recorded here as facts; the owning sessions are asked to record them in section 11.

1. Section 6.1 lists `key` in the request. The wire request has no `key`: Burrow derives it from the contract, and an unknown field, `key` included, is rejected (400).
2. Section 4 compares failure names exactly. Burrow lowercases and trims failure names before comparing, and checks a requester vector's expected failure against the stored failure with the same normalized name.
3. Section 6.2 step 2 matches signatures by `Key()`. Burrow's type gate compares the sorted multisets of input types and of output types (plus effects and failure names) and then maps parameters: inputs by name when the name sets match, else by position when the types match position by position, else by type when all types are distinct; outputs by position, else by distinct type.
4. Section 6.2 step 5 returns the smallest bundle when all passing candidates agree. Burrow returns the exact-key candidate first, then the smallest bundle (see the amendment in step 5).
5. Section 4 has the executor map a reused function's parameters by name. A caller must use `input_map` and `output_map` from the hit (section 6.1): the stored function's parameters can be in another order, with types in another order, than the requester's, and names can differ.
6. Section 6.5 keeps every miss. A miss is not kept when the request is cancelled while the gate runs (no answer, no trail) or rejected at validation (a 400 is not a lookup).
7. Phase 4h, store side: a store declares its helpers in the request (`helpers`, section 6.3) and the Go body imports each as `burrowfn/h/<64 hex intent hash>` with an explicit alias; the imported set must equal the declared set, and every helper check runs before any write. A store with no `helpers` refuses any `burrowfn` import. Section 3.8 and Gopher's eligibility are unchanged: Burrow enforces "stdlib or pinned Burrow functions" at store time only.
8. Phase 4h, versions: the lines of the bundle version of section 6.1 are over the DIRECT helpers only, each as `helper <intent hash> <version>`, and each helper's version is computed by the same formula, which makes the Merkle chain. A `pin=` of a bundle root covers its helpers, so a `pin=` computed without them misses with `no_candidate`. The generated glue files are not covered by the version (open with John).

---

## 7. GopherMind harness (owner: GopherMind)

### 7.1 Archive

Every run that reaches acceptance writes, under the run directory:
- `plan.gopher`, the final canonical plan from `gopher.Write`;
- per-leaf origin, and for reused leaves the bundle id and version;
- code references (paths and commit) for every leaf.

An index maps project name to its runs, so a brief can name `<project>@<runid>` or `<project>@latest`. The location of the index on the server is decided by GopherMind (open, section 10).

### 7.2 Planner changes

- **Decompose emits Gopher**, constrained by the GBNF, thinking unconstrained, after the experiment gate in the Gopher plan passes. Until then the planner keeps its JSON.
- **Repair:** up to 2 rounds, feeding `Check` diags back. Repair prompts name the defect, never quote the reply.
- **Testwriter** writes `t` lines meeting section 5.2 for every eligible leaf.

### 7.3 Import stage (project feature reuse)

New stage, after clarify and before decompose. It runs when the brief names a feature from a finished run.

1. Read the archived `plan.gopher` of that run.
2. Take the named requirements, the nodes that `covers=` them, and the transitive `uses` closure.
3. Renumber ids into the new plan and merge requirements with the new brief's (duplicates confirmed in clarify).
4. Insert records by kind, each with `from=<project>@<runid>:<old id>`:

| Old node | Comes over as | Then |
|---|---|---|
| Pure leaf with a stored bundle | leaf with `burrow=` and `pin=` | goes through Burrow's gate (6.2) with its vectors |
| Pure leaf never stored | leaf with its contract and vectors | built normally |
| Effectful leaf | leaf with its contract and vectors, plus a code reference | built normally, old code given to the builder as a reference |
| Glue | not imported | the decomposer writes new glue |

5. Imported records go to the decomposer as fixed context. It may `uses` them but must not change them; `Check` compares each `from=` record with its archived source and reports any change.
6. The `reuse` record stays in the plan.

### 7.4 Origin values (unchanged)

`built`, `reused` (with bundle id and version), `lookup_missed`, `not_eligible`. Imported provenance is the record's `from=`, not a new origin value.

### 7.5 Run report and web interface

The report lists reused leaves and imported records. The web interface shows each leaf's origin, `from=` if present, and Burrow's lookup trail.

---

## 8. Metrics (owner: each, for its own events)

| Metric | Owner | Source |
|---|---|---|
| Tokens in, think, out, and repairs per planner stage | GopherMind | Gopher `metrics.Event` |
| First-try valid rate of Gopher replies | GopherMind | `Check` results |
| Lookups, hits, misses by reason | Burrow | lookup trail |
| False accepts on the adversarial catalog (must be 0) | Burrow | catalog test |
| Leaves built vs reused vs imported per run | GopherMind | run report |

---

## 9. Order of work

| Step | Component | Depends on |
|---|---|---|
| 1. Gopher core through the experiment gate (plan tasks 1 to 8) | Gopher | none |
| 2. Burrow confirms contract names and effects vocabulary | Burrow | none |
| 3. Burrow gate 6.2 with exact key, bundles 6.3, adversarial catalog 5.3 | Burrow | Burrow phase 3 done |
| 4. Gopher writer, `Extract`, edge-vector rules (plan tasks 9 to 11, plus 5.2) | Gopher | step 1 verdict |
| 5. Adapter and executor lookup with the gate | GopherMind | steps 2, 3, 4 |
| 6. Planner emits Gopher | GopherMind | steps 1, 4 |
| 7. Archive 7.1 | GopherMind | step 4 |
| 8. Import stage 7.3 | GopherMind | steps 5, 7 |
| 9. Embedding candidates and cross-check at scale | Burrow | Burrow phase 4, John's model decision |

Steps 1, 2 and 3 run in parallel.

---

## 10. Open questions

1. **`feat` record.** What it means in the original spec (`path=`, `dial`, `answers=`, `overrides=`). If it is meant for importing features, `reuse` folds into it. (John)
2. **`job=` on a leaf.** Its meaning, carried over from revision 1. (John)
3. **Burrow names.** Contract field names, effects vocabulary, type spelling. (Burrow)
4. **Archive location** on the server and how `<project>@latest` resolves. (GopherMind)
5. **Cross-check size.** 200 generated inputs is a starting value; Burrow may raise it if the catalog finds a twin that 200 misses.
6. **Burrow HTTP service and the phase 4 model.** Still waiting on John (ROADMAP section 7).

## 11. Decisions

- 2026-10-24, John: leaves use one Gopher syntax (Option B); `c=` removed.
- 2026-10-24, John: chains deferred; `chain=` reserved.
- 2026-10-24, John: 100% means zero false accepts; misses are acceptable.
- 2026-10-24, John: feature reuse from a previous project is explicit, named in the brief, with no search.
- 2026-10-26, John (recorded by Burrow at his word, "Record 11"): the six Burrow implementation divergences of section 6.6, items 1 to 6, are accepted: the request has no `key`; failure names are lowercased and trimmed before comparing; the type gate compares type multisets with positional mapping; the exact-key candidate is preferred before the smallest bundle (R4, a deviation from the text of section 6.2 step 5); the executor must use `input_map` and `output_map` from the hit; a miss is not kept when the request is cancelled or rejected at validation.
- 2026-10-26, John (same): section 6.6 notes 7 and 8 (Phase 4h store-side helper declaration and import convention; bundle version lines over the direct helpers) and the changed section 6.1 version text are accepted: `helper <64 hex intent hash> <helper bundle version>` lines sorted by hash, a repeated hash being an error. Eligibility is enforced at store only (section 3.8 unchanged).

## 12. Glossary

- **Eligible:** a leaf with `effects=none` and a verb and object; the only kind Burrow stores or returns.
- **Requester's vectors:** the `t` lines of the leaf asking for a function.
- **Bundle:** a stored root function with its pinned helpers, returned as one unit.
- **False accept:** Burrow returns a function that is not the one the requester's contract meant.
- **Import:** bringing records from an archived run's plan into a new plan, marked with `from=`.
