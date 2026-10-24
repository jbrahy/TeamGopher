package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"regexp"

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

var correlationRE = regexp.MustCompile(`^[!-~]{1,128}$`)

// errGenerateRunning is returned by StartGenerate when the function has a
// generate job that has not ended and the request would change its vectors
// (or the job has no stored suite yet to compare against). The HTTP layer
// answers 409.
var errGenerateRunning = errors.New("a generate job for this function is running; retry when it ends")

// errSuiteDigest wraps catalog.ErrSuiteDigest for ConfirmVectors; the HTTP
// layer answers 409.
var errSuiteDigest = fmt.Errorf("stored vectors differ from suite_sha256; fetch them again: %w", catalog.ErrSuiteDigest)

// GenerateInput is a request to write a Go body from a contract. Vectors nil
// means none supplied: Burrow proposes them.
type GenerateInput struct {
	Contract    contract.Contract
	Vectors     vector.Suite
	Lang        string
	Correlation string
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
	if in.Correlation != "" && !correlationRE.MatchString(in.Correlation) {
		return invalidf("correlation must be 1 to 128 printable ascii characters without spaces")
	}
	return nil
}

// sameSuite reports whether two suites are equal as JSON values, the way the
// database compares them (key order, whitespace and number spelling ignored).
func sameSuite(a, b vector.Suite) (bool, error) {
	norm := func(s vector.Suite) (any, error) {
		raw, err := json.Marshal(s)
		if err != nil {
			return nil, err
		}
		var v any
		err = json.Unmarshal(raw, &v)
		return v, err
	}
	x, err := norm(a)
	if err != nil {
		return false, err
	}
	y, err := norm(b)
	if err != nil {
		return false, err
	}
	return reflect.DeepEqual(x, y), nil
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
// with a served rendering returns it with status verified and no id; one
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
		return s.activeGenerate(ctx, in, hash, id, status, out)
	case !errors.Is(err, catalog.ErrNotFound):
		return GenerateStartInfo{}, fmt.Errorf("find active generate: %w", err)
	}
	if id, ok := s.active[slot]; ok {
		// The row may already be finished while the slot is not yet released:
		// report its real state.
		return s.finishedGenerate(ctx, hash, id, out)
	}
	if len(s.active) >= maxBuilds {
		r, err := s.Catalog.VerifiedBody(ctx, hash, "go")
		if err == nil {
			out.Status, out.Rendering = "verified", renderingInfo(r)
			return out, nil
		}
		if !errors.Is(err, catalog.ErrNotFound) {
			return GenerateStartInfo{}, fmt.Errorf("load rendering: %w", err)
		}
		return GenerateStartInfo{}, errBuildsBusy
	}
	start, err := b.PrepareGenerate(ctx, build.GenerateRequest{
		Contract: in.Contract, Vectors: in.Vectors, Origin: "http", Correlation: in.Correlation})
	switch {
	case errors.Is(err, catalog.ErrActiveBuild):
		return GenerateStartInfo{}, fmt.Errorf("%w: %w", errGenerateRunning, err)
	case err != nil:
		return GenerateStartInfo{}, err
	}
	out.VectorsSource = start.VectorsSource
	switch {
	case start.Served != nil:
		out.Status, out.Rendering = "verified", renderingInfo(*start.Served)
		return out, nil
	case start.Pending:
		out.Status, out.ID = "unconfirmed", start.BuildID
		if bd, err := s.Catalog.GetBuild(ctx, start.BuildID); err == nil && start.BuildID != "" {
			out.Correlation, out.VectorsSource = bd.Correlation, firstNonEmpty(bd.VectorsSource, out.VectorsSource)
		}
		return out, nil
	}
	s.active[slot] = start.BuildID
	s.jobs <- buildJob{id: start.BuildID, slot: slot, kind: "generate"}
	out.ID = start.BuildID
	return out, nil
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// activeGenerate answers a request for a function whose generate job is
// waiting or running.
func (s *Service) activeGenerate(ctx context.Context, in GenerateInput, hash, id, status string, out GenerateStartInfo) (GenerateStartInfo, error) {
	stored, err := s.Catalog.Vectors(ctx, hash)
	haveSuite := err == nil
	if err != nil && !errors.Is(err, catalog.ErrNotFound) {
		return GenerateStartInfo{}, fmt.Errorf("load vectors: %w", err)
	}
	if in.Vectors != nil {
		same := false
		if haveSuite {
			if same, err = sameSuite(in.Vectors, stored); err != nil {
				return GenerateStartInfo{}, fmt.Errorf("compare vectors: %w", err)
			}
		}
		if !same {
			return GenerateStartInfo{}, errGenerateRunning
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

// finishedGenerate answers a request while the worker still holds the slot of
// a job whose row is already finished.
func (s *Service) finishedGenerate(ctx context.Context, hash, id string, out GenerateStartInfo) (GenerateStartInfo, error) {
	out.ID = id
	bd, err := s.Catalog.GetBuild(ctx, id)
	if err != nil {
		return out, nil
	}
	out.Status, out.Correlation, out.VectorsSource = bd.Status, bd.Correlation, bd.VectorsSource
	if bd.Status == "verified" {
		if r, err := s.Catalog.VerifiedBody(ctx, hash, "go"); err == nil {
			out.ID, out.Rendering = "", renderingInfo(r)
		}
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
		var r StoreResult
		s.embed(ctx, hash, &r)
		out.Embedded = r.Embedded
	} else if !errors.Is(err, catalog.ErrNotFound) {
		return ConfirmInfo{}, fmt.Errorf("load rendering: %w", err)
	}
	return out, nil
}
