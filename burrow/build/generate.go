package build

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/TeamGopher/burrow/catalog"
	"github.com/TeamGopher/burrow/contract"
	"github.com/TeamGopher/burrow/generate"
	"github.com/TeamGopher/burrow/plugin"
	"github.com/TeamGopher/burrow/plugin/gocode"
	"github.com/TeamGopher/burrow/vector"
	"github.com/TeamGopher/burrow/verify"
)

// Writer is the model side of a generate job; generate.Model implements it.
type Writer interface {
	Name() string
	ProposerName() string
	Write(ctx context.Context, req generate.Request) (string, error)
	Propose(ctx context.Context, req generate.ProposeRequest) (vector.Suite, error)
}

// GenerateRequest asks for a Go body written from a contract. The caller has
// already validated it.
type GenerateRequest struct {
	Contract    contract.Contract
	Vectors     vector.Suite // nil: none supplied
	Origin      string       // "cli" or "http"
	Correlation string
	// Provenance is stored on the build and copied to the rendering it stores; nil for none.
	Provenance *catalog.Provenance
}

// GenerateStart is what PrepareGenerate decided.
type GenerateStart struct {
	// BuildID is empty when Served is set, or when Pending has no recorded build.
	BuildID   string
	Hash, Key string
	// Served is set when the function already has a served go rendering; no job runs.
	Served *catalog.Rendering
	// Pending is set when a verified go rendering waits for suite confirmation; no job runs.
	Pending bool
	// VectorsSource is "caller", "model" or empty (Burrow will propose).
	VectorsSource string
}

// PrepareGenerate stores the contract and any caller vectors and queues a
// generate job. A function that already has a served go rendering, or one that
// waits for the confirmation of its model suite, gets no job.
func (b *Builder) PrepareGenerate(ctx context.Context, req GenerateRequest) (GenerateStart, error) {
	if b.Writer == nil {
		return GenerateStart{}, errors.New("generate is not configured")
	}
	st := b.st()
	key, _, err := st.Put(ctx, req.Contract)
	if err != nil {
		return GenerateStart{}, err
	}
	out := GenerateStart{Hash: key.Hash, Key: key.Path}
	if req.Vectors != nil {
		if err := st.PutVectors(ctx, key.Hash, req.Vectors); err != nil {
			return out, err
		}
	}
	served, err := st.VerifiedBody(ctx, key.Hash, "go")
	if err == nil {
		out.Served = &served
		return out, nil
	}
	if !errors.Is(err, catalog.ErrNotFound) {
		return out, err
	}
	if _, err := st.PendingBody(ctx, key.Hash, "go"); err == nil {
		out.Pending = true
		id, err := st.LatestBuild(ctx, key.Hash, "go", "generate", "unconfirmed")
		if err != nil && !errors.Is(err, catalog.ErrNotFound) {
			return out, err
		}
		out.BuildID = id
		return out, nil
	} else if !errors.Is(err, catalog.ErrNotFound) {
		return out, err
	}
	info, err := st.VectorsInfo(ctx, key.Hash)
	if err == nil {
		out.VectorsSource = info.Source
	} else if !errors.Is(err, catalog.ErrNotFound) {
		return out, err
	}
	id, err := st.CreateGenerateBuildWithProvenance(ctx, key.Hash, req.Origin, b.Writer.Name(), req.Correlation, req.Provenance)
	if err != nil {
		return out, err
	}
	out.BuildID = id
	return out, nil
}

// Generate is PrepareGenerate followed by RunGenerate. A served rendering
// comes back with Built false and no build id; a rendering that waits for
// confirmation comes back as Unconfirmed with no body.
func (b *Builder) Generate(ctx context.Context, req GenerateRequest) (Result, error) {
	start, err := b.PrepareGenerate(ctx, req)
	if err != nil {
		return Result{}, err
	}
	switch {
	case start.Served != nil:
		return Result{Lang: "go", Rendering: *start.Served}, nil
	case start.Pending:
		p, err := b.st().PendingBody(ctx, start.Hash, "go")
		if err != nil {
			return Result{}, err
		}
		return Result{BuildID: start.BuildID, Lang: "go", Unconfirmed: true, Version: p.Version}, nil
	}
	return b.RunGenerate(ctx, start.BuildID)
}

