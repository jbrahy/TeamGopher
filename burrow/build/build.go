// Package build creates the verified rendering of a function in another
// language: it translates the first verified Go body with the model, checks
// each try in the sandbox against the stored vectors and the Go behavior
// hash, and records every build and attempt in the catalog.
//
// # Build error classes
//
// The error_class of a failed build is one of these (this list is
// authoritative; every name matches ^[a-z][a-z_]{0,39}$):
//
//	attempts_exhausted   four attempts ran and none verified
//	contract             the contract cannot be rendered in this language
//	translator_transport, translator_parse, translator_timeout,
//	translator_canceled, translator_too_large, translator_error
//	                     two translator calls failed in a row; the name is
//	                     translate.Class of the second failure
//	suite_changed        the stored vectors were replaced during verification
//	canceled             the context of a running or waiting build ended
//	                     (caller cancel and graceful shutdown alike)
//	interrupted          written only by catalog.FailInterruptedBuilds at
//	                     startup, for builds a crash left queued or running
//	upstream             a database, sandbox or model-slot failure
//	internal             an unexpected internal error that is not upstream
//	lock_timeout         the build lock stayed held for LockWait
//	no_reference         the function has no verified Go rendering
//	invariant            a verifier reported success that does not hold
//	bundle_not_translatable
//	                     the function's Go rendering has helpers (a
//	                     bundle root), which no other language can build
//
// Generate jobs (RunGenerate) add these classes:
//
//	no_vectors           no stored suite and no acceptable proposed vector
//	vectors_rejected     the stored suite fails validation against the
//	                     contract at job time
//	generation_exhausted four attempts ran and none verified
//	generator_transport, generator_parse, generator_timeout,
//	generator_canceled, generator_too_large, generator_error
//	                     two generator calls failed in a row; the name is
//	                     generate.Class of the second failure
//	proposer_transport, proposer_parse, proposer_timeout,
//	proposer_canceled, proposer_too_large, proposer_error
//	                     two vector proposer calls failed in a row
//	nondeterministic     a body passed every vector once and did not pass
//	                     them all again with the same behavior hash on a
//	                     second run; nothing was stored
//
// The status of one attempt row is limited by the build_attempts check:
// verified, candidate (some vector failed), behavior_mismatch, compile_error,
// lint_error, timeout, sandbox_error, translator_error and generator_error.
// For a translator or generator error the row detail is the class plus a
// fixed text, never the error.
//
// A generate build that verified a body against a model-written suite no one
// has confirmed ends with the status unconfirmed (generate only): the body is
// stored but served to no one, and the job returns no body.
//
// # Notes for callers
//
// Prepare returns an error wrapping catalog.ErrNotFound for a hash with no
// function row (an HTTP 404) and one wrapping verify.ErrNoReference only when
// the function exists but has no verified Go rendering (a 409).
//
// A running build holds one dedicated pool connection for its build lock and
// needs at least one more for verification and bookkeeping, so each
// concurrent build needs two connections; the pgxpool default of
// max(4, NumCPU) supports one build plus lookups.
//
// A Prepare without a Run leaves a queued row; the startup sweep
// (FailInterruptedBuilds) fails such rows as interrupted.
package build

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/TeamGopher/burrow/catalog"
	"github.com/TeamGopher/burrow/contract"
	"github.com/TeamGopher/burrow/plugin"
	"github.com/TeamGopher/burrow/plugin/langs"
	"github.com/TeamGopher/burrow/sandbox"
	"github.com/TeamGopher/burrow/translate"
	"github.com/TeamGopher/burrow/vector"
	"github.com/TeamGopher/burrow/verify"
)

const (
	maxAttempts     = 4
	defaultLockWait = 15 * time.Minute
	recordTimeout   = 5 * time.Second
)

// translatorBackoff is the pause before the attempt that follows a failed
// translation. It is a variable so tests can shorten it.
var translatorBackoff = 30 * time.Second

// Translator turns the reference into a body in the target language.
type Translator interface {
	Name() string
	Translate(ctx context.Context, req translate.Request) (string, error)
}

// verifyFunc has the signature of verify.VerifyLang.
type verifyFunc func(ctx context.Context, st *catalog.Store, r sandbox.Runner, lang plugin.Language, hash string, body []byte, opt verify.Options) (verify.Outcome, error)

