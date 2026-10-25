package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/TeamGopher/burrow/seed"
)

// seedStaging is where authors write vectors.json before bodies exist.
const seedStaging = ".superpowers/sdd/2026-10-25-phase-4f-library-seeding/staging"

// briefNaming is the naming scheme section of the Phase 4f plan. VERBS and
// DOMAINS are replaced by the lists in package seed, so the text cannot drift.
const briefNaming = `Naming scheme (controlled vocabulary)

- Verb: one of VERBS. Each verb is already canonical, so the key path shows it as written. Banned because the
  synonym map rewrites them or they are ambiguous: Add, Map, Check, Verify, Encode, Decode, Generate, Make.
  Meanings: Validate is a predicate returning bool with no failures; Parse turns text into a value and declares
  invalid_input; Format turns a value into text; Convert changes the form of text; Compute derives a value by a
  stated formula; Create builds an identifier from supplied entropy.
- Object: exactly two PascalCase segments <Domain>.<Aspect>. Domains: DOMAINS. String is a single-line value,
  Text is prose.
- Inputs: lowercase snake_case identifiers, fixed by library/catalog.json.
- Failures: only invalid_input, and only where the spec says so.
- Traits: 1 to 5, lowercase, at most 8 words each, no commas, each naming one caller-visible decision (rounding
  mode, padding, case, unit). Every behavior a caller could rely on must appear as a trait.
- Directory: library/<key path> where the key path is the contract's intent key path.
`

// briefVectorRules is the vector rules paragraph of the Phase 4f plan.
const briefVectorRules = `Vector rules

6 to 30 vectors; at least 1 happy and 1 edge; at least 2 failure vectors when the contract declares failures;
at least 1 vector with a non-ASCII input string when any input contains a string type; names unique, lowercase,
descriptive; integers within 2^53 in magnitude; floats written as decimal literals whose nearest float64 is the
intended value; every expected value follows from the spec line or a trait, never from an implementation guess;
boundary values on both sides of every threshold in the spec.
`

const briefAuthor = `ROLE: author. You write contract.json and vectors.json for the function below. You never see a body or a mutant.

Rules:
- Read only this brief and the files it names. Do not open body.go.txt or mutant.go.txt anywhere, and do not read
  another author's vectors for the same function.
- Write the contract to %CONTRACT% . Its verb, object, input names and types (in order), outputs and failures must
  equal the catalog row; effects is empty; traits follow the naming scheme.
- Write the vectors to %VECTORS% (the staging path, not the library).
- Compute every expected value by hand reasoning from the spec line, never by running code.
- Your report is at most 15 lines and lists every file you read.

Catalog row:
%ROW%

`

const briefImplementer = `ROLE: implementer. You write body.go.txt and mutant.go.txt for the function below from its contract alone.
You never see vectors.

Rules:
- Read only this brief and the files it names. Reading any vectors.json, or anything under %STAGING%, voids the round
  for this function.
- Write the body to %BODY% and the mutant to %MUTANT% .
- The mutant is the real body with one plausible bug (an off by one boundary, a flipped comparison, a dropped edge
  case, a wrong constant) changing 1 to 3 lines.
- Both files must pass the generated-body rules in the conventions below.
- No package-level var declarations at all (single, grouped or "var _ ="): use const, type and func only, and
  keep every variable local to a function. The seed check rejects the file otherwise.
- Your report lists every file you read.

Path: %PATH%

Contract:
%CONTRACT%

Spec line:
%SPEC%

Conventions:
%CONVENTIONS%
`

const briefAdjudicator = `ROLE: adjudicator. You see everything for the function below and settle a disagreement between the vectors and the
body. Decide exactly one verdict and record why:
- vector_wrong: fix the vector; the reason cites the spec words.
- body_wrong: describe the violated rule in one paragraph, quoting the spec or a trait, without expected values; a
  fresh implementer fixes the body (after 2 such rounds you may write the fix, recorded as body_written_by_adjudicator).
- spec_ambiguous: both readings are defensible; tighten the trait and the spec line in catalog.json, then the vector
  and the body are re-derived by fresh agents.
- mutant_equivalent: the mutant does not change behavior under the spec; the implementer writes a new mutant.
- suite_weak: a surviving non-equivalent mutant; add a vector derived from the spec, recorded.
Three adjudication rounds without a pass drop the function.

Path: %PATH%

Catalog row:
%ROW%

FAILING VECTORS:
%FAILING%

contract.json:
%CONTRACT%

vectors.json:
%VECTORS%

body.go.txt:
%BODY%

mutant.go.txt:
%MUTANT%
`

// namingScheme is briefNaming with the vocabulary lists filled in.
func namingScheme() string {
	r := strings.NewReplacer("VERBS", strings.Join(seed.Verbs, ", "), "DOMAINS", strings.Join(seed.Domains, ", "))
	return r.Replace(briefNaming)
}

// briefRow is the catalog row shown to a role: signature and spec only, without
// the tier, batch, calibration mark or dropped reason.
func briefRow(f seed.Function) ([]byte, error) {
	return json.MarshalIndent(struct {
		Path     string       `json:"path"`
		Verb     string       `json:"verb"`
		Object   string       `json:"object"`
		Inputs   []seed.Input `json:"inputs"`
		Outputs  []string     `json:"outputs"`
		Failures []string     `json:"failures"`
		Spec     string       `json:"spec"`
	}{f.Path, f.Verb, f.Object, f.Inputs, f.Outputs, f.Failures, f.Spec}, "", "  ")
}

// readFailing returns the failing vector lines the controller put in
// <staging>/<path>/failing.txt. An adjudicator brief without them is refused.
func readFailing(path string) (string, error) {
	file := filepath.Join(filepath.FromSlash(seedStaging), filepath.FromSlash(path), "failing.txt")
	b, err := os.ReadFile(file)
	if err != nil {
		return "", fmt.Errorf("%s: adjudicator brief needs the failing vector lines in %s: %w", path, filepath.ToSlash(file), err)
	}
	if strings.TrimSpace(string(b)) == "" {
		return "", fmt.Errorf("%s: %s is empty", path, filepath.ToSlash(file))
	}
	return strings.TrimRight(string(b), "\n"), nil
}
