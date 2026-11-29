# Shared spec: Burrow portion, gap analysis

Written 2026-10-24 by the Burrow session. Source: `docs/superpowers/specs/2026-10-24-gopher-burrow-gophermind-shared-spec.md`
(John's instruction: "add this to your goal. you are the burrow portion of this"). Sections 4, 5 and 6 of the shared spec are
Burrow's. This document compares them with what exists today (main after Phase 4d, Phase 4e and 4f in progress) and sets the work.

## What the shared spec requires of Burrow

| Id | Spec | Requirement |
|---|---|---|
| G1 | 6.1, 6.2.3 | The lookup request carries the requester's vectors. Every candidate, including an exact-key hit and a pinned version, is run in the sandbox against THOSE vectors; every vector must pass. The candidate's own stored tests are not used for acceptance. |
| G2 | 6.2.4 | No model in the accept path. A model may filter candidates (before the vector gate), never accept one. |
| G3 | 6.2.5 | If more than one candidate passes the vector gate, run all passing candidates on 200 inputs generated from the types (seed derived from the key, recorded in the trail) and compare outputs; any disagreement returns a miss with reason `ambiguous`; if all agree return the one with the smallest bundle. |
| G4 | 6.1 | Responses: hit = bundle id, bundle version, root contract, code files, the parameter order of the stored contract, and the lookup trail; miss = trail plus reason in {`no_candidate`, `all_failed`, `ambiguous`, `not_eligible`}. The trail (key, candidates and how each was found, each gate result, cross-check result, verdict) is stored by Burrow. |
| G5 | 6.5 | Every miss is kept with its full contract, vectors and trail. |
| G6 | 5.3 | An adversarial catalog of near-twins (base62 vs base64url, ceil vs floor vs round, trim vs trim_left, stable vs unstable sort, more as found). A test requests each twin and asserts it never receives the other. False accepts must be exactly 0; any false accept fails the build. Hit rate tracked separately, no target. |
| G7 | 6.3 | Bundles: a stored function may call other stored functions; the unit returned is the root plus its helpers each pinned by version; the bundle version is a hash over the root code and every helper's pinned version; only the root is verified against the requester's vectors; eligibility widens to "stdlib or pinned Burrow functions"; the catalog rejects dependency cycles; Burrow does not search for compositions. |
| G8 | 6.4 | Store carries contract, code, vectors and provenance (project, run id, leaf id); stored only if eligible, passed every gate, and its tests are expressible as vectors. |
| G9 | 6.1, 3.5 | Lookup may name an exact `burrow=` version with `pin=`; that candidate still goes through the whole gate. |
| G10 | 4, 10.3 | Burrow confirms contract field names, the effects vocabulary, trait and failure spelling rules, and the neutral type spelling, so the GopherMind adapter can be built. |

## What exists today

| Area | Today | Gap |
|---|---|---|
| Lookup request | `{contract}` only (`POST /v1/lookup`). | G1: no requester vectors. |
| Acceptance | Exact key serves the stored verified body (verified against the STORED suite). Similar search: embedding top 3, then a qwen verifier (constrained JSON, zero false positives required) decides, and the stored body is served. | G1, G2: the model decides on the similar path; the requester's vectors are never run. |
| Multiple candidates | First verified candidate wins. | G3: no cross-check. |
| Trail and miss log | Considered keys are returned; nothing stored. | G4, G5. |
| Adversarial tests | Labelled pairs for the verifier (34 pairs, 0 false positives); no near-twin function catalog. | G6. |
| Bundles | None. A body is one file, stdlib only; lint forbids other imports. | G7: needs helper imports, pinning, bundle version, cycle check, a multi-file sandbox harness. |
| Store | Contract, body, vectors; no provenance. Origin is the HTTP origin. | G8: provenance fields; "tests expressible as vectors" is already true (vectors are the only tests). |
| Pinned lookup | Not supported. | G9. |
| Names | Contract JSON: `verb`, `object`, `inputs` (`{name,type}`), `outputs` (list of type strings, unnamed), `effects`, `traits`, `failures`. Effects: network, fs, db, clock, random, env, process. | G10: confirm to the Gopher session; note the vocabulary differences (see below). |

## Differences the adapter must handle (to confirm to the Gopher session, G10)

- Gopher `effects`: `db, net, fs, clock, rand, env, proc`. Burrow: `db, network, fs, clock, random, env, process`. Mapping: net->network, rand->random, proc->process. Only `none` (empty list) is eligible, so the mapping matters only for rejection messages.
- Gopher `out=` is a named record; Burrow `outputs` is an ordered list of unnamed type strings. Output order matters in Burrow's stored contract (callers must use the stored order); the intent key sorts outputs, so differently ordered outputs give the same key. The adapter maps by type and position of the stored contract.
- Burrow input names are part of the contract but not of the key. Parameters are matched by name by the caller using the stored contract's order.
- Type spelling is the same neutral grammar as Gopher's section 3.2 (`string, int64, float64, bool, bytes, list<T>, map<string,V>, optional<T>, record{name:T,...}`), canonicalised by Burrow (`Type.Key()` sorts record fields; depth <= 32, length <= 1 KiB). Burrow also rejects `timestamp`, `decimal`, `enum` today (reserved).
- Traits and failures are free-form single-line strings in Burrow's contract (traits <= 5, lowercase, <= 8 words, no commas in the seed library; failures are names, `invalid_input` in the seed library). The shared spec's "identifier list" is stricter than Burrow requires and compatible with it.

## Conflicts between the spec and current Burrow rules, with rulings

1. **Requester vectors vs stored suite.** Today the stored suite is the single source of truth and is write-once. Under the spec the requester's vectors decide acceptance; the stored suite still gates storing (a function must pass its own suite to be stored and to be a candidate) but is not used for acceptance. Ruling: keep the stored-suite requirement for candidates (a candidate must be verified), add the requester gate on top. Cost if wrong: none for precision (strictly more checks).
2. **Low-trust and unconfirmed suites (Phase 4d).** A function whose only verified rendering passed a model-proposed (unconfirmed) suite is never served. Ruling: unchanged. The requester's vectors do not unlock it, because precision relative to the requester does not imply the function is correct for others, and the library trust model stays conservative. Revisit when GopherMind has real usage.
3. **Similar search with the qwen verifier.** Today a verified similar candidate is returned. Ruling: the verifier becomes a filter only (G2). A similar candidate is returned only if it passes the requester's vectors. Consequence: a similar lookup without vectors can never hit (miss with reason `no_candidate` or `all_failed`); the existing no-vector lookup stays for exact key (backward compatible with the earlier agreed GopherMind contract) and is marked "legacy: not the 100% path" in the response.
4. **Cross-check size and generator.** 200 inputs generated from the types, deterministic from a seed derived from the key. Ruling: implement a type-driven generator (edge values from spec 5.2 plus random fill) in Go, the harness protocol unchanged (vectors are just inputs; outputs are compared across candidates, not against expectations).
5. **Bundles and the single-file harness.** Needs a multi-file Go harness: helpers are separate stored functions with pinned versions, compiled into one package in the sandbox. Ruling: Phase 4h, after the gate (Phase 4g) is live, because the gate and the adversarial catalog deliver the precision guarantee and bundles only widen recall.

## Work (added to docs/GOAL.md "Shared spec" section)

- Step 0 (now): reply to the Gopher session with the G10 confirmation (this document's "Differences" section).
- Phase 4g, the gate: G1, G2, G3, G4, G5, G6, G8, G9, with `POST /v1/lookup` extended (additive, backward compatible), the adversarial catalog test, the 200-input generator, trail storage and the miss log (migration 0007), Go client update (Phase 4e client gets `LookupWithVectors`), api.md, conformance additions, review at each boundary, live proof.
- Phase 4h, bundles: G7.
- Library seeding (Phase 4f) continues in parallel because the adversarial catalog and the gate need real functions to run against; seeded functions must satisfy the spec's 5.2 edge-vector expectations only for requester vectors, not for stored suites.
