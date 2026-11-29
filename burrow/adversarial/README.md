# Adversarial near-twin catalog

Pairs of functions that look alike to a requester and behave differently on one trait. Phase 4g uses them to prove
the lookup gate never returns the wrong twin. `adversarial.Load(dir)` reads the catalog strictly: unknown JSON fields,
missing or extra files, an invalid contract and a vector file that does not fit its contract are all errors.

## Layout

One directory per pair, `adversarial/<pair>/`:

- `a/` and `b/`, one per twin: `contract.json`, `body.go.txt`, `suite.json` (the twin's stored suite, the twin
  passes it), `request.json` (requester vectors the twin passes, in the twin's contract order). Every `request.json` has at
  least one vector that only that twin passes; failure vectors and neutral vectors may pass both twins.
- `helpers.json` (optional, in a twin directory): `[{"pair": "<pair>", "twin": "a"|"b"}]`, the twins of this catalog
  the twin's body imports as `burrowfn/h/<intent hash>`. The loader refuses a reference to a missing twin, a repeated
  one, an unknown field and a cycle (a twin importing itself is one). `adversarial.Closure` builds the helper closure
  the gate serves, `adversarial.Version` the bundle version, and `burrow adversarial` stores the helpers first and
  declares each at its bundle version.
- `common.json`: requester vectors both twins pass, in A's contract order.
- `neutral.json`: a contract with the twins' signature, verb and object and a trait neither twin has.

File formats are the library's: `contract.json` and `vectors.json` (here `suite.json`, `request.json`, `common.json`)
as in `library/`, and `body.go.txt` is a `package main` body declaring `func Run(in In) (Out, error)`.

## Authoring rules

- All effects empty. Both twins have the same inputs (names and types), outputs and failure set; they differ by
  traits, so their keys differ. The neutral contract's key differs from both.
- Every body is a few lines of stdlib Go, passes `gocode.LintGenerated` (no comments, allowed imports only) and is
  deterministic. A body that imports helpers cannot pass the single-file lint; its imports must be exactly the
  helpers it declares in `helpers.json` (`TestCatalogData` checks that) and it is built as a bundle. Float results are clamped to plus or minus 2^53, the vector limit for int64.
- Expected values are derived by hand first and confirmed by running second, never copied from a run. Each pair
  records the derivation below.
- A contract with failures needs a failure vector in every suite and request file.
- `TestCatalogData` runs every check with the local Go runner, including that the two twins answer differently on
  at least one of the 200 generated cross-check inputs for the seeds of A, B and neutral. A pair where they never do
  fails with `cross-check blind`; the fix is the twin or the generator, never dropping the pair.

## Hand-verified

- base62-vs-base64url: `[0xff]` is 255 = 4*62 + 7, so base62 gives "47"; its bits 11111111 regroup as 111111 110000
  = 63, 48, so base64url gives "_w". Both twins also reject input over 32 bytes (`invalid_input`) so that
  `common.json` has a vector both pass; no short input gives the same text in both encodings.
- ceil-vs-floor: `1.5` gives 2 by ceiling and 1 by floor.
- floor-vs-round: `2.5` gives 2 by floor and 3 by rounding half away from zero.
- round-half-away-vs-even: `2.5` gives 3 away from zero and 2 to the even neighbor.
- trunc-vs-floor: `-1.5` gives -1 truncated and -2 floored.
- bundle-trim-vs-trimleft: both roots count the runes of what their helper returns and are byte-identical but for the
  helper's intent hash (`trim-vs-trimleft/a`, trim both ends, and `/b`, trim the start only). `"a "` gives 1 through
  A's helper and 2 through B's. The pair shows that a helper changes the root's behavior, that the gate sees it, and
  (requests 3, 4 and 6, whose vectors both roots pass) that the cross-check catches it when the requester's vectors do
  not. `TestAdversarialBundleHelperSwap` replaces each root's helper code with the other's under the same key: the
  swapped root fails the vectors written for it and the honest bundle version no longer matches.
- trim-vs-trimleft: `"a "` gives "a" trimmed on both ends and "a " trimmed at the start only.
- trimleft-vs-trimright: `" a"` gives "a" trimmed at the start and " a" trimmed at the end.
- stable-vs-unstable-sort: records a, b, c all with k=1 stay [a, b, c] stably; the heapsort leaves the heap
  unchanged on build (ties never sift), then swaps position 0 with 2 giving [c, b, a], then 0 with 1 giving
  [b, c, a]. For the 16 records, keys 3,1,2 repeating (r00 to r15), the stable order puts r01, r04, r07, r10, r13
  first and r15 last; the heapsort build leaves r00 (a maximum) at the root, the first extraction moves it to the
  last place, so it ends with r00 where the stable sort ends with r15. The full 16 record output of the heapsort
  was traced with an independent simulation and then confirmed by running.
- equal-vs-equalfold: `"A"` and `"a"` are false by byte equality and true by simple case folding.
- contains-vs-hasprefix: `"xab"` contains "ab" (true) but does not start with it (false).
- dedupe-first-vs-last: `["a","b","a"]` gives ["a","b"] keeping first occurrences and ["b","a"] keeping last.
- quo-vs-floordiv: `-7, 2` is -3.5, truncated to -3 and floored to -4.
- rem-vs-euclidmod: `-7, 2` gives -1 (sign of the dividend) and 1 (since -7 = -4*2 + 1).
- runecount-vs-bytelen: U+00E9 (e acute) is one rune and two UTF-8 bytes: 1 and 2.
- equalfold-unicode: the Kelvin sign U+212A is the three bytes E2 84 AA and `"k"` is one byte, so ASCII-only
  folding (lengths differ) gives false; U+212A is in the simple folding orbit of k (K, k, U+212A), so
  strings.EqualFold gives true. Likewise long s U+017F (C5 BF) and `"s"`, and U+00C9 and U+00E9 (C3 89 and C3 A9,
  whose second bytes are not ASCII letters). gen/v1 before 2026-10-25 was blind to this pair (no non-ASCII capitals,
  ASCII case swap only); the fold row "kÉσsß" against its Unicode swap tells them apart.
- trimspace-unicode: `"a "` gives "a" by strings.TrimSpace (U+00A0 is Unicode white space) and "a " by
  trimming " \t\n\r"; the same for `"　a"` and `"a\u000b"`. gen/v1 before 2026-10-25 was blind to this pair
  (padding was space and tab only); the widened padding pool tells them apart.

## Pairs that cannot exist

A pair needs vectors only one twin passes. Two functions whose only result is the empty record (`record{}`, no declared
failure) cannot be told apart by any vector, so there is no such pair here. The gate guards that case differently: it
considers only the exact key for such a contract and never an embedding nominee (`gate.Unobservable`,
`gate/unobservable_test.go`). The pair count above is unchanged.
