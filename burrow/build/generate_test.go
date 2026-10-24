package build

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/TeamGopher/burrow/catalog"
	"github.com/TeamGopher/burrow/contract"
	"github.com/TeamGopher/burrow/generate"
	"github.com/TeamGopher/burrow/plugin"
	"github.com/TeamGopher/burrow/plugin/gocode"
	"github.com/TeamGopher/burrow/sandbox"
	"github.com/TeamGopher/burrow/vector"
	"github.com/TeamGopher/burrow/verify"
)

const goodBehavior = "cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"

// fakeWriter scripts the model side of a generate job and records every call.
type fakeWriter struct {
	mu            sync.Mutex
	writes        []generate.Request
	proposes      int
	writeScript   func(n int, req generate.Request) (string, error)
	proposeScript func(n int, req generate.ProposeRequest) (vector.Suite, error)
}

func (f *fakeWriter) Name() string         { return "fakegen/g1" }
func (f *fakeWriter) ProposerName() string { return "fakegen/gv1" }

func (f *fakeWriter) Write(ctx context.Context, req generate.Request) (string, error) {
	f.mu.Lock()
	f.writes = append(f.writes, req)
	n := len(f.writes)
	f.mu.Unlock()
	if f.writeScript == nil {
		return goodCode, nil
	}
	return f.writeScript(n, req)
}

func (f *fakeWriter) Propose(ctx context.Context, req generate.ProposeRequest) (vector.Suite, error) {
	f.mu.Lock()
	f.proposes++
	n := f.proposes
	f.mu.Unlock()
	if f.proposeScript == nil {
		return nil, errors.New("unexpected Propose call")
	}
	return f.proposeScript(n, req)
}

func (f *fakeWriter) writeCalls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.writes)
}

func (f *fakeWriter) proposeCalls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.proposes
}

// goodCode is a body that passes both lints.
var goodCode = readExample("trim", "body.go.txt")

func readExample(dir, name string) string {
	b, err := os.ReadFile(filepath.Join("..", "examples", dir, name))
	if err != nil {
		panic(err)
	}
	return string(b)
}

// genEnv is an env whose function is the trim contract with no vectors and no
// renderings; suite is the trim suite and not yet stored.
type genEnv struct {
	*env
	c contract.Contract
}

func newGenEnv(t *testing.T) *genEnv {
	t.Helper()
	e := newEnv(t)
	c, err := contract.Load(strings.NewReader(readExample("trim", "contract.json")))
	if err != nil {
		t.Fatal(err)
	}
	vs, err := vector.Load(strings.NewReader(readExample("trim", "vectors.json")))
	if err != nil {
		t.Fatal(err)
	}
	key, _, err := e.st.Put(context.Background(), c)
	if err != nil {
		t.Fatal(err)
	}
	e.hash, e.suite = key.Hash, vs
	return &genEnv{env: e, c: c}
}

func (g *genEnv) genBuilder(w Writer, fv *fakeVerify) *Builder {
	b := g.builder(nil, fv)
	b.Writer = w
	return b
}

func (g *genEnv) req(vs vector.Suite) GenerateRequest {
	return GenerateRequest{Contract: g.c, Vectors: vs, Origin: "http", Correlation: "corr-1"}
}

func (g *genEnv) proposeAll() func(int, generate.ProposeRequest) (vector.Suite, error) {
	return func(int, generate.ProposeRequest) (vector.Suite, error) { return g.suite, nil }
}

func (g *genEnv) digest(t testing.TB) string {
	t.Helper()
	info, err := g.st.VectorsInfo(context.Background(), g.hash)
	if err != nil {
		t.Fatal(err)
	}
	return info.Digest
}

func (g *genEnv) servedMissing(t testing.TB) {
	t.Helper()
	if _, err := g.st.VerifiedBody(context.Background(), g.hash, "go"); !errors.Is(err, catalog.ErrNotFound) {
		t.Fatalf("a body is served: %v", err)
	}
}

func genPass() func(*env, testing.TB, string, []byte) (verify.Outcome, error) {
	return storeAs("go", "verified", goodBehavior, nil)
}

func goLang() plugin.Language { return gocode.Lang{} }

func TestGenerateCallerVectorsVerified(t *testing.T) {
	g := newGenEnv(t)
	w := &fakeWriter{}
	fv := newFV(t, genPass())
	b := g.genBuilder(w, fv)
	ctx := context.Background()
	start, err := b.PrepareGenerate(ctx, g.req(g.suite))
	if err != nil {
		t.Fatal(err)
	}
	if start.BuildID == "" || start.Served != nil || start.Pending || start.VectorsSource != "caller" || start.Hash != g.hash || start.Key == "" {
		t.Fatalf("%+v", start)
	}
	res, err := b.RunGenerate(ctx, start.BuildID)
	if err != nil {
		t.Fatal(err)
	}
	if !res.Built || res.Rendering.Version != 1 || res.Rendering.Body != goodCode || res.Attempts != 1 || res.ModelCalls != 1 ||
		res.VectorsSource != "caller" || res.Unconfirmed || res.Lang != "go" {
		t.Fatalf("%+v", res)
	}
	if w.proposeCalls() != 0 || w.writeCalls() != 1 {
		t.Fatalf("propose %d write %d", w.proposeCalls(), w.writeCalls())
	}
	if len(fv.calls) != 1 || fv.calls[0].lang != "go" || !fv.calls[0].opt.Repeat || fv.calls[0].opt.ExpectBehavior != "" {
		t.Fatalf("%+v", fv.calls)
	}
	req := w.writes[0]
	if req.Attempt != 1 || req.Conventions == "" || len(req.Examples) != len(g.suite) || req.PreviousCode != "" || req.Feedback != "" {
		t.Fatalf("%+v", req)
	}
	bd := g.build(t, start.BuildID)
	if bd.Kind != "generate" || bd.Status != "verified" || bd.Version == nil || *bd.Version != 1 || bd.VectorsSource != "caller" ||
		bd.Correlation != "corr-1" || bd.Translator != "fakegen/g1" || bd.Attempts != 1 {
		t.Fatalf("%+v", bd)
	}
	if at := g.attempts(t, start.BuildID); len(at) != 1 || at[0].Status != "verified" || at[0].Version != 1 {
		t.Fatalf("%+v", at)
	}
	g.released(t, "go")
}