var behaviorRE = regexp.MustCompile(`^[0-9a-f]{64}$`)

// store is the part of *catalog.Store a Builder uses; tests wrap it.
type store interface {
	Get(ctx context.Context, hash string) (contract.Contract, error)
	Vectors(ctx context.Context, hash string) (vector.Suite, error)
	VerifiedBody(ctx context.Context, hash, lang string) (catalog.Rendering, error)
	CreateBuild(ctx context.Context, hash, lang, origin, translator string) (string, error)
	GetBuild(ctx context.Context, id string) (catalog.Build, error)
	StartBuild(ctx context.Context, id string, referenceVersion int) error
	PutBuildAttempt(ctx context.Context, id string, a catalog.BuildAttempt) error
	FinishBuild(ctx context.Context, id, status string, version *int, errorClass string) error
	LockBuild(ctx context.Context, hash, lang string, wait time.Duration) (unlock func(), err error)

	// used by generate jobs
	Put(ctx context.Context, c contract.Contract) (contract.IntentKey, bool, error)
	PutVectors(ctx context.Context, hash string, v vector.Suite) error
	PutModelVectors(ctx context.Context, hash string, v vector.Suite, proposer string) (bool, error)
	VectorsInfo(ctx context.Context, hash string) (catalog.SuiteInfo, error)
	PendingBody(ctx context.Context, hash, lang string) (catalog.Rendering, error)
	LatestBuild(ctx context.Context, hash, lang, kind, status string) (string, error)
	CreateGenerateBuildWithProvenance(ctx context.Context, hash, origin, generator, correlation string, prov *catalog.Provenance) (string, error)
	StartGenerate(ctx context.Context, id string) error
	SetBuildVectors(ctx context.Context, id, source string, proposed, accepted *int) error
}

// Builder builds renderings on demand. Store and Translator are required.
type Builder struct {
	Store      *catalog.Store
	Runner     sandbox.Runner
	Translator Translator
	// Writer is the model side of generate jobs; nil means generate is not configured.
	Writer Writer
	// Slot takes the shared model slot and returns its release; nil means no slot.
	Slot func(ctx context.Context) (release func(), err error)
	// LockWait is how long to wait for the (hash, lang) build lock; zero means 15 minutes.
	LockWait time.Duration
	// Logf, when set, receives a fixed-text line when an attempt row could
	// not be recorded: it carries the attempt number and status only.
	Logf func(format string, args ...any)

	store    store
	lookup   func(name string) (plugin.Language, error)
	verifyFn verifyFunc
}

// Result is the outcome of a build that did not fail.
type Result struct {
	BuildID, Lang string
	// Built is true when this build produced the returned rendering.
	Built     bool
	Rendering catalog.Rendering
	// Attempts is the number of translate and verify rounds this call ran.
	Attempts int
	// The fields below are set by generate jobs. Unconfirmed is true when a
	// body verified against a model suite that is not confirmed: Rendering is
	// empty, and Version is the rendering that waits for confirmation.
	Unconfirmed bool
	Version     int
	// VectorsSource is "caller" or "model"; VectorsProposed and
	// VectorsAccepted count the proposer's vectors and the ones kept.
	VectorsSource                    string
	VectorsProposed, VectorsAccepted int
	// ModelCalls counts every proposer and generator call started.
	ModelCalls int
}

// Failed is the error of a build that ended failed.
type Failed struct {
	BuildID, Class string
	Attempts       int
	// ModelCalls counts the proposer and generator calls of a generate job.
	ModelCalls int
	cause      error
}

// Error names the failure class and the attempts used.
func (f *Failed) Error() string {
	return fmt.Sprintf("build failed: %s after %d attempts", f.Class, f.Attempts)
}

// Unwrap returns the underlying cause, if any, such as a context error.
func (f *Failed) Unwrap() error { return f.cause }

func (b *Builder) st() store {
	if b.store != nil {
		return b.store
	}
	return b.Store
}

func (b *Builder) language(name string) (plugin.Language, error) {
	if b.lookup != nil {
		return b.lookup(name)
	}
	return langs.Get(name)
}

func (b *Builder) verify() verifyFunc {
	if b.verifyFn != nil {
		return b.verifyFn
	}
	return verify.VerifyLang
}

