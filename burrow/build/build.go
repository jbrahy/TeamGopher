// Package build creates the verified rendering of a function in another
// language: it translates the first verified Go body with the model, checks
// each try in the sandbox against the stored vectors and the Go behavior
// hash, and records every build and attempt in the catalog.
package build

import (
	"context"
	"errors"
	"fmt"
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

// Builder builds renderings on demand. Store and Translator are required.
type Builder struct {
	Store      *catalog.Store
	Runner     sandbox.Runner
	Translator Translator
	// Slot takes the shared model slot and returns its release; nil means no slot.
	Slot func(ctx context.Context) (release func(), err error)
	// LockWait is how long to wait for the (hash, lang) build lock; zero means 15 minutes.
	LockWait time.Duration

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
}

// Failed is the error of a build that ended failed.
type Failed struct {
	BuildID, Class string
	Attempts       int
	cause          error
}

// Error names the failure class and the attempts used.
func (f *Failed) Error() string {
	return fmt.Sprintf("build failed: %s after %d attempts", f.Class, f.Attempts)
}

// Unwrap returns the underlying cause, if any, such as a context error.
func (f *Failed) Unwrap() error { return f.cause }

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

// Prepare validates the request and queues a build. When (hash, lang) already
// has a served verified rendering it returns that and no build id. A function
// without a verified Go rendering has no reference: the error wraps
// verify.ErrNoReference and no build row is created.
func (b *Builder) Prepare(ctx context.Context, hash, lang, origin string) (served *catalog.Rendering, buildID string, err error) {
	if _, err := b.language(lang); err != nil {
		return nil, "", err
	}
	r, err := b.Store.VerifiedBody(ctx, hash, lang)
	if err == nil {
		return &r, "", nil
	}
	if !errors.Is(err, catalog.ErrNotFound) {
		return nil, "", err
	}
	if lang == langs.Default {
		return nil, "", fmt.Errorf("%w for %s", verify.ErrNoReference, hash)
	}
	if _, err := b.Store.VerifiedBody(ctx, hash, langs.Default); err != nil {
		if errors.Is(err, catalog.ErrNotFound) {
			return nil, "", fmt.Errorf("%w for %s", verify.ErrNoReference, hash)
		}
		return nil, "", err
	}
	id, err := b.Store.CreateBuild(ctx, hash, lang, origin, b.Translator.Name())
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
	bd, err := b.Store.GetBuild(ctx, buildID)
	if err != nil {
		return Result{}, err
	}
	if bd.Status != "queued" {
		return Result{}, fmt.Errorf("build %s is %s, not queued", buildID, bd.Status)
	}
	lang, err := b.language(bd.Lang)
	if err != nil {
		return Result{}, b.finishFailed(buildID, "upstream", 0, err)
	}
	r := &run{b: b, id: buildID, hash: bd.IntentHash, lang: lang}
	return r.execute(ctx)
}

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
	if err := b.Store.FinishBuild(fctx, id, "failed", nil, class); err != nil {
		cause = errors.Join(cause, err)
	}
	return &Failed{BuildID: id, Class: class, Attempts: attempts, cause: cause}
}

func (r *run) record(a catalog.BuildAttempt) {
	rctx, cancel := context.WithTimeout(context.Background(), recordTimeout)
	defer cancel()
	_ = r.b.Store.PutBuildAttempt(rctx, r.id, a)
}

func (r *run) execute(ctx context.Context) (Result, error) {
	st := r.b.Store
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
	if err != nil {
		return fail("contract", err)
	}
	return r.attemptLoop(ctx, res, c, suite, conv, ref)
}

func (r *run) finishVerified(version int) error {
	fctx, cancel := context.WithTimeout(context.Background(), recordTimeout)
	defer cancel()
	return r.b.Store.FinishBuild(fctx, r.id, "verified", &version, "")
}

func (r *run) attemptLoop(ctx context.Context, res Result, c contract.Contract, suite vector.Suite, conv string, ref catalog.Rendering) (Result, error) {
	st := r.b.Store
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
			r.record(catalog.BuildAttempt{Attempt: n, Status: "translator_error",
				Detail: translate.Class(terr) + ": " + terr.Error(), Duration: time.Since(start)})
			translatorErrs++
			if translatorErrs >= 2 {
				return fail("translator", terr)
			}
			continue
		}
		translatorErrs = 0
		prev = code

		out, verr := r.b.verify()(ctx, st, r.b.Runner, r.lang, r.hash, []byte(code), verify.Options{ExpectBehavior: ref.BehaviorHash})
		if ctx.Err() != nil {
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
			return r.succeed(ctx, res, out)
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

// succeed reads back the served rendering and finishes the build with it.
func (r *run) succeed(ctx context.Context, res Result, out verify.Outcome) (Result, error) {
	res.Attempts = r.attempts
	served, err := r.b.Store.VerifiedBody(ctx, r.hash, r.lang.Name())
	if err != nil {
		return res, r.fail(ctx, "upstream", err)
	}
	if err := r.finishVerified(served.Version); err != nil {
		return res, r.fail(ctx, "upstream", err)
	}
	res.Rendering = served
	res.Built = served.Version == out.Version
	return res, nil
}

// classify maps a verification result to the attempt status to record. An
// empty status means the build aborts with the returned class and records no
// attempt; a non-empty status with a class also aborts, after recording.
func classify(out verify.Outcome, err error, refBehavior string) (status, abort string) {
	var fails *verify.Failures
	switch {
	case err == nil:
		if out.Status != "verified" || out.BehaviorHash != refBehavior {
			return "", "invariant"
		}
		return "verified", ""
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
	for _, p := range []string{"parse results", "harness exit", "harness returned", "run sandbox: harness exit"} {
		if strings.Contains(msg, p) {
			return "sandbox_error", ""
		}
	}
	return "", "upstream"
}