func TestGenerateNoVectorsUnconfirmed(t *testing.T) {
	g := newGenEnv(t)
	w := &fakeWriter{proposeScript: nil}
	w.proposeScript = g.proposeAll()
	fv := newFV(t, genPass())
	b := g.genBuilder(w, fv)
	res, err := b.Generate(context.Background(), g.req(nil))
	if err != nil {
		t.Fatal(err)
	}
	if !res.Unconfirmed || res.Version != 1 || res.Built || res.Rendering.Body != "" || res.Rendering.Version != 0 ||
		res.VectorsSource != "model" || res.VectorsProposed != len(g.suite) || res.VectorsAccepted != len(g.suite) || res.ModelCalls != 2 || res.Attempts != 1 {
		t.Fatalf("%+v", res)
	}
	g.servedMissing(t)
	bd := g.build(t, res.BuildID)
	if bd.Status != "unconfirmed" || bd.Version == nil || *bd.Version != 1 || bd.VectorsSource != "model" ||
		bd.VectorsProposed == nil || *bd.VectorsProposed != len(g.suite) || bd.VectorsAccepted == nil || bd.FinishedAt == nil {
		t.Fatalf("%+v", bd)
	}
	info, err := g.st.VectorsInfo(context.Background(), g.hash)
	if err != nil || info.Source != "model" || info.Confirmed || info.Proposer != "fakegen/gv1" {
		t.Fatalf("%+v %v", info, err)
	}
	if _, err := g.st.ConfirmVectors(context.Background(), g.hash, info.Digest, "cli"); err != nil {
		t.Fatal(err)
	}
	r, err := g.st.VerifiedBody(context.Background(), g.hash, "go")
	if err != nil || r.Version != 1 {
		t.Fatalf("%+v %v", r, err)
	}
	g.released(t, "go")
}

func TestGenerateNoVectorsBelowFloor(t *testing.T) {
	g := newGenEnv(t)
	one := g.suite[:1]
	w := &fakeWriter{proposeScript: func(int, generate.ProposeRequest) (vector.Suite, error) { return one, nil }}
	fv := newFV(t, genPass())
	_, err := g.genBuilder(w, fv).Generate(context.Background(), g.req(nil))
	f := asFailed(t, err)
	if f.Class != "no_vectors" || w.writeCalls() != 0 {
		t.Fatalf("%+v", f)
	}
	bd := g.build(t, f.BuildID)
	if bd.VectorsProposed == nil || *bd.VectorsProposed != 1 || bd.VectorsAccepted == nil || *bd.VectorsAccepted != 0 {
		t.Fatalf("%+v", bd)
	}
}

func TestGenerateNoVectors(t *testing.T) {
	g := newGenEnv(t)
	bad := vector.Suite{{Name: "wrong arity", Category: "happy", Input: g.suite[0].Input[:0], Expect: g.suite[0].Expect}}
	w := &fakeWriter{proposeScript: func(int, generate.ProposeRequest) (vector.Suite, error) { return bad, nil }}
	fv := newFV(t, genPass())
	_, err := g.genBuilder(w, fv).Generate(context.Background(), g.req(nil))
	f := asFailed(t, err)
	if f.Class != "no_vectors" || f.ModelCalls != 1 || w.writeCalls() != 0 || len(fv.calls) != 0 {
		t.Fatalf("%+v", f)
	}
	if at := g.attempts(t, f.BuildID); len(at) != 0 {
		t.Fatalf("%+v", at)
	}
	bd := g.build(t, f.BuildID)
	if bd.Status != "failed" || bd.ErrorClass != "no_vectors" || bd.VectorsSource != "model" ||
		bd.VectorsProposed == nil || *bd.VectorsProposed != 1 || bd.VectorsAccepted == nil || *bd.VectorsAccepted != 0 {
		t.Fatalf("%+v", bd)
	}
	if _, err := g.st.VectorsInfo(context.Background(), g.hash); !errors.Is(err, catalog.ErrNotFound) {
		t.Fatalf("a suite was stored: %v", err)
	}
	g.released(t, "go")
}

func TestGenerateProposerTwoFailures(t *testing.T) {
	noBackoff(t)
	g := newGenEnv(t)
	w := &fakeWriter{proposeScript: func(int, generate.ProposeRequest) (vector.Suite, error) {
		return nil, fmt.Errorf("%w: %w", generate.ErrProposer, generate.ErrBadAnswer)
	}}
	_, err := g.genBuilder(w, newFV(t, genPass())).Generate(context.Background(), g.req(nil))
	f := asFailed(t, err)
	if f.Class != "proposer_parse" || f.ModelCalls != 2 || w.proposeCalls() != 2 || w.writeCalls() != 0 {
		t.Fatalf("%+v", f)
	}
	if bd := g.build(t, f.BuildID); bd.Status != "failed" || bd.ErrorClass != "proposer_parse" {
		t.Fatalf("%+v", bd)
	}
	g.released(t, "go")
}