// ErrBundleNotTranslatable is returned for a function whose served Go rendering has helpers: a bundle is not
// translated, because the other languages have no helper packages.
var ErrBundleNotTranslatable = errors.New("function's go rendering has helpers; bundles cannot be translated")

// Prepare validates the request and queues a build. When (hash, lang) already
// has a served verified rendering it returns that and no build id. An unknown
// function is an error wrapping catalog.ErrNotFound; a function without a
// verified Go rendering has no reference: the error wraps verify.ErrNoReference.
// Neither creates a build row.
func (b *Builder) Prepare(ctx context.Context, hash, lang, origin string) (served *catalog.Rendering, buildID string, err error) {
	st := b.st()
	if _, err := b.language(lang); err != nil {
		return nil, "", err
	}
	r, err := st.VerifiedBody(ctx, hash, lang)
	if err == nil {
		return &r, "", nil
	}
	if !errors.Is(err, catalog.ErrNotFound) {
		return nil, "", err
	}
	if _, err := st.Get(ctx, hash); err != nil {
		return nil, "", err
	}
	if lang == langs.Default {
		return nil, "", fmt.Errorf("%w for %s", verify.ErrNoReference, hash)
	}
	ref, err := st.VerifiedBody(ctx, hash, langs.Default)
	if err != nil {
		if errors.Is(err, catalog.ErrNotFound) {
			return nil, "", fmt.Errorf("%w for %s", verify.ErrNoReference, hash)
		}
		return nil, "", err
	}
	if len(ref.Helpers) > 0 {
		return nil, "", ErrBundleNotTranslatable
	}
	id, err := st.CreateBuild(ctx, hash, lang, origin, b.Translator.Name())
	if err != nil {
		return nil, "", err
	}
	return nil, id, nil
}

// Build is Prepare followed by Run. A served rendering comes back with Built
// false and no build id.
func (b *Builder) Build(ctx context.Context, hash, lang, origin string) (Result, error) {
	served, id, err := b.Prepare(ctx, hash, lang, origin)
	if err != nil {
		return Result{}, err
	}
	if served != nil {
		return Result{Lang: lang, Rendering: *served}, nil
	}
	return b.Run(ctx, id)
}

// run holds the state of one Run.
type run struct {
	b        *Builder
	id       string
	hash     string
	lang     plugin.Language
	attempts int
}

// Run executes a queued build: it takes the (hash, lang) lock, translates and
// verifies up to four times and finishes the build row. It returns a
// rendering only if VerifiedBody serves it. A failed build returns *Failed
// and has stored nothing verified. A panic is not recovered; the lock is
// released and the build row stays running until the next startup sweep.
func (b *Builder) Run(ctx context.Context, buildID string) (Result, error) {
	bd, err := b.st().GetBuild(ctx, buildID)
	if err != nil {
		return Result{}, err
	}
	if bd.Kind == "generate" {
		return Result{}, fmt.Errorf("build %s is a generate build", buildID)
	}
	if bd.Status != "queued" {
		return Result{}, fmt.Errorf("build %s is %s, not queued", buildID, bd.Status)
	}
	lang, err := b.language(bd.Lang)
	if err != nil {
		return Result{}, b.finishFailed(buildID, "internal", 0, err)
	}
	r := &run{b: b, id: buildID, hash: bd.IntentHash, lang: lang}
	return r.execute(ctx)
}

// fail finishes the build as failed. A done context turns every class except
// lock_timeout into canceled.
func (r *run) fail(ctx context.Context, class string, cause error) error {
	if ctx.Err() != nil && class != "lock_timeout" {
		class, cause = "canceled", ctx.Err()
	}
	return r.b.finishFailed(r.id, class, r.attempts, cause)
}

// finishFailed marks the build failed on a fresh context, so a canceled
// caller still leaves a finished row.
func (b *Builder) finishFailed(id, class string, attempts int, cause error) error {
	fctx, cancel := context.WithTimeout(context.Background(), recordTimeout)
	defer cancel()
	if err := b.st().FinishBuild(fctx, id, "failed", nil, class); err != nil {
		cause = errors.Join(cause, err)
	}
	return &Failed{BuildID: id, Class: class, Attempts: attempts, cause: cause}
}

