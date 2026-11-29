package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"reflect"

	"github.com/TeamGopher/burrow/build"
	"github.com/TeamGopher/burrow/catalog"
	"github.com/TeamGopher/burrow/contract"
	"github.com/TeamGopher/burrow/plugin/gocode"
	"github.com/TeamGopher/burrow/vector"
)

const (
	// maxGenerateContractBytes bounds the contract a generate job writes code from.
	maxGenerateContractBytes = 16 << 10
)

// errGenerateRunning is returned by StartGenerate when the function has a
// generate job that has not ended and the request would change its vectors
// (or the job has no stored suite yet to compare against). The HTTP layer
// answers 409.
var errGenerateRunning = errors.New("a generate job for this function is running; retry when it ends")

// errSuiteDigest wraps catalog.ErrSuiteDigest for ConfirmVectors; the HTTP
// layer answers 409.
var errSuiteDigest = fmt.Errorf("stored vectors differ from suite_sha256; fetch them again: %w", catalog.ErrSuiteDigest)

// GenerateInput is a request to write a Go body from a contract. Vectors nil
// means none supplied: Burrow proposes them. Provenance, when set, is stored
// on the job and recorded for the rendering the job stores.
type GenerateInput struct {
	Contract    contract.Contract
	Vectors     vector.Suite
	Lang        string
	Correlation string
	Provenance  *catalog.Provenance
}

// GenerateStartInfo is the answer to StartGenerate. Status is queued,
// running, verified, unconfirmed or failed. ID is empty when a served
// rendering already exists. Rendering is set only for verified.
type GenerateStartInfo struct {
	ID, Key, Lang, Status, VectorsSource, Correlation string
	Rendering                                         *RenderingInfo
}

// ConfirmInfo is the answer to ConfirmVectors. Served is true when a
// rendering is served after the confirmation; Embedded is true when the
// function has an embedding for the current model.
type ConfirmInfo struct {
	Key, Source                 string
	Confirmed, Served, Embedded bool
}

func invalidf(format string, args ...any) error {
	return fmt.Errorf("%w: "+format, append([]any{ErrInvalid}, args...)...)
}

// validateGenerate checks a request before anything is written.
func validateGenerate(in GenerateInput) error {
	if in.Lang != "go" {
		return invalidf("only go can be generated")
	}
	c := in.Contract
	if err := c.Validate(); err != nil {
		return fmt.Errorf("%w: contract: %w", ErrInvalid, err)
	}
	if len(c.Effects) > 0 {
		return invalidf("contract has effects; only pure go functions can be generated")
	}
	if err := checkPromptSafe(c); err != nil {
		return err
	}
	if _, err := gocode.GeneratedConventions(c); err != nil {
		return invalidf("contract: %v", err)
	}
	if b, err := json.Marshal(c); err != nil || len(b) > maxGenerateContractBytes {
		return invalidf("contract too large to generate from")
	}
	if in.Vectors != nil {
		if len(in.Vectors) == 0 {
			return invalidf("vectors must not be empty; omit them to let burrow propose vectors")
		}
		if len(in.Vectors) > maxVectors {
			return invalidf("vectors must not exceed %d entries", maxVectors)
		}
		if err := in.Vectors.Validate(c); err != nil {
			return fmt.Errorf("%w: vectors: %w", ErrInvalid, err)
		}
	}
	if in.Correlation != "" && !catalog.CorrelationRE.MatchString(in.Correlation) {
		return invalidf("correlation must be 1 to 128 printable ascii characters without spaces")
	}
	if in.Provenance != nil {
		if err := in.Provenance.Validate(); err != nil {
			return fmt.Errorf("%w: %w", ErrInvalid, err)
		}
	}
	return nil
}

// sameSuite reports whether two suites are equal as JSON values, the way the
// database compares them: key order and whitespace are ignored and numbers are
// compared by exact value (1 equals 1.0; 9007199254740993 differs from
// 9007199254740992).
func sameSuite(a, b vector.Suite) (bool, error) {
	x, err := normSuite(a)
	if err != nil {
		return false, err
	}
	y, err := normSuite(b)
	if err != nil {
		return false, err
	}
	return reflect.DeepEqual(x, y), nil
}