func TestGenerateProposerRetrySucceeds(t *testing.T) {
	noBackoff(t)
	g := newGenEnv(t)
	w := &fakeWriter{proposeScript: func(n int, _ generate.ProposeRequest) (vector.Suite, error) {
		if n == 1 {
			return nil, fmt.Errorf("%w: %w", generate.ErrProposer, generate.ErrTransport)
		}
		return g.suite, nil
	}}
	res, err := g.genBuilder(w, newFV(t, genPass())).Generate(context.Background(), g.req(nil))
	if err != nil || !res.Unconfirmed || res.ModelCalls != 3 {
		t.Fatalf("%+v %v", res, err)
	}
}

func TestGenerateProposerLosesToCaller(t *testing.T) {
	g := newGenEnv(t)
	proposed := g.suite[:1]
	w := &fakeWriter{}
	w.proposeScript = func(int, generate.ProposeRequest) (vector.Suite, error) {
		// a caller stores its own suite while the model is thinking
		if err := g.st.PutVectors(context.Background(), g.hash, g.suite); err != nil {
			t.Error(err)
		}
		return proposed, nil
	}
	fv := newFV(t, genPass())
	res, err := g.genBuilder(w, fv).Generate(context.Background(), g.req(nil))
	if err != nil {
		t.Fatal(err)
	}
	if res.VectorsSource != "caller" || res.Unconfirmed || !res.Built || res.Rendering.Version != 1 || res.ModelCalls != 2 {
		t.Fatalf("%+v", res)
	}
	if len(w.writes) != 1 || len(w.writes[0].Examples) != len(g.suite) {
		t.Fatalf("writer saw %d examples", len(w.writes[0].Examples))
	}
	if bd := g.build(t, res.BuildID); bd.VectorsSource != "caller" || bd.Status != "verified" {
		t.Fatalf("%+v", bd)
	}
	info, _ := g.st.VectorsInfo(context.Background(), g.hash)
	if info.Source != "caller" {
		t.Fatalf("%+v", info)
	}
}

func TestGenerateLintNoSandbox(t *testing.T) {
	g := newGenEnv(t)
	bad := "package main\n\nimport \"time\"\n\nfunc Run(in In) (Out, error) { _ = time.Now(); return Out{}, nil }\n"
	w := &fakeWriter{writeScript: func(n int, _ generate.Request) (string, error) {
		if n == 1 {
			return bad, nil
		}
		return goodCode, nil
	}}
	fv := newFV(t, genPass())
	res, err := g.genBuilder(w, fv).Generate(context.Background(), g.req(g.suite))
	if err != nil {
		t.Fatal(err)
	}
	if !res.Built || res.Attempts != 2 || res.ModelCalls != 2 || len(fv.calls) != 1 {
		t.Fatalf("%+v verify calls %d", res, len(fv.calls))
	}
	at := g.attempts(t, res.BuildID)
	if len(at) != 2 || at[0].Status != "lint_error" || at[0].Version != 0 || at[1].Status != "verified" {
		t.Fatalf("%+v", at)
	}
	if !strings.Contains(at[0].Detail, "time") {
		t.Fatalf("detail %q", at[0].Detail)
	}
	r2 := w.writes[1]
	if r2.Attempt != 2 || r2.PreviousCode != bad || !strings.Contains(r2.Feedback, "time") {
		t.Fatalf("%+v", r2)
	}
	g.released(t, "go")
}

func TestGenerateFourAttemptsExhausted(t *testing.T) {
	g := newGenEnv(t)
	w := &fakeWriter{writeScript: func(n int, _ generate.Request) (string, error) {
		return fmt.Sprintf("%s// try %d\n", goodCode, n), nil
	}}
	fv := newFV(t, vectorsStep("go", g.suite[0].Name))
	_, err := g.genBuilder(w, fv).Generate(context.Background(), g.req(g.suite))
	f := asFailed(t, err)
	if f.Class != "generation_exhausted" || f.Attempts != 4 || f.ModelCalls != 4 || len(fv.calls) != 4 {
		t.Fatalf("%+v verify %d", f, len(fv.calls))
	}
	at := g.attempts(t, f.BuildID)
	if len(at) != 4 {
		t.Fatalf("%+v", at)
	}
	for _, a := range at {
		if a.Status != "candidate" {
			t.Fatalf("%+v", at)
		}
	}
	if !strings.Contains(w.writes[1].Feedback, g.suite[0].Name) || w.writes[3].PreviousCode != fmt.Sprintf("%s// try 3\n", goodCode) {
		t.Fatalf("feedback %q", w.writes[1].Feedback)
	}
	g.servedMissing(t)
	if bd := g.build(t, f.BuildID); bd.Status != "failed" || bd.ErrorClass != "generation_exhausted" || bd.Attempts != 4 {
		t.Fatalf("%+v", bd)
	}
	g.released(t, "go")
}

func TestGenerateGeneratorErrors(t *testing.T) {
	noBackoff(t)
	g := newGenEnv(t)
	w := &fakeWriter{writeScript: func(int, generate.Request) (string, error) {
		return "", fmt.Errorf("%w: %w", generate.ErrGenerator, generate.ErrTimeout)
	}}
	fv := newFV(t, genPass())
	_, err := g.genBuilder(w, fv).Generate(context.Background(), g.req(g.suite))
	f := asFailed(t, err)
	if f.Class != "generator_timeout" || f.Attempts != 2 || f.ModelCalls != 2 || len(fv.calls) != 0 {
		t.Fatalf("%+v", f)
	}
	at := g.attempts(t, f.BuildID)
	if len(at) != 2 || at[0].Status != "generator_error" || at[0].Detail != "generator_timeout: generation failed" {
		t.Fatalf("%+v", at)
	}
}