// record stores one attempt row on a fresh context. A failure is reported
// through Logf with the attempt number and status only and never stops the build.
func (r *run) record(a catalog.BuildAttempt) {
	rctx, cancel := context.WithTimeout(context.Background(), recordTimeout)
	defer cancel()
	if err := r.b.st().PutBuildAttempt(rctx, r.id, a); err != nil && r.b.Logf != nil {
		r.b.Logf("recording build attempt failed: attempt %d status %s", a.Attempt, a.Status)
	}
}

func (r *run) execute(ctx context.Context) (Result, error) {
	st := r.b.st()
	wait := r.b.LockWait
	if wait <= 0 {
		wait = defaultLockWait
	}
	unlock, err := st.LockBuild(ctx, r.hash, r.lang.Name(), wait)
	if err != nil {
		class := "upstream"
		switch {
		case errors.Is(err, catalog.ErrBuildLockTimeout):
			class = "lock_timeout"
		case ctx.Err() != nil:
			class = "canceled"
		}
		return Result{BuildID: r.id, Lang: r.lang.Name()}, r.fail(ctx, class, err)
	}
	defer unlock()

	res := Result{BuildID: r.id, Lang: r.lang.Name()}
	fail := func(class string, cause error) (Result, error) { return res, r.fail(ctx, class, cause) }

	// another builder may have finished while this one waited
	if served, err := st.VerifiedBody(ctx, r.hash, r.lang.Name()); err == nil {
		if err := r.finishVerified(served.Version); err != nil {
			return fail("upstream", err)
		}
		res.Rendering = served
		return res, nil
	} else if !errors.Is(err, catalog.ErrNotFound) {
		return fail("upstream", err)
	}

	ref, err := st.VerifiedBody(ctx, r.hash, langs.Default)
	if errors.Is(err, catalog.ErrNotFound) {
		return fail("no_reference", verify.ErrNoReference)
	}
	if err != nil {
		return fail("upstream", err)
	}
	if len(ref.Helpers) > 0 {
		return fail("bundle_not_translatable", ErrBundleNotTranslatable)
	}
	if !behaviorRE.MatchString(ref.BehaviorHash) {
		return fail("internal", errors.New("reference behavior hash is malformed"))
	}
	if err := st.StartBuild(ctx, r.id, ref.Version); err != nil {
		return fail("upstream", err)
	}
	c, err := st.Get(ctx, r.hash)
	if err != nil {
		return fail("upstream", err)
	}
	suite, err := st.Vectors(ctx, r.hash)
	if err != nil {
		return fail("upstream", err)
	}
	conv, err := r.lang.Conventions(c)
	if errors.Is(err, plugin.ErrContract) {
		return fail("contract", err)
	}
	if err != nil {
		return fail("internal", err)
	}
	return r.attemptLoop(ctx, res, c, suite, conv, ref)
}

func (r *run) finishVerified(version int) error {
	fctx, cancel := context.WithTimeout(context.Background(), recordTimeout)
	defer cancel()
	return r.b.st().FinishBuild(fctx, r.id, "verified", &version, "")
}

