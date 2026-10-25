package client

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
)

var (
	hex64   = regexp.MustCompile(`^[0-9a-f]{64}$`)
	hex16   = regexp.MustCompile(`^[0-9a-f]{16}$`)
	id32    = regexp.MustCompile(`^[0-9a-f]{32}$`)
	keyRe   = regexp.MustCompile(`^.+@[0-9a-f]{12}$`)
	classRe = regexp.MustCompile(`^[a-z_]{1,64}$`)
	// bundleIDRe and bundleVersionRe are the server's pin formats (gate.ParsePin).
	bundleIDRe      = regexp.MustCompile(`^[a-z][a-z0-9_]*(/[a-z][a-z0-9_]*)+@[0-9a-f]{64}$`)
	bundleVersionRe = regexp.MustCompile(`^bv1-[0-9a-f]{64}$`)
	// provNameRe is project and leaf_id, provRunRe is run_id (docs/api.md, provenance).
	provNameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
	provRunRe  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,63}$`)
)

// validator is a response type that checks the rules of docs/api.md after decoding. Reasons name fields, never
// values, because they end up in a ProtocolError.
type validator interface{ validate() error }

func bad(format string, a ...any) error { return fmt.Errorf(format, a...) }

func (r *Rendering) validate() error {
	switch {
	case r.Lang == "":
		return bad("rendering.lang is empty")
	case r.Version < 1:
		return bad("rendering.version is below 1")
	case r.Body == "":
		return bad("rendering.body is empty")
	case !hex64.MatchString(r.BehaviorHash):
		return bad("rendering.behavior_hash is not 64 lowercase hex characters")
	case !hex64.MatchString(r.ContentHash):
		return bad("rendering.content_hash is not 64 lowercase hex characters")
	case r.VerifiedAt.IsZero():
		return bad("rendering.verified_at is zero")
	}
	return nil
}

func (r *LookupResult) validate() error {
	if !slices.Contains([]string{"exact", "similar", "none"}, r.Outcome) {
		return bad("outcome is not exact, similar or none")
	}
	if r.Considered == nil {
		return bad("considered is null")
	}
	if r.Outcome == "none" {
		if r.Key != nil || r.Contract != nil || r.Rendering != nil {
			return bad("outcome none carries key, contract or rendering")
		}
	} else {
		if r.Key == nil || !keyRe.MatchString(*r.Key) {
			return bad("key is missing or malformed for a hit")
		}
		if r.Contract == nil {
			return bad("contract is null for a hit")
		}
	}
	if r.AwaitingConfirmation && r.Rendering != nil {
		return bad("awaiting_confirmation with a rendering")
	}
	if r.Rendering != nil {
		return r.Rendering.validate()
	}
	return nil
}

// legacyLookup is the decode target of Lookup: the full lookup wire shape, whose gate fields must be null.
type legacyLookup GateResult

func (r *legacyLookup) validate() error {
	switch {
	case r.Gate != "legacy":
		return bad("gate is not legacy")
	case r.Result != nil || r.Reason != nil || r.Bundle != nil || r.Trail != nil:
		return bad("legacy answer carries result, reason, bundle or trail")
	case r.Outcome == "similar":
		return bad("legacy answer is similar")
	case len(r.Considered) != 0:
		return bad("legacy answer has considered entries")
	}
	return r.LookupResult.validate()
}

// gateReply is the decode target of LookupWithVectors; nIn and nOut are the requester's input and output counts.
type gateReply struct {
	GateResult
	nIn, nOut int
}

var (
	missReasons = []string{"not_eligible", "no_candidate", "all_failed", "ambiguous"}
	foundBy     = []string{"exact", "embedding", "pinned"}
	typeGates   = []string{"pass", "signature", "effects", "failures", "params", "skipped"}
	prefilters  = []string{"skipped", "pass", "reject", "error"}
	gateStatus  = []string{"pass", "fail", "error", "skipped"}
	gateErrors  = []string{"timeout", "sandbox", "compile", "harness", "budget"}
	crossStatus = []string{"agree", "disagree", "error"}
	hitRules    = []string{"only_pass", "exact_preferred", "smallest_bundle"}
)

func (r *gateReply) validate() error {
	g := &r.GateResult
	switch {
	case g.Gate != "vectors":
		return bad("gate is not vectors")
	case g.Result == nil || (*g.Result != "hit" && *g.Result != "miss"):
		return bad("result is not hit or miss")
	case g.Trail == nil:
		return bad("trail is null")
	case g.Considered == nil:
		return bad("considered is null")
	}
	if err := g.Trail.validate(*g.Result, g.Reason); err != nil {
		return err
	}
	if len(g.Considered) != len(g.Trail.Candidates) {
		return bad("considered does not list the trail candidates")
	}
	for i, c := range g.Trail.Candidates {
		if g.Considered[i] != c.Key {
			return bad("considered does not list the trail candidates")
		}
	}
	if *g.Result == "miss" {
		switch {
		case g.Reason == nil || !slices.Contains(missReasons, *g.Reason):
			return bad("reason is not a miss reason")
		case g.Bundle != nil:
			return bad("bundle on a miss")
		case g.Outcome != "none" || g.Key != nil || g.Contract != nil || g.Rendering != nil:
			return bad("miss carries outcome, key, contract or rendering")
		case g.Eligible != (*g.Reason != "not_eligible"):
			return bad("eligible must be false exactly for not_eligible")
		}
		return nil
	}
	switch {
	case g.Reason != nil:
		return bad("reason on a hit")
	case g.Bundle == nil:
		return bad("bundle is null for a hit")
	case g.Outcome != "exact" && g.Outcome != "similar":
		return bad("outcome is not exact or similar for a hit")
	case !g.Eligible:
		return bad("hit is not eligible")
	case g.Key == nil || *g.Key != g.Bundle.Root.Key:
		return bad("key is not the bundle root key")
	case g.Contract == nil:
		return bad("contract is null for a hit")
	case g.Rendering == nil:
		return bad("rendering is null for a hit")
	}
	if err := g.Rendering.validate(); err != nil {
		return err
	}
	if g.Rendering.Lang != "go" || g.Rendering.Version != g.Bundle.Root.RenderingVersion ||
		g.Rendering.ContentHash != g.Bundle.Root.ContentHash || g.Rendering.BehaviorHash != g.Bundle.Root.BehaviorHash {
		return bad("rendering differs from bundle.root (lang, version, behavior_hash or content_hash)")
	}
	return g.Bundle.validate(r.nIn, r.nOut)
}

// validate checks the trail against the answer's result and reason.
func (t *Trail) validate(result string, reason *string) error {
	switch {
	case t.ID <= 0:
		return bad("trail.id is not positive")
	case !hex16.MatchString(t.RequestID):
		return bad("trail.request_id is not 16 lowercase hex characters")
	case !keyRe.MatchString(t.Key):
		return bad("trail.key is malformed")
	case !hex64.MatchString(t.KeyHash):
		return bad("trail.key_hash is not 64 lowercase hex characters")
	case !slices.Contains([]string{"used", "skipped", "unavailable"}, t.Embedding):
		return bad("trail.embedding is not used, skipped or unavailable")
	case t.Candidates == nil:
		return bad("trail.candidates is null")
	case t.Verdict.Result != result || !equalPtr(t.Verdict.Reason, reason):
		return bad("trail.verdict does not match result and reason")
	case result == "hit" && (t.Verdict.Chosen == nil || t.Verdict.Rule == nil || !slices.Contains(hitRules, *t.Verdict.Rule)):
		return bad("trail.verdict of a hit lacks chosen or a known rule")
	case result == "miss" && (t.Verdict.Chosen != nil || t.Verdict.Rule != nil):
		return bad("trail.verdict of a miss has chosen or rule")
	}
	if p := t.Pinned; p != nil && (!bundleIDRe.MatchString(p.ID) || !bundleVersionRe.MatchString(p.Version)) {
		return bad("trail.pinned id or version is malformed")
	}
	for _, c := range t.Candidates {
		v := c.VectorGate
		switch {
		case !keyRe.MatchString(c.Key):
			return bad("trail.candidates key is malformed")
		case !slices.Contains(foundBy, c.FoundBy):
			return bad("trail.candidates found_by is not exact, embedding or pinned")
		case !slices.Contains(typeGates, c.TypeGate):
			return bad("trail.candidates type_gate is unknown")
		case !slices.Contains(prefilters, c.Prefilter):
			return bad("trail.candidates prefilter is unknown")
		case !slices.Contains(gateStatus, v.Status):
			return bad("trail.candidates vector_gate.status is unknown")
		case v.Error != nil && !slices.Contains(gateErrors, *v.Error):
			return bad("trail.candidates vector_gate.error is unknown")
		case (v.Status == "pass") != (c.BundleVersion != nil) || (c.BundleVersion == nil) != (c.BodyBytes == nil):
			return bad("trail.candidates bundle_version and body_bytes must be set exactly for a pass")
		case c.BundleVersion != nil && !bundleVersionRe.MatchString(*c.BundleVersion):
			return bad("trail.candidates bundle_version is malformed")
		}
	}
	if x := t.CrossCheck; x != nil {
		switch {
		case !slices.Contains(crossStatus, x.Status):
			return bad("trail.cross_check.status is not agree, disagree or error")
		case x.Candidates == nil:
			return bad("trail.cross_check.candidates is null")
		case x.Error != nil && !slices.Contains(gateErrors, *x.Error):
			return bad("trail.cross_check.error is unknown")
		}
	}
	return nil
}

func equalPtr(a, b *string) bool { return (a == nil && b == nil) || (a != nil && b != nil && *a == *b) }

// validate checks a hit's bundle; nIn and nOut are the requester's input and output counts.
func (b *Bundle) validate(nIn, nOut int) error {
	switch {
	case !bundleIDRe.MatchString(b.ID):
		return bad("bundle.id is malformed")
	case !bundleVersionRe.MatchString(b.Version):
		return bad("bundle.version is not bv1- and 64 lowercase hex characters")
	case !keyRe.MatchString(b.Root.Key):
		return bad("bundle.root.key is malformed")
	case b.Root.Contract == nil:
		return bad("bundle.root.contract is null")
	case b.Root.Lang != "go":
		return bad("bundle.root.lang is not go")
	case b.Root.RenderingVersion < 1:
		return bad("bundle.root.rendering_version is below 1")
	case !hex64.MatchString(b.Root.BehaviorHash):
		return bad("bundle.root.behavior_hash is not 64 lowercase hex characters")
	case !hex64.MatchString(b.Root.ContentHash):
		return bad("bundle.root.content_hash is not 64 lowercase hex characters")
	case len(b.Files) == 0:
		return bad("bundle.files is empty")
	case len(b.Helpers) != 0:
		return bad("bundle.helpers is not empty (this client knows bundles without helpers only)")
	}
	roots, paths := 0, map[string]bool{}
	for _, f := range b.Files {
		switch {
		case f.Path == "" || paths[f.Path]:
			return bad("bundle.files path is empty or repeated")
		case f.Role != "root" && f.Role != "glue":
			return bad("bundle.files role is not root or glue")
		case f.Content == "":
			return bad("bundle.files content is empty")
		}
		paths[f.Path] = true
		if f.Role == "root" {
			roots++
		}
	}
	if roots != 1 {
		return bad("bundle.files does not have exactly one root file")
	}
	stored := b.Root.Contract.Inputs
	if len(b.ParamOrder) != len(stored) {
		return bad("bundle.param_order is not the stored input order")
	}
	for i, p := range stored {
		if b.ParamOrder[i] != p.Name {
			return bad("bundle.param_order is not the stored input order")
		}
	}
	if len(stored) != nIn || !permutation(b.InputMap, nIn) {
		return bad("bundle.input_map is not a permutation of the requester's input indexes")
	}
	if len(b.Root.Contract.Outputs) != nOut || !permutation(b.OutputMap, nOut) {
		return bad("bundle.output_map is not a permutation of the requester's output indexes")
	}
	return nil
}

// permutation reports whether m holds each of 0 to n-1 exactly once.
func permutation(m []int, n int) bool {
	if len(m) != n {
		return false
	}
	seen := make([]bool, n)
	for _, v := range m {
		if v < 0 || v >= n || seen[v] {
			return false
		}
		seen[v] = true
	}
	return true
}

// validate checks an echoed provenance; field names the JSON path for the reason.
func (p *Provenance) validate(field string) error {
	if p == nil {
		return nil
	}
	if !provNameRe.MatchString(p.Project) || !provRunRe.MatchString(p.RunID) || !provNameRe.MatchString(p.LeafID) {
		return bad("%s has a malformed project, run_id or leaf_id", field)
	}
	return nil
}

func (r *StoreResult) validate() error {
	if err := r.Provenance.validate("provenance"); err != nil {
		return err
	}
	switch {
	case !keyRe.MatchString(r.Key):
		return bad("key is malformed")
	case r.Status != "verified" && r.Status != "candidate":
		return bad("status is not verified or candidate")
	case r.Version < 1:
		return bad("version is below 1")
	case r.Failures == nil:
		return bad("failures is null")
	case len(r.Failures) > 10:
		return bad("failures has more than 10 entries")
	case r.Served && r.Status != "verified":
		return bad("served without status verified")
	}
	return nil
}

func (r *FunctionResult) validate() error {
	if !keyRe.MatchString(r.Key) {
		return bad("key is malformed")
	}
	if r.Provenance == nil {
		return bad("provenance is null")
	}
	if len(r.Provenance) > 20 {
		return bad("provenance has more than 20 entries")
	}
	for _, p := range r.Provenance {
		if err := (&Provenance{p.Project, p.RunID, p.LeafID}).validate("provenance"); err != nil {
			return err
		}
		if p.RecordedAt.IsZero() {
			return bad("provenance recorded_at is zero")
		}
	}
	if r.Rendering == nil {
		return bad("rendering is null")
	}
	return r.Rendering.validate()
}

// normalize turns a nil vector Input, which the decoder accepts from "input":null, into an empty list.
func (r *VectorsResult) normalize() {
	for i := range r.Vectors {
		if r.Vectors[i].Input == nil {
			r.Vectors[i].Input = []json.RawMessage{}
		}
	}
}

func (r *VectorsResult) validate() error {
	switch {
	case !keyRe.MatchString(r.Key):
		return bad("key is malformed")
	case len(r.Vectors) == 0:
		return bad("vectors is empty")
	case r.Source != "caller" && r.Source != "model":
		return bad("source is not caller or model")
	case !hex64.MatchString(r.SuiteSHA256):
		return bad("suite_sha256 is not 64 lowercase hex characters")
	case r.Source == "caller" && !r.Confirmed:
		return bad("caller vectors are not confirmed")
	}
	return nil
}

func (r *ConfirmResult) validate() error {
	switch {
	case !keyRe.MatchString(r.Key):
		return bad("key is malformed")
	case r.Source != "caller" && r.Source != "model":
		return bad("source is not caller or model")
	case !r.Confirmed:
		return bad("confirmed is false")
	}
	return nil
}

func (r *BuildStart) validate() error {
	if !slices.Contains([]string{"queued", "running", "verified", "failed"}, r.Status) {
		return bad("status is not queued, running, verified or failed")
	}
	if r.Status == "verified" {
		if r.ID != nil {
			return bad("verified with an id")
		}
		if r.Rendering == nil {
			return bad("verified without a rendering")
		}
		return r.Rendering.validate()
	}
	if r.ID == nil || !id32.MatchString(*r.ID) {
		return bad("id is missing or malformed")
	}
	if r.Rendering != nil {
		return bad("rendering on a status other than verified")
	}
	return nil
}

func (r *GenerateStart) validate() error {
	if err := r.Provenance.validate("provenance"); err != nil {
		return err
	}
	switch {
	case r.Kind != "generate":
		return bad("kind is not generate")
	case r.Lang != "go":
		return bad("lang is not go")
	case !slices.Contains([]string{"queued", "running", "verified", "unconfirmed", "failed"}, r.Status):
		return bad("status is not a generate status")
	case r.VectorsSource != nil && *r.VectorsSource != "caller" && *r.VectorsSource != "model":
		return bad("vectors_source is not caller or model")
	}
	if r.Status == "verified" {
		if r.ID != nil {
			return bad("verified with an id")
		}
		if r.Rendering == nil {
			return bad("verified without a rendering")
		}
		return r.Rendering.validate()
	}
	if r.Rendering != nil {
		return bad("rendering on a status other than verified")
	}
	if (r.Status == "queued" || r.Status == "running") && (r.ID == nil || !id32.MatchString(*r.ID)) {
		return bad("id is missing or malformed")
	}
	return nil
}

func (r *BuildStatus) validate() error {
	if err := r.Provenance.validate("provenance"); err != nil {
		return err
	}
	switch {
	case !id32.MatchString(r.ID):
		return bad("id is malformed")
	case !slices.Contains([]string{"queued", "running", "verified", "unconfirmed", "failed"}, r.Status):
		return bad("status is not a build status")
	case r.Kind != "translate" && r.Kind != "generate":
		return bad("kind is not translate or generate")
	case r.Status == "unconfirmed" && r.Kind != "generate":
		return bad("unconfirmed on a translate build")
	case r.Attempts < 0 || r.Attempts > 4:
		return bad("attempts is outside 0 to 4")
	case r.History == nil:
		return bad("history is null")
	}
	if (r.Status == "failed") != (r.Error != nil) {
		return bad("error must be present exactly when failed")
	}
	if r.Error != nil && !classRe.MatchString(r.Error.Class) {
		return bad("error.class is malformed")
	}
	running := r.Status == "queued" || r.Status == "running"
	if running != (r.FinishedAt == nil) {
		return bad("finished_at must be null exactly when queued or running")
	}
	if r.Kind == "translate" && (r.VectorsSource != nil || r.VectorsProposed != nil || r.VectorsAccepted != nil || r.Correlation != nil) {
		return bad("translate build carries generate fields")
	}
	if r.Rendering != nil {
		if r.Status != "verified" && r.Status != "unconfirmed" {
			return bad("rendering on a status other than verified or unconfirmed")
		}
		return r.Rendering.validate()
	}
	return nil
}

var errNotPointer = errors.New("decodeStrict needs a pointer to a struct")