func TestGenerateGeneratorErrorThenSuccess(t *testing.T) {
	noBackoff(t)
	g := newGenEnv(t)
	w := &fakeWriter{writeScript: func(n int, _ generate.Request) (string, error) {
		if n == 1 {
			return "", fmt.Errorf("%w: %w", generate.ErrGenerator, generate.ErrTransport)
		}
		return goodCode, nil
	}}
	res, err := g.genBuilder(w, newFV(t, genPass())).Generate(context.Background(), g.req(g.suite))
	if err != nil || !res.Built || res.Attempts != 2 || res.ModelCalls != 2 {
		t.Fatalf("%+v %v", res, err)
	}
	if at := g.attempts(t, res.BuildID); len(at) != 2 || at[0].Status != "generator_error" {
		t.Fatalf("%+v", at)
	}
}

func TestGenerateGeneratorErrorsNotConsecutive(t *testing.T) {
	noBackoff(t)
	g := newGenEnv(t)
	w := &fakeWriter{writeScript: func(n int, _ generate.Request) (string, error) {
		if n == 1 || n == 3 {
			return "", fmt.Errorf("%w: %w", generate.ErrGenerator, generate.ErrTransport)
		}
		return goodCode, nil
	}}
	fv := newFV(t, vectorsStep("go", g.suite[0].Name), genPass())
	res, err := g.genBuilder(w, fv).Generate(context.Background(), g.req(g.suite))
	if err != nil || !res.Built || res.Attempts != 4 {
		t.Fatalf("%+v %v", res, err)
	}
}

func TestGenerateStoreWinsBetweenAttempts(t *testing.T) {
	g := newGenEnv(t)
	step := func(e *env, tb testing.TB, hash string, body []byte) (verify.Outcome, error) {
		o, err := vectorsStep("go", g.suite[0].Name)(e, tb, hash, body)
		// a POST /v1/store lands while the job is working
		e.put(tb, "go", "stored by hand", refBehavior, "verified")
		return o, err
	}
	w := &fakeWriter{}
	res, err := g.genBuilder(w, newFV(t, step)).Generate(context.Background(), g.req(g.suite))
	if err != nil {
		t.Fatal(err)
	}
	if res.Built || res.Rendering.Body != "stored by hand" || res.Rendering.Version != 2 || w.writeCalls() != 1 || res.Attempts != 1 {
		t.Fatalf("%+v writes %d", res, w.writeCalls())
	}
	bd := g.build(t, res.BuildID)
	if bd.Status != "verified" || bd.Version == nil || *bd.Version != 2 {
		t.Fatalf("%+v", bd)
	}
	if at := g.attempts(t, res.BuildID); len(at) != 1 {
		t.Fatalf("%+v", at)
	}
}

func TestGenerateSuiteChangedAborts(t *testing.T) {
	g := newGenEnv(t)
	fv := newFV(t, failWith(fmt.Errorf("put rendering: %w", catalog.ErrSuiteChanged)))
	w := &fakeWriter{}
	_, err := g.genBuilder(w, fv).Generate(context.Background(), g.req(g.suite))
	f := asFailed(t, err)
	if f.Class != "suite_changed" || w.writeCalls() != 1 || len(fv.calls) != 1 {
		t.Fatalf("%+v", f)
	}
	if bd := g.build(t, f.BuildID); bd.Status != "failed" || bd.ErrorClass != "suite_changed" {
		t.Fatalf("%+v", bd)
	}
	g.released(t, "go")
}

func TestGenerateSupersededAfterVerifyIsSuiteChanged(t *testing.T) {
	g := newGenEnv(t)
	other := g.suite[:2]
	step := func(e *env, tb testing.TB, hash string, body []byte) (verify.Outcome, error) {
		o, err := genPass()(e, tb, hash, body)
		// a caller supersedes the unconfirmed model suite after the rendering was stored
		if perr := g.st.PutVectors(context.Background(), hash, other); perr != nil {
			tb.Error(perr)
		}
		return o, err
	}
	w := &fakeWriter{}
	w.proposeScript = g.proposeAll()
	_, err := g.genBuilder(w, newFV(t, step)).Generate(context.Background(), g.req(nil))
	f := asFailed(t, err)
	if f.Class != "suite_changed" {
		t.Fatalf("%+v", f)
	}
	g.servedMissing(t)
}

func TestGeneratePreparePending(t *testing.T) {
	g := newGenEnv(t)
	w := &fakeWriter{}
	w.proposeScript = g.proposeAll()
	b := g.genBuilder(w, newFV(t, genPass()))
	first, err := b.Generate(context.Background(), g.req(nil))
	if err != nil || !first.Unconfirmed {
		t.Fatalf("%+v %v", first, err)
	}
	n := g.buildCount(t)
	start, err := b.PrepareGenerate(context.Background(), g.req(nil))
	if err != nil {
		t.Fatal(err)
	}
	if !start.Pending || start.BuildID != first.BuildID || start.Served != nil || g.buildCount(t) != n {
		t.Fatalf("%+v builds %d -> %d", start, n, g.buildCount(t))
	}
	again, err := b.Generate(context.Background(), g.req(nil))
	if err != nil || !again.Unconfirmed || again.BuildID != first.BuildID || again.Version != 1 || again.Rendering.Body != "" || w.writeCalls() != 1 {
		t.Fatalf("%+v %v", again, err)
	}
	// the caller sends the same suite: it confirms, and the function is served
	start, err = b.PrepareGenerate(context.Background(), g.req(g.suite))
	if err != nil || start.Served == nil || start.Pending || start.BuildID != "" {
		t.Fatalf("%+v %v", start, err)
	}
}

