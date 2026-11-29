package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/TeamGopher/burrow/build"
	"github.com/TeamGopher/burrow/catalog"
	"github.com/TeamGopher/burrow/generate"
	"github.com/TeamGopher/burrow/sandbox"
	"github.com/TeamGopher/burrow/server"
	"github.com/TeamGopher/burrow/vector"
)

// generateTimeout is the command timeout of "burrow generate".
const generateTimeout = 45 * time.Minute

// exitUnconfirmed is the exit code of a generate whose body verified against
// a model-written suite nobody has confirmed.
const exitUnconfirmed = 3

// generateClient is what "burrow generate" needs; tests replace it.
type generateClient interface {
	Generate(ctx context.Context, req build.GenerateRequest) (build.Result, error)
	Attempts(ctx context.Context, buildID string) ([]catalog.BuildAttempt, error)
	SuiteDigest(ctx context.Context, hash string) (string, error)
}

type realGenerateClient struct {
	st *catalog.Store
	b  *build.Builder
}

func (c realGenerateClient) Generate(ctx context.Context, req build.GenerateRequest) (build.Result, error) {
	return c.b.Generate(ctx, req)
}

func (c realGenerateClient) Attempts(ctx context.Context, id string) ([]catalog.BuildAttempt, error) {
	return c.st.BuildAttempts(ctx, id)
}

func (c realGenerateClient) SuiteDigest(ctx context.Context, hash string) (string, error) {
	info, err := c.st.VectorsInfo(ctx, hash)
	return info.Digest, err
}

// unconfirmedError reports a generate that ended unconfirmed. Its message is
// the hint printed on stderr, without the "burrow: " prefix.
type unconfirmedError struct{ key, digest string }

func (e *unconfirmedError) Error() string {
	return "confirm with: burrow vectors --confirm " + e.key + " " + e.digest
}

// newWriter returns the generate writer for the configured model server.
func newWriter() (generate.Model, error) {
	return generate.New(envOr("BURROW_LLM_URL", defaultLLMURL), envOr("BURROW_LLM_MODEL", defaultLLMModel))
}

// generateCommand runs "burrow generate <contract> [<vectors>]" under ctx,
// which a signal cancels, and the 45 minute command timeout. The request is
// loaded and validated, and the model server address checked, before the
// database is opened.
func generateCommand(ctx context.Context, stderr io.Writer, contractPath, vectorsPath string) (string, error) {
	c, err := loadContract(contractPath)
	if err != nil {
		return "", err
	}
	var suite vector.Suite
	if vectorsPath != "" {
		f, err := os.Open(vectorsPath)
		if err != nil {
			return "", err
		}
		suite, err = vector.Load(f)
		f.Close()
		if err != nil {
			return "", err
		}
	}
	if err := server.ValidateGenerate(server.GenerateInput{Contract: c, Vectors: suite, Lang: "go"}); err != nil {
		return "", err
	}
	w, err := newWriter()
	if err != nil {
		return "", err
	}
	return withPoolContext(ctx, generateTimeout, func(ctx context.Context, pool *pgxpool.Pool) (string, error) {
		st := catalog.NewStore(pool)
		b := &build.Builder{Store: st, Runner: sandbox.Runner{}, Writer: w}
		return generateOutput(ctx, realGenerateClient{st: st, b: b}, build.GenerateRequest{Contract: c, Vectors: suite, Origin: "cli"}, stderr)
	})
}