// grun holds the state of one RunGenerate.
type grun struct {
	b          *Builder
	id         string
	hash       string
	attempts   int
	modelCalls int
	res        Result
}

// RunGenerate executes a queued generate build: it takes the (hash, go) lock,
// settles the vectors, writes and verifies up to four times and finishes the
// build row. A body is returned only when VerifiedBody serves it; a body that
// passed only a model-written suite nobody confirmed ends the job
// unconfirmed and is returned to no one. A failed job returns *Failed and has
// served nothing. A panic is not recovered; the lock is released and the
// build row stays running until the next startup sweep.
func (b *Builder) RunGenerate(ctx context.Context, buildID string) (Result, error) {
	if b.Writer == nil {
		return Result{}, errors.New("generate is not configured")
	}
	bd, err := b.st().GetBuild(ctx, buildID)
	if err != nil {
		return Result{}, err
	}
	if bd.Kind != "generate" {
		return Result{}, fmt.Errorf("build %s is not a generate build", buildID)
	}
	if bd.Status != "queued" {
		return Result{}, fmt.Errorf("build %s is %s, not queued", buildID, bd.Status)
	}
	r := &grun{b: b, id: buildID, hash: bd.IntentHash, res: Result{BuildID: buildID, Lang: "go"}}
	return r.execute(ctx)
}

// fail finishes the job as failed. A done context turns every class except
// lock_timeout into canceled.
func (r *grun) fail(ctx context.Context, class string, cause error) (Result, error) {
	if ctx.Err() != nil && class != "lock_timeout" {
		class, cause = "canceled", ctx.Err()
	}
	return r.failNow(class, cause)
}

func (r *grun) failNow(class string, cause error) (Result, error) {
	r.res.Attempts, r.res.ModelCalls = r.attempts, r.modelCalls
	err := r.b.finishFailed(r.id, class, r.attempts, cause)
	var f *Failed
	if errors.As(err, &f) {
		f.ModelCalls = r.modelCalls
	}
	return r.res, err
}

func (r *grun) record(a catalog.BuildAttempt) {
	(&run{b: r.b, id: r.id}).record(a)
}

// finish ends the job as verified (version > 0 and served) or unconfirmed.
func (r *grun) finish(status string, version int) error {
	fctx, cancel := context.WithTimeout(context.Background(), recordTimeout)
	defer cancel()
	return r.b.st().FinishBuild(fctx, r.id, status, &version, "")
}

// servedResult ends the job verified with a rendering another path stored.
func (r *grun) servedResult(served catalog.Rendering) (Result, error) {
	if err := r.finish("verified", served.Version); err != nil {
		return r.failNow("upstream", err)
	}
	r.res.Attempts, r.res.ModelCalls = r.attempts, r.modelCalls
	r.res.Rendering = served
	return r.res, nil
}

// pendingResult ends the job unconfirmed: the body exists and waits for the
// confirmation of its suite. No rendering is returned.
func (r *grun) pendingResult(version int) (Result, error) {
	if err := r.finish("unconfirmed", version); err != nil {
		return r.failNow("upstream", err)
	}
	r.res.Attempts, r.res.ModelCalls = r.attempts, r.modelCalls
	r.res.Unconfirmed, r.res.Version = true, version
	return r.res, nil
}