func TestGeneratePreparePendingWithoutBuild(t *testing.T) {
	g := newGenEnv(t)
	ctx := context.Background()
	if _, err := g.st.PutModelVectors(ctx, g.hash, g.suite, "x/gv1"); err != nil {
		t.Fatal(err)
	}
	g.put(t, "go", goodCode, goodBehavior, "verified")
	start, err := g.genBuilder(&fakeWriter{}, newFV(t)).PrepareGenerate(ctx, g.req(nil))
	if err != nil || !start.Pending || start.BuildID != "" {
		t.Fatalf("%+v %v", start, err)
	}
}

func TestGeneratePrepareServed(t *testing.T) {
	g := newGenEnv(t)
	ctx := context.Background()
	if err := g.st.PutVectors(ctx, g.hash, g.suite); err != nil {
		t.Fatal(err)
	}
	g.put(t, "go", goodCode, goodBehavior, "verified")
	start, err := g.genBuilder(&fakeWriter{}, newFV(t)).PrepareGenerate(ctx, g.req(g.suite))
	if err != nil || start.Served == nil || start.Served.Body != goodCode || start.BuildID != "" || start.Pending || g.buildCount(t) != 0 {
		t.Fatalf("%+v %v", start, err)
	}
}

func TestGeneratePrepareErrors(t *testing.T) {
	g := newGenEnv(t)
	ctx := context.Background()
	if _, err := (&Builder{Store: g.st}).PrepareGenerate(ctx, g.req(nil)); err == nil {
		t.Error("no writer accepted")
	}
	b := g.genBuilder(&fakeWriter{}, newFV(t))
	if err := g.st.PutVectors(ctx, g.hash, g.suite); err != nil {
		t.Fatal(err)
	}
	if _, err := b.PrepareGenerate(ctx, g.req(g.suite[:1])); !errors.Is(err, catalog.ErrVectorsExist) {
		t.Errorf("different caller suite: %v", err)
	}
	r := g.req(nil)
	r.Origin = "bogus"
	if _, err := b.PrepareGenerate(ctx, r); err == nil {
		t.Error("bad origin accepted")
	}
	if g.buildCount(t) != 0 {
		t.Error("a build row was left behind")
	}
}

// insertSecondJob queues a second generate build for the function by SQL: the
// catalog refuses a second active one, but RunGenerate must stay correct
// without that guard.
func (g *genEnv) insertSecondJob(t *testing.T, id string) string {
	t.Helper()
	if _, err := g.pool.Exec(context.Background(),
		`insert into builds (id, intent_hash, lang, origin, status, translator, kind)
		 values ($1, $2, 'go', 'cli', 'queued', 'x/g1', 'generate')`, id, g.hash); err != nil {
		t.Fatal(err)
	}
	return id
}

func TestGenerateConcurrentSerialize(t *testing.T) {
	g := newGenEnv(t)
	started := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	w := &fakeWriter{writeScript: func(int, generate.Request) (string, error) {
		once.Do(func() { close(started) })
		<-release
		return goodCode, nil
	}}
	fv := newFV(t, genPass())
	b := g.genBuilder(w, fv)
	ctx := context.Background()
	s1, err := b.PrepareGenerate(ctx, g.req(g.suite))
	if err != nil || s1.BuildID == "" {
		t.Fatalf("%+v %v", s1, err)
	}
	// The catalog allows one active generate build per function, so the
	// second job is inserted directly: this test exercises the (hash, go)
	// lock inside RunGenerate, which must hold even without that guard.
	if _, err := b.PrepareGenerate(ctx, g.req(g.suite)); !errors.Is(err, catalog.ErrActiveBuild) {
		t.Fatalf("second prepare: %v", err)
	}
	s2 := GenerateStart{BuildID: g.insertSecondJob(t, strings.Repeat("c", 32))}
	type out struct {
		res Result
		err error
	}
	results := make(chan out, 2)
	run := func(id string) {
		res, err := b.RunGenerate(ctx, id)
		results <- out{res, err}
	}
	go run(s1.BuildID)
	<-started
	go run(s2.BuildID)
	close(release)
	got := map[string]Result{}
	for i := 0; i < 2; i++ {
		select {
		case o := <-results:
			if o.err != nil {
				t.Fatal(o.err)
			}
			got[o.res.BuildID] = o.res
		case <-time.After(60 * time.Second):
			t.Fatal("jobs did not finish")
		}
	}
	first, second := got[s1.BuildID], got[s2.BuildID]
	if w.writeCalls() != 1 || len(fv.calls) != 1 {
		t.Fatalf("writes %d verifies %d", w.writeCalls(), len(fv.calls))
	}
	if !first.Built || second.Built || second.Attempts != 0 || second.ModelCalls != 0 || second.Rendering.Version != first.Rendering.Version {
		t.Fatalf("first %+v second %+v", first, second)
	}
	for _, r := range []Result{first, second} {
		if bd := g.build(t, r.BuildID); bd.Status != "verified" || bd.Version == nil || *bd.Version != r.Rendering.Version {
			t.Fatalf("%+v", bd)
		}
	}
	g.released(t, "go")
}