// generateOutput generates the Go rendering for req and returns the result
// line. Stderr gets the vector counts and one line per attempt: numbers and
// statuses, never code, vectors or prompts.
func generateOutput(ctx context.Context, c generateClient, req build.GenerateRequest, stderr io.Writer) (string, error) {
	key, err := req.Contract.Key()
	if err != nil {
		return "", err
	}
	res, err := c.Generate(ctx, req)
	var f *build.Failed
	id := res.BuildID
	if errors.As(err, &f) && id == "" {
		id = f.BuildID
	}
	if res.VectorsProposed > 0 {
		fmt.Fprintf(stderr, "vectors: proposed %d accepted %d\n", res.VectorsProposed, res.VectorsAccepted)
	}
	if id != "" {
		// A fresh context: the job may have ended because ctx did.
		actx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if at, aerr := c.Attempts(actx, id); aerr == nil {
			for _, a := range at {
				fmt.Fprintf(stderr, "attempt %d: %s\n", a.Attempt, a.Status)
			}
		}
	}
	switch {
	case errors.As(err, &f) && f.Class == "canceled" && ctx.Err() != nil:
		return "", &canceledError{id: f.BuildID}
	case errors.Is(err, context.Canceled) && ctx.Err() != nil:
		return "", &canceledError{id: id}
	case errors.As(err, &f):
		return "", fmt.Errorf("generate failed: %s after %d attempts (build %s)", f.Class, f.Attempts, f.BuildID)
	case errors.Is(err, catalog.ErrActiveBuild):
		return "", fmt.Errorf("%w; an earlier generate job for this function is still queued or running; if it was killed, run: burrow build --sweep", err)
	case err != nil:
		return "", err
	}
	if res.Unconfirmed {
		dctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		digest, derr := c.SuiteDigest(dctx, key.Hash)
		if derr != nil {
			return "", fmt.Errorf("read suite digest: %w", derr)
		}
		line := fmt.Sprintf("unconfirmed %s go v%d vectors model suite %s\n", key, res.Version, digest)
		return line, &unconfirmedError{key: key.String(), digest: digest}
	}
	if !res.Built {
		return fmt.Sprintf("exists %s go v%d\n", key, res.Rendering.Version), nil
	}
	return fmt.Sprintf("generated %s go v%d behavior %s attempts %d vectors %s\n",
		key, res.Rendering.Version, short12(res.Rendering.BehaviorHash), res.Attempts, res.VectorsSource), nil
}

// vectorsShowOutput prints the stored suite for ref as JSON and, on stderr,
// its source, confirmation state and digest.
func vectorsShowOutput(ctx context.Context, st *catalog.Store, ref string, stderr io.Writer) (string, error) {
	key, _, err := resolveKey(ctx, st, ref)
	if err != nil {
		return "", err
	}
	// The info first: a suite replaced between the reads shows a digest older
	// than the suite, and a confirm with it is refused as stale.
	info, err := st.VectorsInfo(ctx, key.Hash)
	if errors.Is(err, catalog.ErrNotFound) {
		return "", fmt.Errorf("no stored vectors for %s", key)
	}
	if err != nil {
		return "", err
	}
	suite, err := st.Vectors(ctx, key.Hash)
	if err != nil {
		return "", err
	}
	b, err := json.Marshal(suite)
	if err != nil {
		return "", err
	}
	fmt.Fprintf(stderr, "source %s confirmed %t suite %s\n", info.Source, info.Confirmed, info.Digest)
	return string(b) + "\n", nil
}

// vectorsConfirmOutput confirms the model suite of ref when its digest is
// digest, as the cli.
func vectorsConfirmOutput(ctx context.Context, st *catalog.Store, ref, digest string) (string, error) {
	if !behaviorHashRE.MatchString(digest) {
		return "", errors.New("digest must be 64 lowercase hex characters")
	}
	key, _, err := resolveKey(ctx, st, ref)
	if err != nil {
		return "", err
	}
	info, err := st.ConfirmVectors(ctx, key.Hash, digest, "cli")
	switch {
	case errors.Is(err, catalog.ErrSuiteDigest):
		return "", errors.New("stored vectors differ from the given digest; run burrow vectors --show again")
	case errors.Is(err, catalog.ErrNotFound):
		return "", fmt.Errorf("no stored vectors for %s", key)
	case err != nil:
		return "", err
	}
	r, err := st.VerifiedBody(ctx, key.Hash, "go")
	if errors.Is(err, catalog.ErrNotFound) {
		return fmt.Sprintf("confirmed %s suite %s not served\n", key, short12(info.Digest)), nil
	}
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("confirmed %s suite %s served go v%d\n", key, short12(info.Digest), r.Version), nil
}