func normSuite(s vector.Suite) (any, error) {
	raw, err := json.Marshal(s)
	if err != nil {
		return nil, err
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	return exactNumbers(v)
}

// exactNumbers replaces every json.Number by its canonical exact rational.
func exactNumbers(v any) (any, error) {
	switch t := v.(type) {
	case json.Number:
		r, ok := new(big.Rat).SetString(string(t))
		if !ok {
			return nil, fmt.Errorf("bad number")
		}
		return "n:" + r.String(), nil
	case []any:
		for i := range t {
			x, err := exactNumbers(t[i])
			if err != nil {
				return nil, err
			}
			t[i] = x
		}
	case map[string]any:
		for k := range t {
			x, err := exactNumbers(t[k])
			if err != nil {
				return nil, err
			}
			t[k] = x
		}
	}
	return v, nil
}

// generateConfigured reports whether the service can run generate jobs.
func (s *Service) generateConfigured() bool {
	if s.runner != nil {
		return true
	}
	return s.Builder != nil && s.Builder.Writer != nil
}

// StartGenerate starts writing a Go body for the contract. Validation comes
// first and writes nothing; every failure wraps ErrInvalid. Then, under the
// build lock: a generate job already waiting or running for the function
// returns its id and real status, unless the request carries vectors that
// differ from the stored suite (errGenerateRunning); a full queue answers
// with the served rendering if there is one, else errBuildsBusy; a function
// with a served rendering returns it with status verified and no id (and
// records the request's provenance on that version, source generate); one
// waiting for its vectors to be confirmed returns status unconfirmed, the
// latest unconfirmed job id and no rendering; otherwise a job is queued. At
// most one generate job exists per function, so a failed job is followed by a
// new one. The job runs on the worker started by StartBuilds.
func (s *Service) StartGenerate(ctx context.Context, in GenerateInput) (GenerateStartInfo, error) {
	if err := validateGenerate(in); err != nil {
		return GenerateStartInfo{}, err
	}
	if !s.generateConfigured() {
		return GenerateStartInfo{}, errBuildsNotConfigured
	}
	b := s.builder()
	k, err := in.Contract.Key()
	if err != nil {
		return GenerateStartInfo{}, fmt.Errorf("%w: contract: %w", ErrInvalid, err)
	}
	hash := k.Hash
	key := k.String()
	slot := hash + "/go"
	out := GenerateStartInfo{Key: key, Lang: "go", Status: "queued", Correlation: in.Correlation}

	// The lock spans PrepareGenerate so two requests for one function cannot
	// both create a job; the catalog refuses a second active job as well.
	s.bmu.Lock()
	defer s.bmu.Unlock()

	id, status, err := s.Catalog.ActiveBuild(ctx, hash, "generate")
	switch {
	case err == nil:
		orphan, err := s.failOrphan(ctx, slot, id)
		if err != nil {
			return GenerateStartInfo{}, err
		}
		if !orphan {
			return s.activeGenerate(ctx, in, hash, id, status, out)
		}
	case !errors.Is(err, catalog.ErrNotFound):
		return GenerateStartInfo{}, fmt.Errorf("find active generate: %w", err)
	}
	if id, ok := s.active[slot]; ok {
		// The row may already be finished while the slot is not yet released.
		return s.finishedGenerate(ctx, in, hash, id, out)
	}
	if len(s.active) >= maxBuilds {
		return s.fullQueue(ctx, in, hash, out)
	}
	start, err := b.PrepareGenerate(ctx, build.GenerateRequest{
		Contract: in.Contract, Vectors: in.Vectors, Origin: "http", Correlation: in.Correlation,
		Provenance: in.Provenance})
	switch {
	case errors.Is(err, catalog.ErrActiveBuild):
		return GenerateStartInfo{}, fmt.Errorf("%w: %w", errGenerateRunning, err)
	case err != nil:
		return GenerateStartInfo{}, err
	}
	out.VectorsSource = start.VectorsSource
	switch {
	case start.Served != nil:
		out.Status = "verified"
		if out.Rendering, err = s.renderingInfo(ctx, *start.Served); err != nil {
			return GenerateStartInfo{}, err
		}
		// The caller's provenance is recorded on the served version (validated above, idempotent), as a reused store
		// does. Full-queue and unconfirmed answers record none.
		if in.Provenance != nil {
			if err := s.Catalog.AddProvenance(ctx, hash, "go", start.Served.Version, *in.Provenance, "generate"); err != nil {
				return GenerateStartInfo{}, fmt.Errorf("generate provenance: %w", err)
			}
		}
		if in.Vectors != nil {
			// A resubmitted suite may have just confirmed the model suite and
			// served the body: embed it like a confirm does.
			s.embedDetached(hash)
		}
		return out, nil
	case start.Pending:
		return s.unconfirmed(ctx, hash, start.BuildID, out)
	}
	s.active[slot] = start.BuildID
	s.jobs <- buildJob{id: start.BuildID, slot: slot, kind: "generate"}
	out.ID = start.BuildID
	return out, nil
}

// fullQueue answers a request when the queue holds maxBuilds jobs. Only a new
// job is refused (429); a served or waiting function is answered without
// writing anything. Vectors that differ from the stored suite would be
// rejected or would replace it, which a read-only answer cannot do: that is a
// 409 when a rendering exists and a 429 when a new job would be needed.
func (s *Service) fullQueue(ctx context.Context, in GenerateInput, hash string, out GenerateStartInfo) (GenerateStartInfo, error) {
	same, haveSuite, err := s.sameVectors(ctx, in, hash)
	if err != nil {
		return GenerateStartInfo{}, err
	}
	differ := haveSuite && !same
	r, err := s.Catalog.VerifiedBody(ctx, hash, "go")
	switch {
	case err == nil:
		if differ {
			return GenerateStartInfo{}, fmt.Errorf("%w: full queue", catalog.ErrVectorsExist)
		}
		out.Status = "verified"
		if out.Rendering, err = s.renderingInfo(ctx, r); err != nil {
			return GenerateStartInfo{}, err
		}
		return out, nil
	case !errors.Is(err, catalog.ErrNotFound):
		return GenerateStartInfo{}, fmt.Errorf("load rendering: %w", err)
	}
	if _, err := s.Catalog.PendingBody(ctx, hash, "go"); err == nil {
		if differ {
			return GenerateStartInfo{}, fmt.Errorf("%w: full queue", catalog.ErrVectorsExist)
		}
		return s.unconfirmed(ctx, hash, "", out)
	} else if !errors.Is(err, catalog.ErrNotFound) {
		return GenerateStartInfo{}, fmt.Errorf("load pending: %w", err)
	}
	return GenerateStartInfo{}, errBuildsBusy
}

// unconfirmed answers a function whose body waits for its vectors to be
// confirmed: status unconfirmed, the id of the latest unconfirmed job (looked
// up when id is empty and none is known) and no rendering.
func (s *Service) unconfirmed(ctx context.Context, hash, id string, out GenerateStartInfo) (GenerateStartInfo, error) {
	if id == "" {
		l, err := s.Catalog.LatestBuild(ctx, hash, "go", "generate", "unconfirmed")
		if err != nil && !errors.Is(err, catalog.ErrNotFound) {
			return GenerateStartInfo{}, fmt.Errorf("find unconfirmed build: %w", err)
		}
		id = l
	}
	out.Status, out.ID = "unconfirmed", id
	if id != "" {
		bd, err := s.Catalog.GetBuild(ctx, id)
		if err != nil {
			return GenerateStartInfo{}, fmt.Errorf("load build: %w", err)
		}
		out.Correlation, out.VectorsSource = bd.Correlation, firstNonEmpty(bd.VectorsSource, out.VectorsSource)
	}
	if out.VectorsSource == "" {
		if info, err := s.Catalog.VectorsInfo(ctx, hash); err == nil {
			out.VectorsSource = info.Source
		}
	}
	return out, nil
}

// failOrphan fails a queued or running http-origin build whose slot this
// process does not hold: every live http job is in s.active, so such a row is
// left over from a crash. Rows of other origins belong to other processes and
// are left alone. It reports whether the row was failed (class interrupted).
func (s *Service) failOrphan(ctx context.Context, slot, id string) (bool, error) {
	if _, held := s.active[slot]; held {
		return false, nil
	}
	bd, err := s.Catalog.GetBuild(ctx, id)
	if err != nil {
		return false, fmt.Errorf("load build: %w", err)
	}
	if bd.Origin != "http" {
		return false, nil
	}
	if err := s.Catalog.FinishBuild(ctx, id, "failed", nil, "interrupted"); err != nil {
		return false, fmt.Errorf("fail orphan build: %w", err)
	}
	s.buildLog("build id=%s kind=generate failed class=interrupted", id)
	return true, nil
}

// embedDetached embeds the function on a context that outlives the request,
// bounded by embedTimeout, and reports whether it has an embedding.
func (s *Service) embedDetached(hash string) bool {
	var r StoreResult
	s.embed(context.Background(), hash, &r)
	return r.Embedded
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// sameVectors reports whether the request's vectors, when it carries any,
// equal the stored suite. A request without vectors always matches; a request
// with vectors when none is stored does not. haveSuite reports whether a suite
// is stored.
func (s *Service) sameVectors(ctx context.Context, in GenerateInput, hash string) (same, haveSuite bool, err error) {
	stored, err := s.Catalog.Vectors(ctx, hash)
	haveSuite = err == nil
	if err != nil && !errors.Is(err, catalog.ErrNotFound) {
		return false, false, fmt.Errorf("load vectors: %w", err)
	}
	if in.Vectors == nil {
		return true, haveSuite, nil
	}
	if !haveSuite {
		return false, false, nil
	}
	same, err = sameSuite(in.Vectors, stored)
	if err != nil {
		return false, haveSuite, fmt.Errorf("compare vectors: %w", err)
	}
	return same, haveSuite, nil
}

// activeGenerate answers a request for a function whose generate job is
// waiting or running.
func (s *Service) activeGenerate(ctx context.Context, in GenerateInput, hash, id, status string, out GenerateStartInfo) (GenerateStartInfo, error) {
	same, haveSuite, err := s.sameVectors(ctx, in, hash)
	if err != nil {
		return GenerateStartInfo{}, err
	}
	if !same {
		return GenerateStartInfo{}, errGenerateRunning
	}
	if in.Vectors != nil && haveSuite {
		// The caller resubmitted the model suite the job is using (R6): that
		// confirms it. The suite does not change, so the job stays valid; if
		// it finishes after this, its body is served rather than held back.
		info, err := s.Catalog.VectorsInfo(ctx, hash)
		if err != nil {
			return GenerateStartInfo{}, fmt.Errorf("load vectors info: %w", err)
		}
		if !info.Confirmed {
			if _, err := s.Catalog.ConfirmVectors(ctx, hash, info.Digest, "http"); err != nil {
				return GenerateStartInfo{}, fmt.Errorf("confirm vectors: %w", err)
			}
		}
	}
	bd, err := s.Catalog.GetBuild(ctx, id)
	if err != nil {
		return GenerateStartInfo{}, fmt.Errorf("load build: %w", err)
	}
	out.ID, out.Status, out.Correlation = id, bd.Status, bd.Correlation
	out.VectorsSource = bd.VectorsSource
	if out.VectorsSource == "" && haveSuite {
		if info, err := s.Catalog.VectorsInfo(ctx, hash); err == nil {
			out.VectorsSource = info.Source
		}
	}
	return out, nil
}

// finishedGenerate answers a request in the window where the worker still
// holds the slot of a job whose row is already finished. A job that ended
// verified or unconfirmed is reported as such; one that failed (or any other
// state) means a new job, which cannot start before the slot is released, so
// the caller is told to retry. Different vectors get the same retry answer a
// running job gives.
func (s *Service) finishedGenerate(ctx context.Context, in GenerateInput, hash, id string, out GenerateStartInfo) (GenerateStartInfo, error) {
	bd, err := s.Catalog.GetBuild(ctx, id)
	if err != nil {
		return GenerateStartInfo{}, fmt.Errorf("load build: %w", err)
	}
	same, _, err := s.sameVectors(ctx, in, hash)
	if err != nil {
		return GenerateStartInfo{}, err
	}
	if !same {
		return GenerateStartInfo{}, errGenerateRunning
	}
	out.Correlation, out.VectorsSource = bd.Correlation, bd.VectorsSource
	switch bd.Status {
	case "verified":
		r, err := s.Catalog.VerifiedBody(ctx, hash, "go")
		if err != nil {
			return GenerateStartInfo{}, fmt.Errorf("verified build %s has no served rendering: %w", id, err)
		}
		out.Status = "verified"
		if out.Rendering, err = s.renderingInfo(ctx, r); err != nil {
			return GenerateStartInfo{}, err
		}
	case "unconfirmed":
		out.Status, out.ID = "unconfirmed", id
	case "queued", "running":
		out.Status, out.ID = bd.Status, id
	default:
		return GenerateStartInfo{}, fmt.Errorf("%w: previous job %s", errGenerateRunning, bd.Status)
	}
	return out, nil
}

// resolveRef resolves a full hash or path@prefix to the function's hash and
// its path@12hex key, with the same validation as Vectors.
func (s *Service) resolveRef(ctx context.Context, op, ref string) (hash, key string, err error) {
	if !validKeyText(ref) || !keyRefRE.MatchString(ref) {
		return "", "", fmt.Errorf("%w: key must be 64 hex characters or path@hash-prefix", ErrInvalid)
	}
	hash, err = s.Catalog.ResolveKey(ctx, ref)
	if err != nil {
		return "", "", mapResolveError(err)
	}
	c, err := s.Catalog.Get(ctx, hash)
	if errors.Is(err, catalog.ErrNotFound) {
		return "", "", fmt.Errorf("%s load contract %s: %w", op, hash, catalog.ErrMatchedMissing)
	}
	if err != nil {
		return "", "", fmt.Errorf("%s load contract: %w", op, err)
	}
	k, err := c.Key()
	if err != nil {
		return "", "", fmt.Errorf("%s derive key: %w", op, err)
	}
	k.Hash = hash
	return hash, k.String(), nil
}

// VectorsInfo is Vectors plus the trust state and digest of the stored suite.
func (s *Service) VectorsInfo(ctx context.Context, ref string) (key string, suite vector.Suite, info catalog.SuiteInfo, err error) {
	hash, key, err := s.resolveRef(ctx, "vectors", ref)
	if err != nil {
		return "", nil, catalog.SuiteInfo{}, err
	}
	// The info first: a suite replaced between the two reads then shows a
	// digest older than the suite, and a confirm with it is refused as stale.
	info, err = s.Catalog.VectorsInfo(ctx, hash)
	if err != nil {
		return "", nil, catalog.SuiteInfo{}, fmt.Errorf("vectors load info: %w", err)
	}
	suite, err = s.Catalog.Vectors(ctx, hash)
	if err != nil {
		return "", nil, catalog.SuiteInfo{}, fmt.Errorf("vectors load suite: %w", err)
	}
	return key, suite, info, nil
}

// ConfirmVectors confirms the model-proposed suite of the function named by
// ref when its digest is digest (64 lowercase hex characters, from
// VectorsInfo) and by is http or cli. A different digest returns an error
// wrapping errSuiteDigest, a bad digest or by wraps ErrInvalid and no suite
// wraps catalog.ErrNotFound. When a rendering is served afterwards the
// function is embedded, best effort.
func (s *Service) ConfirmVectors(ctx context.Context, ref, digest, by string) (ConfirmInfo, error) {
	hash, key, err := s.resolveRef(ctx, "confirm", ref)
	if err != nil {
		return ConfirmInfo{}, err
	}
	if !behaviorHashRE.MatchString(digest) {
		return ConfirmInfo{}, invalidf("suite_sha256 must be 64 lowercase hex characters")
	}
	if by != "http" && by != "cli" {
		return ConfirmInfo{}, invalidf("confirmed by must be http or cli")
	}
	info, err := s.Catalog.ConfirmVectors(ctx, hash, digest, by)
	switch {
	case errors.Is(err, catalog.ErrSuiteDigest):
		return ConfirmInfo{}, errSuiteDigest
	case err != nil:
		return ConfirmInfo{}, fmt.Errorf("confirm vectors: %w", err)
	}
	out := ConfirmInfo{Key: key, Source: info.Source, Confirmed: info.Confirmed}
	if _, err := s.Catalog.VerifiedBody(ctx, hash, "go"); err == nil {
		out.Served = true
		out.Embedded = s.embedDetached(hash)
	} else if !errors.Is(err, catalog.ErrNotFound) {
		return ConfirmInfo{}, fmt.Errorf("load rendering: %w", err)
	}
	return out, nil
}
