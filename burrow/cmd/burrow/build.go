package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/TeamGopher/burrow/build"
	"github.com/TeamGopher/burrow/catalog"
	"github.com/TeamGopher/burrow/contract"
	"github.com/TeamGopher/burrow/sandbox"
	"github.com/TeamGopher/burrow/translate"
	"github.com/TeamGopher/burrow/verify"
)

// buildTimeout is the command timeout of "burrow build".
const buildTimeout = 45 * time.Minute

// buildClient is what "burrow build" needs; tests replace it.
type buildClient interface {
	Resolve(ctx context.Context, ref string) (contract.IntentKey, error)
	Build(ctx context.Context, hash, lang, origin string) (build.Result, error)
	Attempts(ctx context.Context, buildID string) ([]catalog.BuildAttempt, error)
}

type realBuildClient struct {
	st *catalog.Store
	b  *build.Builder
}

func (c realBuildClient) Resolve(ctx context.Context, ref string) (contract.IntentKey, error) {
	k, _, err := resolveKey(ctx, c.st, ref)
	return k, err
}

func (c realBuildClient) Build(ctx context.Context, hash, lang, origin string) (build.Result, error) {
	return c.b.Build(ctx, hash, lang, origin)
}

func (c realBuildClient) Attempts(ctx context.Context, id string) ([]catalog.BuildAttempt, error) {
	return c.st.BuildAttempts(ctx, id)
}

// newTranslator returns the translator for the configured model server.
func newTranslator() (translate.Translator, error) {
	return translate.NewTranslator(envOr("BURROW_LLM_URL", defaultLLMURL), envOr("BURROW_LLM_MODEL", defaultLLMModel))
}

// canceledError reports a build stopped by SIGINT or SIGTERM. id is empty
// when the signal came before a build row existed.
type canceledError struct{ id string }

func (e *canceledError) Error() string {
	if e.id == "" {
		return "build canceled"
	}
	return "build canceled (build " + e.id + ")"
}

// exitCodeFor is the exit code of a failed command: 130 for a canceled
// build, 3 for an unconfirmed generate, 1 otherwise.
// usageError is a command line problem found while reading an argument's file; it exits with 2.
type usageError struct{ msg string }

func (e *usageError) Error() string { return e.msg }

func exitCodeFor(err error) int {
	var ce *canceledError
	var ue *unconfirmedError
	var ns *notServedError
	var us *usageError
	switch {
	case errors.As(err, &ce):
		return 130
	case errors.As(err, &ue):
		return exitUnconfirmed
	case errors.As(err, &ns):
		return exitMiss
	case errors.As(err, &us):
		return 2
	}
	return 1
}

// buildCommand runs "burrow build <ref> <lang>" for a validated language
// under ctx, which a signal cancels, and the 45 minute command timeout.
func buildCommand(ctx context.Context, stderr io.Writer, ref, lang string) (string, error) {
	tr, err := newTranslator()
	if err != nil {
		return "", err
	}
	return withPoolContext(ctx, buildTimeout, func(ctx context.Context, pool *pgxpool.Pool) (string, error) {
		st := catalog.NewStore(pool)
		b := &build.Builder{Store: st, Runner: sandbox.Runner{}, Translator: tr}
		return buildOutput(ctx, realBuildClient{st: st, b: b}, ref, lang, stderr)
	})
}

// buildOutput builds the lang rendering of ref and returns the result line.
// One line per attempt goes to stderr: its number and status, never code or
// prompts.
func buildOutput(ctx context.Context, c buildClient, ref, lang string, stderr io.Writer) (string, error) {
	key, err := c.Resolve(ctx, ref)
	if err != nil {
		return "", err
	}
	res, err := c.Build(ctx, key.Hash, lang, "cli")
	if res.BuildID != "" {
		// A fresh context: the build may have ended because ctx did.
		actx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if at, aerr := c.Attempts(actx, res.BuildID); aerr == nil {
			for _, a := range at {
				fmt.Fprintf(stderr, "attempt %d: %s\n", a.Attempt, a.Status)
			}
		}
	}
	var f *build.Failed
	switch {
	case errors.As(err, &f) && f.Class == "canceled" && ctx.Err() != nil:
		return "", &canceledError{id: f.BuildID}
	case errors.Is(err, context.Canceled) && ctx.Err() != nil:
		return "", &canceledError{id: res.BuildID}
	case errors.As(err, &f):
		return "", fmt.Errorf("build failed: %s after %d attempts (build %s)", f.Class, f.Attempts, f.BuildID)
	case errors.Is(err, verify.ErrNoReference):
		return "", errors.New("function has no verified go rendering to translate from")
	case err != nil:
		return "", err
	}
	if !res.Built {
		return fmt.Sprintf("exists %s %s v%d\n", key, lang, res.Rendering.Version), nil
	}
	return fmt.Sprintf("built %s %s v%d behavior %s attempts %d\n", key, lang, res.Rendering.Version, short12(res.Rendering.BehaviorHash), res.Attempts), nil
}

func short12(h string) string {
	if len(h) > 12 {
		return h[:12]
	}
	return h
}

// sweepBuildsOutput fails the builds of origin cli that a killed "burrow
// build" left queued or running. The operator must make sure no other burrow
// process is building: the sweep cannot tell a live build from a dead one.
func sweepBuildsOutput(ctx context.Context, st *catalog.Store) (string, error) {
	n, err := st.FailInterruptedBuilds(ctx, "cli")
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("interrupted %d\n", n), nil
}