func (r *run) attemptLoop(ctx context.Context, res Result, c contract.Contract, suite vector.Suite, conv string, ref catalog.Rendering) (Result, error) {
	fail := func(class string, cause error) (Result, error) {
		res.Attempts = r.attempts
		return res, r.fail(ctx, class, cause)
	}
	var prev, feedback string
	translatorErrs := 0
	for n := 1; n <= maxAttempts; n++ {
		if n > 1 && translatorErrs > 0 {
			select {
			case <-ctx.Done():
				return fail("canceled", ctx.Err())
			case <-time.After(translatorBackoff):
			}
		}
		if ctx.Err() != nil {
			return fail("canceled", ctx.Err())
		}
		r.attempts = n
		start := time.Now()
		code, terr := r.translate(ctx, translate.Request{
			Lang: r.lang.Name(), Contract: c, Conventions: conv, Reference: ref.Body,
			PreviousCode: prev, Feedback: feedback, Attempt: n,
		})
		if ctx.Err() != nil {
			return fail("canceled", ctx.Err())
		}
		var se *slotError
		if errors.As(terr, &se) {
			return fail("upstream", se.err)
		}
		if terr != nil {
			if !errors.Is(terr, translate.ErrTranslator) {
				return fail("upstream", terr)
			}
			class := translate.Class(terr)
			r.record(catalog.BuildAttempt{Attempt: n, Status: "translator_error",
				Detail: class + ": translation failed", Duration: time.Since(start)})
			translatorErrs++
			if translatorErrs >= 2 {
				return fail(class, terr)
			}
			continue
		}
		translatorErrs = 0
		prev = code

		out, verr := r.b.verify()(ctx, r.b.Store, r.b.Runner, r.lang, r.hash, []byte(code), verify.Options{ExpectBehavior: ref.BehaviorHash})
		// A verified outcome stands even if the context ended right after it.
		if verr != nil && ctx.Err() != nil {
			return fail("canceled", ctx.Err())
		}
		status, abort := classify(out, verr, ref.BehaviorHash)
		if status == "" {
			return fail(abort, verr)
		}
		a := catalog.BuildAttempt{Attempt: n, Status: status, Duration: time.Since(start)}
		if verr != nil {
			a.Detail = Feedback(status, verr, suite, r.lang.Spec().Timeout)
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
			return r.succeed(res, out)
		case abort != "":
			return fail(abort, verr)
		}
		feedback = Feedback(status, verr, suite, r.lang.Spec().Timeout)
	}
	return fail("attempts_exhausted", nil)
}

// slotError marks a failure to take the model slot.
type slotError struct{ err error }

func (e *slotError) Error() string { return "model slot: " + e.err.Error() }

// translate takes the model slot, if any, around one translator call.
func (r *run) translate(ctx context.Context, req translate.Request) (string, error) {
	if r.b.Slot != nil {
		release, err := r.b.Slot(ctx)
		if err != nil {
			return "", &slotError{err}
		}
		defer release()
	}
	tctx, cancel := context.WithTimeout(ctx, translate.CallTimeout)
	defer cancel()
	return r.b.Translator.Translate(tctx, req)
}

// succeed reads back the served rendering and finishes the build with it. It
// uses a fresh context: the rendering is already stored, so the build record
// must match it even if the caller's context ended meanwhile.
func (r *run) succeed(res Result, out verify.Outcome) (Result, error) {
	res.Attempts = r.attempts
	rctx, cancel := context.WithTimeout(context.Background(), recordTimeout)
	defer cancel()
	served, err := r.b.st().VerifiedBody(rctx, r.hash, r.lang.Name())
	if err != nil {
		return res, r.b.finishFailed(r.id, "internal", r.attempts, err)
	}
	if err := r.finishVerified(served.Version); err != nil {
		return res, r.b.finishFailed(r.id, "internal", r.attempts, err)
	}
	res.Rendering = served
	res.Built = served.Version == out.Version
	return res, nil
}

// classify maps a verification result to the attempt status to record. An
// empty status means the build aborts with the returned class and records no
// attempt; a non-empty status with a class also aborts, after recording.
func classify(out verify.Outcome, err error, refBehavior string) (status, abort string) {
	if err == nil {
		if out.Status != "verified" || out.BehaviorHash != refBehavior || out.Version < 1 {
			return "", "invariant"
		}
		return "verified", ""
	}
	return classifyErr(err)
}

// classifyErr maps a verification error to the attempt status and abort class.
func classifyErr(err error) (status, abort string) {
	var fails *verify.Failures
	switch {
	case errors.As(err, &fails):
		return "candidate", ""
	case errors.Is(err, verify.ErrBehaviorMismatch):
		return "behavior_mismatch", ""
	case errors.Is(err, catalog.ErrSuiteChanged):
		return "", "suite_changed"
	case errors.Is(err, plugin.ErrContract):
		return "lint_error", "contract"
	case errors.Is(err, plugin.ErrInput):
		return "lint_error", ""
	case errors.Is(err, sandbox.ErrCompile):
		return "compile_error", ""
	case errors.Is(err, sandbox.ErrTimeout):
		return "timeout", ""
	case errors.Is(err, sandbox.ErrOutputTooLarge):
		return "sandbox_error", ""
	}
	msg := err.Error()
	for _, p := range []string{"parse results", "harness exit", "harness returned"} {
		if strings.Contains(msg, p) {
			return "sandbox_error", ""
		}
	}
	return "", "upstream"
}