func TestGenerateSecondJobSeesPendingAfterLock(t *testing.T) {
	g := newGenEnv(t)
	w := &fakeWriter{}
	w.proposeScript = g.proposeAll()
	b := g.genBuilder(w, newFV(t, genPass()))
	ctx := context.Background()
	s1, _ := b.PrepareGenerate(ctx, g.req(nil))
	s2 := GenerateStart{BuildID: g.insertSecondJob(t, strings.Repeat("d", 32))}
	if _, err := b.RunGenerate(ctx, s1.BuildID); err != nil {
		t.Fatal(err)
	}
	res, err := b.RunGenerate(ctx, s2.BuildID)
	if err != nil || !res.Unconfirmed || res.Version != 1 || res.Rendering.Body != "" || res.Attempts != 0 || res.ModelCalls != 0 {
		t.Fatalf("%+v %v", res, err)
	}
	bd := g.build(t, s2.BuildID)
	if bd.Status != "unconfirmed" || bd.Version == nil || *bd.Version != 1 {
		t.Fatalf("%+v", bd)
	}
	if w.writeCalls() != 1 || w.proposeCalls() != 1 {
		t.Fatalf("writes %d proposes %d", w.writeCalls(), w.proposeCalls())
	}
}

func TestGenerateStoredSuiteInvalid(t *testing.T) {
	g := newGenEnv(t)
	// a stored suite that no longer fits the contract (two inputs for a one-input function)
	bad := vector.Suite{{Name: "two inputs", Category: "happy", Input: append(g.suite[0].Input, g.suite[0].Input...), Expect: g.suite[0].Expect}}
	body, _ := json.Marshal(bad)
	if _, err := g.pool.Exec(context.Background(), `insert into test_vectors (intent_hash, vectors) values ($1, $2)`, g.hash, body); err != nil {
		t.Fatal(err)
	}
	w := &fakeWriter{}
	fv := newFV(t, genPass())
	b := g.genBuilder(w, fv)
	start, err := b.PrepareGenerate(context.Background(), g.req(nil))
	if err != nil || start.VectorsSource != "caller" {
		t.Fatalf("%+v %v", start, err)
	}
	_, err = b.RunGenerate(context.Background(), start.BuildID)
	f := asFailed(t, err)
	if f.Class != "vectors_rejected" || w.writeCalls() != 0 || w.proposeCalls() != 0 || len(fv.calls) != 0 {
		t.Fatalf("%+v", f)
	}
}

func TestGenerateEffectfulContractIsContractError(t *testing.T) {
	g := newGenEnv(t)
	c := g.c
	c.Effects = []string{"network"}
	key, _, err := g.st.Put(context.Background(), c)
	if err != nil {
		t.Fatal(err)
	}
	g.hash = key.Hash
	w := &fakeWriter{}
	req := g.req(nil)
	req.Contract = c
	_, err = g.genBuilder(w, newFV(t, genPass())).Generate(context.Background(), req)
	f := asFailed(t, err)
	if f.Class != "contract" || w.writeCalls() != 0 || w.proposeCalls() != 0 {
		t.Fatalf("%+v", f)
	}
}

func TestGenerateCanceled(t *testing.T) {
	g := newGenEnv(t)
	ctx, cancel := context.WithCancel(context.Background())
	inWrite := make(chan struct{})
	w := &fakeWriter{}
	w.writeScript = func(int, generate.Request) (string, error) {
		close(inWrite)
		<-ctx.Done()
		return "", fmt.Errorf("%w: %w", generate.ErrGenerator, generate.ErrCanceled)
	}
	b := g.genBuilder(w, newFV(t, genPass()))
	start, err := b.PrepareGenerate(context.Background(), g.req(g.suite))
	if err != nil {
		t.Fatal(err)
	}
	go func() { <-inWrite; cancel() }()
	_, err = b.RunGenerate(ctx, start.BuildID)
	f := asFailed(t, err)
	if f.Class != "canceled" || !errors.Is(err, context.Canceled) {
		t.Fatalf("%+v %v", f, err)
	}
	if bd := g.build(t, start.BuildID); bd.Status != "failed" || bd.ErrorClass != "canceled" {
		t.Fatalf("%+v", bd)
	}
	g.released(t, "go")
}

func TestGenerateNondeterministicAborts(t *testing.T) {
	g := newGenEnv(t)
	fv := newFV(t, failWith(fmt.Errorf("%w", verify.ErrNondeterministic)))
	w := &fakeWriter{}
	_, err := g.genBuilder(w, fv).Generate(context.Background(), g.req(g.suite))
	f := asFailed(t, err)
	if f.Class != "nondeterministic" || w.writeCalls() != 1 {
		t.Fatalf("%+v", f)
	}
	at := g.attempts(t, f.BuildID)
	if len(at) != 1 || at[0].Status != "sandbox_error" || !strings.Contains(at[0].Detail, "nondeterministic") {
		t.Fatalf("%+v", at)
	}
	g.servedMissing(t)
}

func TestGenerateVerifierInvariants(t *testing.T) {
	cases := map[string]func(*env, testing.TB, string, []byte) (verify.Outcome, error){
		"no version": func(*env, testing.TB, string, []byte) (verify.Outcome, error) {
			return verify.Outcome{Status: "verified", BehaviorHash: goodBehavior}, nil
		},
		"bad hash": func(*env, testing.TB, string, []byte) (verify.Outcome, error) {
			return verify.Outcome{Version: 1, Status: "verified", BehaviorHash: "xyz"}, nil
		},
		"candidate without error": func(*env, testing.TB, string, []byte) (verify.Outcome, error) {
			return verify.Outcome{Version: 1, Status: "candidate", BehaviorHash: goodBehavior}, nil
		},
	}
	for name, step := range cases {
		t.Run(name, func(t *testing.T) {
			g := newGenEnv(t)
			w := &fakeWriter{}
			_, err := g.genBuilder(w, newFV(t, step)).Generate(context.Background(), g.req(g.suite))
			f := asFailed(t, err)
			if f.Class != "invariant" || w.writeCalls() != 1 {
				t.Fatalf("%+v", f)
			}
			g.servedMissing(t)
		})
	}
}