func (r *grun) execute(ctx context.Context) (Result, error) {
	st := r.b.st()
	wait := r.b.LockWait
	if wait <= 0 {
		wait = defaultLockWait
	}
	unlock, err := st.LockBuild(ctx, r.hash, "go", wait)
	if err != nil {
		class := "upstream"
		switch {
		case errors.Is(err, catalog.ErrBuildLockTimeout):
			class = "lock_timeout"
		case ctx.Err() != nil:
			class = "canceled"
		}
		return r.fail(ctx, class, err)
	}
	defer unlock()

	// another job or a store may have finished while this one waited
	if served, err := st.VerifiedBody(ctx, r.hash, "go"); err == nil {
		return r.servedResult(served)
	} else if !errors.Is(err, catalog.ErrNotFound) {
		return r.fail(ctx, "upstream", err)
	}
	if p, err := st.PendingBody(ctx, r.hash, "go"); err == nil {
		return r.pendingResult(p.Version)
	} else if !errors.Is(err, catalog.ErrNotFound) {
		return r.fail(ctx, "upstream", err)
	}

	if err := st.StartGenerate(ctx, r.id); err != nil {
		return r.fail(ctx, "upstream", err)
	}
	c, err := st.Get(ctx, r.hash)
	if err != nil {
		return r.fail(ctx, "upstream", err)
	}
	if len(c.Effects) > 0 {
		// the Go project generator would refuse it after the model calls are spent
		return r.fail(ctx, "contract", errors.New("effects not supported"))
	}
	conv, err := gocode.GeneratedConventions(c)
	if errors.Is(err, plugin.ErrContract) {
		return r.fail(ctx, "contract", err)
	}
	if err != nil {
		return r.fail(ctx, "internal", err)
	}
	suite, class, cause := r.settleVectors(ctx, c)
	if class != "" {
		return r.fail(ctx, class, cause)
	}
	return r.attemptLoop(ctx, c, suite, conv)
}

// callModel takes the model slot, if any, and runs one model call under the
// call timeout. The call counts only once the slot is held.
func (r *grun) callModel(ctx context.Context, call func(ctx context.Context)) error {
	if r.b.Slot != nil {
		release, err := r.b.Slot(ctx)
		if err != nil {
			return &slotError{err}
		}
		defer release()
	}
	r.modelCalls++
	cctx, cancel := context.WithTimeout(ctx, generate.CallTimeout)
	defer cancel()
	call(cctx)
	return nil
}

// loadSuite reads the stored suite and requires it to fit the contract.
func (r *grun) loadSuite(ctx context.Context, c contract.Contract) (vector.Suite, string, error) {
	suite, err := r.b.st().Vectors(ctx, r.hash)
	if err != nil {
		return nil, "upstream", err
	}
	if len(suite) == 0 {
		return nil, "vectors_rejected", errors.New("stored vectors are empty")
	}
	if err := suite.Validate(c); err != nil {
		return nil, "vectors_rejected", err
	}
	return suite, "", nil
}

func (r *grun) setVectors(ctx context.Context, source string, proposed, accepted *int) error {
	r.res.VectorsSource = source
	if proposed != nil {
		r.res.VectorsProposed = *proposed
	}
	if accepted != nil {
		r.res.VectorsAccepted = *accepted
	}
	return r.b.st().SetBuildVectors(ctx, r.id, source, proposed, accepted)
}

