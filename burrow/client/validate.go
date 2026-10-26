package client

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"github.com/TeamGopher/burrow/contract"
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
	return checkPins("rendering", r.Helpers, r.BundleVersion)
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

// gateReply is the decode target of LookupWithVectors; want is the requester's contract.
type gateReply struct {
	GateResult
	want contract.Contract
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
	b := g.Bundle
	switch {
	case g.Rendering.ContentHash != b.Root.ContentHash:
		return bad("rendering.content_hash differs from bundle.root.content_hash")
	case g.Rendering.Lang != "go" || g.Rendering.Version != b.Root.RenderingVersion || g.Rendering.BehaviorHash != b.Root.BehaviorHash:
		return bad("rendering differs from bundle.root (lang, version or behavior_hash)")
	case b.Root.Contract == nil || !reflect.DeepEqual(*g.Contract, *b.Root.Contract):
		return bad("contract differs from bundle.root.contract")
	}
	if err := b.validate(r.want); err != nil {
		return err
	}
	if b.Files[0].Content != g.Rendering.Body {
		return bad("bundle root file content differs from rendering.body")
	}
	if len(b.Helpers) == 0 {
		if g.Rendering.Helpers != nil || g.Rendering.BundleVersion != "" {
			return bad("rendering carries helpers or bundle_version for a bundle without helpers")
		}
	} else {
		var direct []HelperRef
		for _, h := range b.Helpers {
			if h.Direct {
				direct = append(direct, HelperRef{h.ID, h.Version})
			}
		}
		if !slices.Equal(g.Rendering.Helpers, direct) {
			return bad("rendering.helpers is not the direct helpers of the bundle")
		}
		if g.Rendering.BundleVersion != b.Version {
			return bad("rendering.bundle_version differs from bundle.version")
		}
	}
	// The winner is a trail candidate that passed the vector gate with this bundle's version (gate/engine.go finish).
	chosen := *g.Trail.Verdict.Chosen
	if chosen != b.Root.Key || !slices.ContainsFunc(g.Trail.Candidates, func(c TrailCandidate) bool {
		return c.Key == chosen && c.VectorGate.Status == "pass" && c.BundleVersion != nil && *c.BundleVersion == b.Version
	}) {
		return bad("trail has no passing candidate that is verdict.chosen, bundle.root.key and bundle.version")
	}
	return nil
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
	if result == "miss" && reason != nil {
		if err := t.missAgrees(*reason); err != nil {
			return err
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

// missAgrees checks the candidates against a miss reason, by the rules of gate/engine.go: not_eligible returns
// before any candidate is nominated; no_candidate is a miss with nothing reaching a vector gate verdict; all_failed has
// no pass and at least one fail or error; ambiguous has at least one pass (one pass with an undecided candidate, or
// passes that the cross-check did not show to agree).
func (t *Trail) missAgrees(reason string) error {
	has := func(status ...string) bool {
		return slices.ContainsFunc(t.Candidates, func(c TrailCandidate) bool { return slices.Contains(status, c.VectorGate.Status) })
	}
	switch {
	case reason == "not_eligible" && len(t.Candidates) != 0:
		return bad("trail of a not_eligible miss has candidates")
	case reason == "no_candidate" && has("pass"):
		return bad("trail of a no_candidate miss has a passing candidate")
	case reason == "all_failed" && !has("fail", "error"):
		return bad("trail of an all_failed miss has no failed or erroring candidate")
	case reason == "ambiguous" && !has("pass"):
		return bad("trail of an ambiguous miss has no passing candidate")
	}
	return nil
}

// bundleVersion is gate.BundleVersion for a bundle without helpers: "bv1-" and the lowercase hex sha256 of
// "burrow-bundle/v1\nroot go <content hash>\n".
func bundleVersion(contentHash string) string {
	sum := sha256.Sum256([]byte("burrow-bundle/v1\nroot go " + contentHash + "\n"))
	return "bv1-" + hex.EncodeToString(sum[:])
}

// maxBundlePath is the longest bundle file path the client accepts.
const maxBundlePath = 64

// plainGoFile reports whether p is safe to write as a file name inside a directory: a base name ending in .go, at
// most 64 bytes, without separators, NUL or other control characters.
func plainGoFile(p string) bool {
	return p != "" && p != "." && p != ".." && len(p) <= maxBundlePath && strings.HasSuffix(p, ".go") &&
		!strings.ContainsAny(p, "/\\") && !strings.ContainsFunc(p, unicode.IsControl)
}

func equalPtr(a, b *string) bool { return (a == nil && b == nil) || (a != nil && b != nil && *a == *b) }

// validate checks a hit's bundle against want, the requester's contract.
func (b *Bundle) validate(want contract.Contract) error {
	nIn, nOut := len(want.Inputs), len(want.Outputs)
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
	case len(b.Helpers) == 0 && b.Version != bundleVersion(b.Root.ContentHash):
		return bad("bundle.version is not the bv1 version of bundle.root.content_hash")
	case len(b.Files) == 0:
		return bad("bundle.files is empty")
	case b.Files[0].Role != "root":
		return bad("bundle.files[0] is not the root file")
	case sha256Hex(b.Files[0].Content) != b.Root.ContentHash:
		return bad("bundle.root.content_hash is not the sha256 of the root file")
	}
	rootVersion, err := b.checkHelpers()
	if err != nil {
		return err
	}
	if b.Version != rootVersion {
		return bad("bundle.version is not the bv1 version of bundle.root.content_hash and its direct helpers")
	}
	at := strings.LastIndexByte(b.Root.Key, '@') // keyRe guarantees one
	keyPath, keySuffix := b.Root.Key[:at], b.Root.Key[at+1:]
	if idPath, idHash, _ := strings.Cut(b.ID, "@"); idPath != keyPath || !strings.HasPrefix(idHash, keySuffix) {
		return bad("bundle.id is not the path of bundle.root.key with a hash starting with its suffix")
	}
	// The plain files are exactly what the server emits: the root as body.go and the glue as types.go. Everything
	// else is a helper file, at h/<hash>/body.go or types.go.
	roots, glues, paths := 0, 0, map[string]bool{}
	byHash := make(map[string]int, len(b.Helpers))
	for i, h := range b.Helpers {
		byHash[hashOfID(h.ID)] = i
	}
	for _, f := range b.Files {
		switch {
		case paths[f.Path]:
			return bad("bundle.files path is repeated")
		case f.Content == "":
			return bad("bundle.files content is empty")
		}
		paths[f.Path] = true
		if strings.Contains(f.Path, "/") {
			if err := b.checkHelperFile(f, byHash); err != nil {
				return err
			}
			continue
		}
		switch {
		case !plainGoFile(f.Path):
			return bad("bundle.files path is not a plain .go file name of at most 64 bytes")
		case f.Path == "body.go" && f.Role == "root":
			roots++
		case f.Path == "types.go" && f.Role == "glue":
			glues++
		case f.Path != "body.go" && f.Path != "types.go":
			return bad("bundle.files path is not body.go, types.go or a helper file")
		default:
			return bad("bundle.files role is not root for body.go and glue for types.go")
		}
	}
	if roots != 1 {
		return bad("bundle.files does not have exactly one root file body.go")
	}
	if glues != 1 {
		return bad("bundle.files does not have exactly one glue file types.go")
	}
	for _, h := range b.Helpers {
		hash := hashOfID(h.ID)
		if !paths["h/"+hash+"/body.go"] {
			return bad("bundle.files has no helper body file for every helper")
		}
		if !paths["h/"+hash+"/types.go"] {
			return bad("bundle.files has no helper_glue file for every helper")
		}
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
	// Stored input i is called with requester input InputMap[i], and stored output i is requester output
	// OutputMap[i], so each pair must have one type.
	for i, p := range stored {
		if !sameType(p.Type, want.Inputs[b.InputMap[i]].Type) {
			return bad("bundle.input_map pairs a stored input with a requester input of another input type")
		}
	}
	for i, o := range b.Root.Contract.Outputs {
		if !sameType(o, want.Outputs[b.OutputMap[i]]) {
			return bad("bundle.output_map pairs a stored output with a requester output of another output type")
		}
	}
	return b.checkGlue()
}

// sameType reports whether two contract types parse to the same canonical type.
func sameType(a, b string) bool {
	ta, err := contract.ParseType(a)
	if err != nil {
		return false
	}
	tb, err := contract.ParseType(b)
	return err == nil && ta.String() == tb.String()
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
	return checkPins("store result", r.Helpers, r.BundleVersion)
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