func TestGenerateUpstreamAborts(t *testing.T) {
	g := newGenEnv(t)
	fv := newFV(t, failWith(errors.New("run sandbox: podman error: no such image")))
	_, err := g.genBuilder(&fakeWriter{}, fv).Generate(context.Background(), g.req(g.suite))
	if f := asFailed(t, err); f.Class != "upstream" || len(fv.calls) != 1 {
		t.Fatalf("%+v", f)
	}
}

func TestGenerateRetriesCompileAndTimeout(t *testing.T) {
	g := newGenEnv(t)
	fv := newFV(t,
		failWith(fmt.Errorf("run sandbox: %w: main.go:3: undefined: x", sandbox.ErrCompile)),
		failWith(fmt.Errorf("run sandbox: %w", sandbox.ErrTimeout)),
		genPass())
	w := &fakeWriter{}
	res, err := g.genBuilder(w, fv).Generate(context.Background(), g.req(g.suite))
	if err != nil || !res.Built || res.Attempts != 3 {
		t.Fatalf("%+v %v", res, err)
	}
	at := g.attempts(t, res.BuildID)
	if at[0].Status != "compile_error" || at[1].Status != "timeout" || !strings.Contains(w.writes[1].Feedback, "undefined: x") {
		t.Fatalf("%+v feedback %q", at, w.writes[1].Feedback)
	}
}

func TestGenerateModelSlotAroundCallsOnly(t *testing.T) {
	g := newGenEnv(t)
	var mu sync.Mutex
	held := 0
	maxHeld := 0
	w := &fakeWriter{}
	w.proposeScript = func(int, generate.ProposeRequest) (vector.Suite, error) {
		mu.Lock()
		defer mu.Unlock()
		if held != 1 {
			return nil, errors.New("slot not held in Propose")
		}
		return g.suite, nil
	}
	w.writeScript = func(int, generate.Request) (string, error) {
		mu.Lock()
		defer mu.Unlock()
		if held != 1 {
			return "", errors.New("slot not held in Write")
		}
		return goodCode, nil
	}
	fv := newFV(t, func(e *env, tb testing.TB, h string, b []byte) (verify.Outcome, error) {
		mu.Lock()
		if held != 0 {
			tb.Error("slot held during verify")
		}
		mu.Unlock()
		return genPass()(e, tb, h, b)
	})
	b := g.genBuilder(w, fv)
	b.Slot = func(ctx context.Context) (func(), error) {
		mu.Lock()
		held++
		maxHeld = max(maxHeld, held)
		mu.Unlock()
		return func() { mu.Lock(); held--; mu.Unlock() }, nil
	}
	res, err := b.Generate(context.Background(), g.req(nil))
	if err != nil || !res.Unconfirmed || maxHeld != 1 || held != 0 {
		t.Fatalf("%+v %v max %d held %d", res, err, maxHeld, held)
	}
}

func TestGenerateSlotError(t *testing.T) {
	g := newGenEnv(t)
	b := g.genBuilder(&fakeWriter{}, newFV(t, genPass()))
	b.Slot = func(ctx context.Context) (func(), error) { return nil, errors.New("slot closed") }
	_, err := b.Generate(context.Background(), g.req(g.suite))
	if f := asFailed(t, err); f.Class != "upstream" || f.ModelCalls != 0 {
		t.Fatalf("%+v", f)
	}
}