// settleVectors decides which suite the body is checked against: the stored
// one, or one proposed by the model and kept by generate.Accept. A non-empty
// class aborts the job.
func (r *grun) settleVectors(ctx context.Context, c contract.Contract) (vector.Suite, string, error) {
	st := r.b.st()
	info, err := st.VectorsInfo(ctx, r.hash)
	if err == nil {
		if err := r.setVectors(ctx, info.Source, nil, nil); err != nil {
			return nil, "upstream", err
		}
		return r.loadSuite(ctx, c)
	}
	if !errors.Is(err, catalog.ErrNotFound) {
		return nil, "upstream", err
	}

	var proposed vector.Suite
	var perr error
	for try := 1; try <= 2; try++ {
		if try == 2 {
			select {
			case <-ctx.Done():
				return nil, "canceled", ctx.Err()
			case <-time.After(translatorBackoff):
			}
		}
		serr := r.callModel(ctx, func(cctx context.Context) {
			proposed, perr = r.b.Writer.Propose(cctx, generate.ProposeRequest{Contract: c})
		})
		if ctx.Err() != nil {
			return nil, "canceled", ctx.Err()
		}
		var se *slotError
		if errors.As(serr, &se) {
			return nil, "upstream", se.err
		}
		if perr == nil {
			break
		}
		if !errors.Is(perr, generate.ErrProposer) {
			return nil, "upstream", perr
		}
	}
	if perr != nil {
		return nil, generate.Class(perr), perr
	}
	accepted, stats := generate.Accept(c, proposed)
	nProposed, nAccepted := stats.Proposed, len(accepted)
	if err := r.setVectors(ctx, "model", &nProposed, &nAccepted); err != nil {
		return nil, "upstream", err
	}
	if nAccepted == 0 {
		return nil, "no_vectors", fmt.Errorf("no acceptable proposed vectors (%d dropped by the suite floor)", stats.Floor)
	}
	inserted, err := st.PutModelVectors(ctx, r.hash, accepted, r.b.Writer.ProposerName())
	if err != nil {
		return nil, "upstream", err
	}
	if !inserted {
		// a caller stored a suite while the model was working: it wins
		won, err := st.VectorsInfo(ctx, r.hash)
		if err != nil {
			return nil, "upstream", err
		}
		if err := r.setVectors(ctx, won.Source, &nProposed, &nAccepted); err != nil {
			return nil, "upstream", err
		}
	}
	return r.loadSuite(ctx, c)
}

func (r *grun) attemptLoop(ctx context.Context, c contract.Contract, suite vector.Suite, conv string) (Result, error) {
	st := r.b.st()
	timeout := gocode.Lang{}.Spec().Timeout
	var prev, feedback string
	genErrs := 0
	digest, err := catalog.SuiteDigest(suite)
	if err != nil {
		return r.fail(ctx, "internal", err)
	}
	for n := 1; n <= maxAttempts; n++ {
		if n > 1 && genErrs > 0 {
			select {
			case <-ctx.Done():
				return r.fail(ctx, "canceled", ctx.Err())
			case <-time.After(translatorBackoff):
			}
		}
		if ctx.Err() != nil {
			return r.fail(ctx, "canceled", ctx.Err())
		}
		// a store may have won since the last attempt
		if served, err := st.VerifiedBody(ctx, r.hash, "go"); err == nil {
			return r.servedResult(served)
		} else if !errors.Is(err, catalog.ErrNotFound) {
			return r.fail(ctx, "upstream", err)
		}
		// the examples shown to the model and the vectors that verify the body
		// must stay the suite the job began with
		if info, err := st.VectorsInfo(ctx, r.hash); err != nil {
			return r.fail(ctx, "upstream", err)
		} else if info.Digest != digest {
			return r.failNow("suite_changed", catalog.ErrSuiteChanged)
		}
		r.attempts = n
		start := time.Now()
		var code string
		var werr error
		serr := r.callModel(ctx, func(cctx context.Context) {
			code, werr = r.b.Writer.Write(cctx, generate.Request{
				Contract: c, Conventions: conv, Examples: suite,
				PreviousCode: prev, Feedback: feedback, Attempt: n,
			})
		})
		if ctx.Err() != nil {
			return r.fail(ctx, "canceled", ctx.Err())
		}
		var se *slotError
		if errors.As(serr, &se) {
			return r.fail(ctx, "upstream", se.err)
		}
		if werr != nil {
			if !errors.Is(werr, generate.ErrGenerator) {
				return r.fail(ctx, "upstream", werr)
			}
			class := generate.Class(werr)
			r.record(catalog.BuildAttempt{Attempt: n, Status: "generator_error",
				Detail: class + ": generation failed", Duration: time.Since(start)})
			genErrs++
			if genErrs >= 2 {
				return r.fail(ctx, class, werr)
			}
			continue
		}
		genErrs = 0
		prev = code

		if lerr := gocode.LintGenerated([]byte(code)); lerr != nil {
			detail := Feedback("lint_error", lerr, suite, timeout)
			if detail == "" {
				detail = lerr.Error()
			}
			r.record(catalog.BuildAttempt{Attempt: n, Status: "lint_error", Detail: detail, Duration: time.Since(start)})
			feedback = detail
			continue
		}

		out, verr := r.b.verify()(ctx, r.b.Store, r.b.Runner, gocode.Lang{}, r.hash, []byte(code), verify.Options{Repeat: true})
		// A verified outcome stands even if the context ended right after it.
		if verr != nil && ctx.Err() != nil {
			return r.fail(ctx, "canceled", ctx.Err())
		}
		status, abort := classifyGenerate(out, verr)
		if status == "" {
			return r.fail(ctx, abort, verr)
		}
		a := catalog.BuildAttempt{Attempt: n, Status: status, Duration: time.Since(start)}
		if verr != nil {
			a.Detail = Feedback(status, verr, suite, timeout)
			if errors.Is(verr, verify.ErrNondeterministic) {
				a.Detail = "nondeterministic: results differed between two runs"
			}
			if a.Detail == "" {
				a.Detail = verr.Error()
			}
		}
		if out.Version > 0 && (status == "verified" || status == "candidate" || status == "behavior_mismatch") {
			v := out.Version
			a.RenderingVersion = &v
		}
		r.record(a)
		switch {
		case status == "verified":
			return r.succeed(out)
		case abort != "":
			return r.fail(ctx, abort, verr)
		}
		feedback = Feedback(status, verr, suite, timeout)
	}
	return r.fail(ctx, "generation_exhausted", nil)
}

// succeed reads back what is served and finishes the job. It uses a fresh
// context: the rendering is already stored, so the build record must match it
// even if the caller's context ended meanwhile. When nothing is served
// because the suite is an unconfirmed model suite, the job ends unconfirmed
// and returns no body.
func (r *grun) succeed(out verify.Outcome) (Result, error) {
	rctx, cancel := context.WithTimeout(context.Background(), recordTimeout)
	defer cancel()
	st := r.b.st()
	for pass := 0; pass < 2; pass++ {
		served, err := st.VerifiedBody(rctx, r.hash, "go")
		if err == nil {
			if err := r.finish("verified", served.Version); err != nil {
				return r.failNow("internal", err)
			}
			r.res.Attempts, r.res.ModelCalls = r.attempts, r.modelCalls
			r.res.Rendering = served
			r.res.Built = served.Version == out.Version
			return r.res, nil
		}
		if !errors.Is(err, catalog.ErrNotFound) {
			return r.failNow("internal", err)
		}
		// Hidden: either the suite is an unconfirmed model suite (a confirm may
		// land between the two reads, hence the second pass) or the suite was
		// superseded and the rendering retired.
		_, err = st.PendingBody(rctx, r.hash, "go")
		if err == nil {
			return r.pendingResult(out.Version)
		}
		if !errors.Is(err, catalog.ErrNotFound) {
			return r.failNow("internal", err)
		}
	}
	return r.failNow("suite_changed", catalog.ErrSuiteChanged)
}

// classifyGenerate is classify for generate jobs. Success needs a verified
// outcome with a rendering version and a well-formed behavior hash. A body
// that is not stable across two runs aborts the job.
func classifyGenerate(out verify.Outcome, err error) (status, abort string) {
	switch {
	case err == nil:
		if out.Status != "verified" || out.Version < 1 || !behaviorRE.MatchString(out.BehaviorHash) {
			return "", "invariant"
		}
		return "verified", ""
	case errors.Is(err, verify.ErrNondeterministic):
		return "sandbox_error", "nondeterministic"
	}
	return classifyErr(err)
}