func TestRunGenerateRejectsWrongBuild(t *testing.T) {
	g := newGenEnv(t)
	ctx := context.Background()
	if err := g.st.PutVectors(ctx, g.hash, g.suite); err != nil {
		t.Fatal(err)
	}
	g.put(t, "go", "package main // reference", refBehavior, "verified")
	b := g.genBuilder(&fakeWriter{}, newFV(t, genPass()))
	b.Translator = &fakeTranslator{}
	_, tid, err := b.Prepare(ctx, g.hash, "python", "cli")
	if err != nil || tid == "" {
		t.Fatalf("%q %v", tid, err)
	}
	if _, err := b.RunGenerate(ctx, tid); err == nil {
		t.Error("RunGenerate ran a translate build")
	}
	gid, err := g.st.CreateGenerateBuild(ctx, g.hash, "cli", "x/g1", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.Run(ctx, gid); err == nil {
		t.Error("Run ran a generate build")
	}
	if bd := g.build(t, gid); bd.Status != "queued" {
		t.Errorf("%+v", bd)
	}
}

// fakePodman writes an executable that stands in for podman. It echoes the
// nonce it reads from stdin and prints the contents of the next response file;
// the last file is repeated.
func fakePodman(t *testing.T, responses ...[]byte) (sandbox.Runner, string) {
	t.Helper()
	dir := t.TempDir()
	for i, r := range responses {
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("resp%d", i)), r, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	script := fmt.Sprintf(`#!/bin/sh
dir=%q
n=$(cat "$dir/count" 2>/dev/null || echo 0)
n=$((n+1))
echo $n > "$dir/count"
last=%d
[ $n -gt $last ] && n=$last
nonce=$(sed -n 's/.*"nonce":"\([0-9a-f]*\)".*/\1/p')
sed "s/NONCE/$nonce/" "$dir/resp$((n-1))"
`, dir, len(responses))
	p := filepath.Join(dir, "podman")
	if err := os.WriteFile(p, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return sandbox.Runner{Podman: p, LockPath: filepath.Join(dir, "lock")}, dir
}

// harnessResponseReversed is the answer to a run whose vectors were sent in
// reverse order (the second pass of Options.Repeat).
func (g *genEnv) harnessResponseReversed(t testing.TB) []byte {
	t.Helper()
	var results []map[string]any
	for i := len(g.suite) - 1; i >= 0; i-- {
		results = append(results, map[string]any{"output": g.suite[i].Expect.Output})
	}
	b, err := json.Marshal(map[string]any{"nonce": "NONCE", "results": results})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func (g *genEnv) harnessResponse(t testing.TB, breakFirst bool) []byte {
	t.Helper()
	var results []map[string]any
	for _, v := range g.suite {
		results = append(results, map[string]any{"output": v.Expect.Output})
	}
	if breakFirst {
		results[0] = map[string]any{"output": []string{"wrong"}}
	}
	b, err := json.Marshal(map[string]any{"nonce": "NONCE", "results": results})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func runCount(t *testing.T, dir string) string {
	b, err := os.ReadFile(filepath.Join(dir, "count"))
	if err != nil {
		return "0"
	}
	return strings.TrimSpace(string(b))
}

func TestVerifyRepeatRefusesNondeterministicBody(t *testing.T) {
	g := newGenEnv(t)
	ctx := context.Background()
	if err := g.st.PutVectors(ctx, g.hash, g.suite); err != nil {
		t.Fatal(err)
	}
	runner, dir := fakePodman(t, g.harnessResponse(t, false), g.harnessResponse(t, true))
	lang := goLang()
	_, err := verify.VerifyLang(ctx, g.st, runner, lang, g.hash, []byte(goodCode), verify.Options{Repeat: true})
	if !errors.Is(err, verify.ErrNondeterministic) {
		t.Fatalf("got %v", err)
	}
	if runCount(t, dir) != "2" {
		t.Fatalf("runs %s", runCount(t, dir))
	}
	var n int
	if err := g.pool.QueryRow(ctx, `select count(*) from renderings where intent_hash = $1`, g.hash).Scan(&n); err != nil || n != 0 {
		t.Fatalf("renderings %d %v", n, err)
	}
	g.servedMissing(t)
}

func TestVerifyRepeatStoresStableBody(t *testing.T) {
	g := newGenEnv(t)
	ctx := context.Background()
	if err := g.st.PutVectors(ctx, g.hash, g.suite); err != nil {
		t.Fatal(err)
	}
	good := g.harnessResponse(t, false)
	runner, dir := fakePodman(t, good, g.harnessResponseReversed(t))
	out, err := verify.VerifyLang(ctx, g.st, runner, goLang(), g.hash, []byte(goodCode), verify.Options{Repeat: true})
	if err != nil || out.Status != "verified" || out.Version != 1 || runCount(t, dir) != "2" {
		t.Fatalf("%+v %v runs %s", out, err, runCount(t, dir))
	}
}

func TestVerifyWithoutRepeatRunsOnce(t *testing.T) {
	g := newGenEnv(t)
	ctx := context.Background()
	if err := g.st.PutVectors(ctx, g.hash, g.suite); err != nil {
		t.Fatal(err)
	}
	runner, dir := fakePodman(t, g.harnessResponse(t, false), g.harnessResponse(t, true))
	out, err := verify.VerifyLang(ctx, g.st, runner, goLang(), g.hash, []byte(goodCode), verify.Options{})
	if err != nil || out.Status != "verified" || runCount(t, dir) != "1" {
		t.Fatalf("%+v %v runs %s", out, err, runCount(t, dir))
	}
}

func TestVerifyRepeatSkippedForFailingBody(t *testing.T) {
	g := newGenEnv(t)
	ctx := context.Background()
	if err := g.st.PutVectors(ctx, g.hash, g.suite); err != nil {
		t.Fatal(err)
	}
	runner, dir := fakePodman(t, g.harnessResponse(t, true))
	_, err := verify.VerifyLang(ctx, g.st, runner, goLang(), g.hash, []byte(goodCode), verify.Options{Repeat: true})
	var f *verify.Failures
	if !errors.As(err, &f) || runCount(t, dir) != "1" {
		t.Fatalf("%v runs %s", err, runCount(t, dir))
	}
}

// A suite replaced between attempts ends the job as suite_changed before the
// next model call.
func TestGenerateSuiteChangedBetweenAttempts(t *testing.T) {
	g := newGenEnv(t)
	other := g.suite[:2]
	w := &fakeWriter{writeScript: func(n int, _ generate.Request) (string, error) {
		return fmt.Sprintf("%s// try %d\n", goodCode, n), nil
	}}
	w.proposeScript = g.proposeAll()
	step := func(e *env, tb testing.TB, hash string, body []byte) (verify.Outcome, error) {
		o, err := vectorsStep("go", g.suite[0].Name)(e, tb, hash, body)
		// a caller supersedes the unconfirmed model suite after the first attempt
		if perr := g.st.PutVectors(context.Background(), hash, other); perr != nil {
			tb.Error(perr)
		}
		return o, err
	}
	fv := newFV(t, step)
	_, err := g.genBuilder(w, fv).Generate(context.Background(), g.req(nil))
	f := asFailed(t, err)
	if f.Class != "suite_changed" || w.writeCalls() != 1 || len(fv.calls) != 1 || f.Attempts != 1 {
		t.Fatalf("%+v writes %d verifies %d", f, w.writeCalls(), len(fv.calls))
	}
	g.released(t, "go")
}
