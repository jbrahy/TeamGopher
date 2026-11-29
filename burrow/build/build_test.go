package build

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/TeamGopher/burrow/catalog"
	"github.com/TeamGopher/burrow/contract"
	"github.com/TeamGopher/burrow/plugin"
	"github.com/TeamGopher/burrow/plugin/gocode"
	"github.com/TeamGopher/burrow/plugin/langs"
	"github.com/TeamGopher/burrow/sandbox"
	"github.com/TeamGopher/burrow/translate"
	"github.com/TeamGopher/burrow/vector"
	"github.com/TeamGopher/burrow/verify"
)

const refBehavior = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
const otherBehavior = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"

// fakeLang is a non-Go language that borrows the Go plug-in's behavior.
type fakeLang struct {
	gocode.Lang
	name    string
	convErr error
}

func (l fakeLang) Name() string { return l.name }

func (l fakeLang) Conventions(c contract.Contract) (string, error) {
	if l.convErr != nil {
		return "", l.convErr
	}
	return l.Lang.Conventions(c)
}

func fakeLookup(name string) (plugin.Language, error) {
	switch name {
	case "python", "perl":
		return fakeLang{name: name}, nil
	case "go":
		return gocode.Lang{}, nil
	case "broken":
		return fakeLang{name: name, convErr: errors.New("conventions exploded")}, nil
	case "badcontract":
		return fakeLang{name: name, convErr: plugin.InputError(errors.New("effects not supported"), true)}, nil
	}
	return nil, fmt.Errorf("%w %q", langs.ErrUnknownLanguage, name)
}

type env struct {
	st    *catalog.Store
	pool  *pgxpool.Pool
	hash  string
	suite vector.Suite
	ref   int // version of the go reference
}

func newEnv(t *testing.T) *env {
	t.Helper()
	dsn := os.Getenv("BURROW_TEST_DSN")
	if dsn == "" {
		t.Skip("BURROW_TEST_DSN not set")
	}
	ctx := context.Background()
	buf := make([]byte, 8)
	if _, err := rand.Read(buf); err != nil {
		t.Fatal(err)
	}
	schema := "burrow_test_" + hex.EncodeToString(buf)
	admin, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal("connect admin pool failed")
	}
	if _, err := admin.Exec(ctx, "CREATE SCHEMA "+schema+"; COMMENT ON SCHEMA "+schema+" IS 'burrow_test_created="+time.Now().UTC().Format(time.RFC3339)+"'"); err != nil {
		admin.Close()
		t.Fatal("create test schema failed")
	}
	t.Cleanup(func() {
		if _, err := admin.Exec(context.Background(), "DROP SCHEMA "+schema+" CASCADE"); err != nil {
			t.Errorf("drop test schema failed")
		}
		admin.Close()
	})
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal("parse dsn failed")
	}
	cfg.ConnConfig.RuntimeParams["search_path"] = schema + ",public"
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal("connect test pool failed")
	}
	t.Cleanup(pool.Close)
	var got string
	if err := pool.QueryRow(ctx, "SELECT current_schema()").Scan(&got); err != nil || got != schema {
		t.Fatalf("test pool is not in schema %s", schema)
	}
	if err := catalog.Migrate(ctx, pool); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	st := catalog.NewStore(pool)
	cb, err := os.ReadFile(filepath.Join("..", "examples", "hmac", "contract.json"))
	if err != nil {
		t.Fatal(err)
	}
	c, err := contract.Load(strings.NewReader(string(cb)))
	if err != nil {
		t.Fatal(err)
	}
	key, _, err := st.Put(ctx, c)
	if err != nil {
		t.Fatal(err)
	}
	vb, err := os.ReadFile(filepath.Join("..", "examples", "hmac", "vectors.json"))
	if err != nil {
		t.Fatal(err)
	}
	suite, err := vector.Load(strings.NewReader(string(vb)))
	if err != nil {
		t.Fatal(err)
	}
	if err := st.PutVectors(ctx, key.Hash, suite); err != nil {
		t.Fatal(err)
	}
	e := &env{st: st, pool: pool, hash: key.Hash, suite: suite}
	e.ref = e.put(t, "go", "package main // reference", refBehavior, "verified")
	return e
}

// put stores a rendering the way VerifyLang would and returns its version.
func (e *env) put(t testing.TB, lang, body, behavior, status string) int {
	t.Helper()
	r := catalog.Rendering{IntentHash: e.hash, Lang: lang, Body: body, BehaviorHash: behavior, Status: status}
	if status == "verified" {
		now := time.Now().UTC()
		sj, err := json.Marshal(e.suite)
		if err != nil {
			t.Fatal(err)
		}
		r.VerifiedAt, r.SuiteJSON = &now, sj
	}
	v, err := e.st.PutRendering(context.Background(), r)
	if err != nil {
		t.Fatalf("put rendering: %v", err)
	}
	return v
}

// fakeTranslator returns scripted answers and records every request.
type fakeTranslator struct {
	mu     sync.Mutex
	reqs   []translate.Request
	script func(n int, req translate.Request) (string, error)
}

func (f *fakeTranslator) Name() string { return "fake/1" }

func (f *fakeTranslator) Translate(ctx context.Context, req translate.Request) (string, error) {
	f.mu.Lock()
	f.reqs = append(f.reqs, req)
	n := len(f.reqs)
	f.mu.Unlock()
	if f.script == nil {
		return fmt.Sprintf("code %d\n", n), nil
	}
	return f.script(n, req)
}

func (f *fakeTranslator) calls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.reqs)
}

type verifyCall struct {
	lang string
	body string
	opt  verify.Options
}

// fakeVerify scripts VerifyLang results per call and records the calls.
type fakeVerify struct {
	mu    sync.Mutex
	calls []verifyCall
	steps []func(e *env, t testing.TB, hash string, body []byte) (verify.Outcome, error)
	e     *env
	t     testing.TB
}

func (f *fakeVerify) fn(ctx context.Context, st *catalog.Store, r sandbox.Runner, lang plugin.Language, hash string, body []byte, opt verify.Options) (verify.Outcome, error) {
	f.mu.Lock()
	f.calls = append(f.calls, verifyCall{lang.Name(), string(body), opt})
	n := len(f.calls)
	f.mu.Unlock()
	step := f.steps[min(n-1, len(f.steps)-1)]
	return step(f.e, f.t, hash, body)
}

func failWith(err error) func(*env, testing.TB, string, []byte) (verify.Outcome, error) {
	return func(*env, testing.TB, string, []byte) (verify.Outcome, error) { return verify.Outcome{}, err }
}

// storeAs stores body in lang with the given status and behavior, like VerifyLang does.
func storeAs(lang, status, behavior string, ret error) func(*env, testing.TB, string, []byte) (verify.Outcome, error) {
	return func(e *env, t testing.TB, hash string, body []byte) (verify.Outcome, error) {
		v := e.put(t, lang, string(body), behavior, status)
		return verify.Outcome{Version: v, Status: status, BehaviorHash: behavior}, ret
	}
}

func passStep(lang string) func(*env, testing.TB, string, []byte) (verify.Outcome, error) {
	return storeAs(lang, "verified", refBehavior, nil)
}

func vectorsStep(lang, name string) func(*env, testing.TB, string, []byte) (verify.Outcome, error) {
	return func(e *env, t testing.TB, hash string, body []byte) (verify.Outcome, error) {
		fl := verify.VectorFailure{Name: name, Expected: "output [true]", Actual: "output [false]"}
		o, _ := storeAs(lang, "candidate", otherBehavior, nil)(e, t, hash, body)
		o.Failing = []verify.VectorFailure{fl}
		return o, &verify.Failures{Items: o.Failing}
	}
}

func mismatchStep(lang string) func(*env, testing.TB, string, []byte) (verify.Outcome, error) {
	return storeAs(lang, "candidate", otherBehavior, fmt.Errorf("%w: got x, reference y", verify.ErrBehaviorMismatch))
}

// wrapStore overrides a few store calls to simulate failures.
type wrapStore struct {
	*catalog.Store
	hideGo  atomic.Bool
	badRef  string
	failPut bool
}

func (w *wrapStore) VerifiedBody(ctx context.Context, hash, lang string) (catalog.Rendering, error) {
	if lang == "go" && w.hideGo.Load() {
		return catalog.Rendering{}, fmt.Errorf("verified body: %w", catalog.ErrNotFound)
	}
	r, err := w.Store.VerifiedBody(ctx, hash, lang)
	if lang == "go" && w.badRef != "" {
		r.BehaviorHash = w.badRef
	}
	return r, err
}

func (w *wrapStore) PutBuildAttempt(ctx context.Context, id string, a catalog.BuildAttempt) error {
	if w.failPut {
		return errors.New("dial tcp 10.9.9.9:5432: secret endpoint")
	}
	return w.Store.PutBuildAttempt(ctx, id, a)
}

func (e *env) builder(tr Translator, fv *fakeVerify) *Builder {
	fv.e = e
	return &Builder{Store: e.st, Translator: tr, LockWait: 30 * time.Second, lookup: fakeLookup, verifyFn: fv.fn}
}

func newFV(t testing.TB, steps ...func(*env, testing.TB, string, []byte) (verify.Outcome, error)) *fakeVerify {
	return &fakeVerify{steps: steps, t: t}
}

type attemptRow struct {
	N       int
	Status  string
	Version int
	Detail  string
}

func (e *env) attempts(t testing.TB, buildID string) []attemptRow {
	t.Helper()
	rows, err := e.pool.Query(context.Background(),
		`select attempt, status, coalesce(rendering_version, 0), detail from build_attempts where build_id = $1 order by attempt`, buildID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []attemptRow
	for rows.Next() {
		var a attemptRow
		if err := rows.Scan(&a.N, &a.Status, &a.Version, &a.Detail); err != nil {
			t.Fatal(err)
		}
		out = append(out, a)
	}
	return out
}

func (e *env) buildCount(t testing.TB) int {
	t.Helper()
	var n int
	if err := e.pool.QueryRow(context.Background(), `select count(*) from builds`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// released asserts the build lock for (hash, lang) is free and no pooled connection is held.
func (e *env) released(t testing.TB, lang string) {
	t.Helper()
	unlock, err := e.st.LockBuild(context.Background(), e.hash, lang, 0)
	if err != nil {
		t.Fatalf("lock still held: %v", err)
	}
	unlock()
	if n := e.pool.Stat().AcquiredConns(); n != 0 {
		t.Fatalf("%d pooled connections still acquired", n)
	}
}

func (e *env) build(t testing.TB, id string) catalog.Build {
	t.Helper()
	b, err := e.st.GetBuild(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func asFailed(t testing.TB, err error) *Failed {
	t.Helper()
	var f *Failed
	if !errors.As(err, &f) {
		t.Fatalf("want *Failed, got %v", err)
	}
	return f
}

func noBackoff(t *testing.T) {
	old := translatorBackoff
	translatorBackoff = time.Millisecond
	t.Cleanup(func() { translatorBackoff = old })
}

func TestServedReturnedWithoutTranslate(t *testing.T) {
	e := newEnv(t)
	v := e.put(t, "python", "py body", refBehavior, "verified")
	tr := &fakeTranslator{}
	fv := newFV(t, passStep("python"))
	b := e.builder(tr, fv)
	b.LockWait = 50 * time.Millisecond
	// hold the lock: a served rendering must not even try for it
	unlock, err := e.st.LockBuild(context.Background(), e.hash, "python", time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	served, id, err := b.Prepare(context.Background(), e.hash, "python", "cli")
	if err != nil || served == nil || served.Version != v || id != "" {
		t.Fatalf("prepare: %v %v %q", served, err, id)
	}
	res, err := b.Build(context.Background(), e.hash, "python", "cli")
	if err != nil || res.Built || res.Rendering.Version != v || res.Rendering.Body != "py body" || res.BuildID != "" {
		t.Fatalf("build: %+v %v", res, err)
	}
	if tr.calls() != 0 || len(fv.calls) != 0 || e.buildCount(t) != 0 {
		t.Fatalf("translator %d verify %d builds %d", tr.calls(), len(fv.calls), e.buildCount(t))
	}
}

func TestNoReference(t *testing.T) {
	e := newEnv(t)
	// only a candidate go rendering exists
	if _, err := e.pool.Exec(context.Background(), `delete from renderings`); err != nil {
		t.Fatal(err)
	}
	e.put(t, "go", "candidate only", otherBehavior, "candidate")
	tr := &fakeTranslator{}
	b := e.builder(tr, newFV(t, passStep("python")))
	_, err := b.Build(context.Background(), e.hash, "python", "cli")
	if !errors.Is(err, verify.ErrNoReference) {
		t.Fatalf("got %v", err)
	}
	if tr.calls() != 0 || e.buildCount(t) != 0 {
		t.Fatal("a build or a translation happened")
	}
	e.released(t, "python")
}

func TestGoWithoutServedIsNoReference(t *testing.T) {
	e := newEnv(t)
	if _, err := e.pool.Exec(context.Background(), `delete from renderings`); err != nil {
		t.Fatal(err)
	}
	tr := &fakeTranslator{}
	b := e.builder(tr, newFV(t, passStep("go")))
	_, _, err := b.Prepare(context.Background(), e.hash, "go", "cli")
	if !errors.Is(err, verify.ErrNoReference) {
		t.Fatalf("got %v", err)
	}
	if tr.calls() != 0 || e.buildCount(t) != 0 {
		t.Fatal("a build or a translation happened")
	}
}

func TestGoServedIsReturned(t *testing.T) {
	e := newEnv(t)
	tr := &fakeTranslator{}
	b := e.builder(tr, newFV(t, passStep("go")))
	res, err := b.Build(context.Background(), e.hash, "go", "cli")
	if err != nil || res.Built || res.Rendering.Version != e.ref || tr.calls() != 0 {
		t.Fatalf("%+v %v", res, err)
	}
}

func TestUnknownLanguage(t *testing.T) {
	e := newEnv(t)
	b := &Builder{Store: e.st, Translator: &fakeTranslator{}}
	_, err := b.Build(context.Background(), e.hash, "cobol", "cli")
	if !errors.Is(err, langs.ErrUnknownLanguage) {
		t.Fatalf("got %v", err)
	}
	if e.buildCount(t) != 0 {
		t.Fatal("a build row was created")
	}
}

func TestSecondAttemptPasses(t *testing.T) {
	e := newEnv(t)
	tr := &fakeTranslator{}
	fv := newFV(t, vectorsStep("python", "rfc4231 case 1 valid"), passStep("python"))
	b := e.builder(tr, fv)
	res, err := b.Build(context.Background(), e.hash, "python", "cli")
	if err != nil {
		t.Fatal(err)
	}
	if !res.Built || res.Attempts != 2 || res.Rendering.Status != "verified" || res.Rendering.Version != 2 || res.Rendering.Body != "code 2\n" {
		t.Fatalf("%+v", res)
	}
	at := e.attempts(t, res.BuildID)
	if len(at) != 2 || at[0].Status != "candidate" || at[0].Version != 1 || at[1].Status != "verified" || at[1].Version != 2 {
		t.Fatalf("%+v", at)
	}
	if len(tr.reqs) != 2 {
		t.Fatalf("%d translations", len(tr.reqs))
	}
	r1, r2 := tr.reqs[0], tr.reqs[1]
	if r1.Attempt != 1 || r1.PreviousCode != "" || r1.Feedback != "" || r1.Lang != "python" || r1.Reference != "package main // reference" || r1.Conventions == "" {
		t.Fatalf("attempt 1 request: %+v", r1)
	}
	if r2.Attempt != 2 || r2.PreviousCode != "code 1\n" || !strings.Contains(r2.Feedback, "rfc4231 case 1 valid") {
		t.Fatalf("attempt 2 request: %+v", r2)
	}
	for i, c := range fv.calls {
		if c.opt.ExpectBehavior != refBehavior || c.lang != "python" {
			t.Fatalf("verify call %d: %+v", i, c)
		}
	}
	bd := e.build(t, res.BuildID)
	if bd.Status != "verified" || bd.Version == nil || *bd.Version != 2 || bd.ErrorClass != "" || bd.ReferenceVersion == nil || *bd.ReferenceVersion != e.ref || bd.Translator != "fake/1" {
		t.Fatalf("%+v", bd)
	}
	got, err := e.st.VerifiedBody(context.Background(), e.hash, "python")
	if err != nil || got.Version != 2 {
		t.Fatalf("%+v %v", got, err)
	}
	e.released(t, "python")
}

func TestSuccessOnThirdAttempt(t *testing.T) {
	e := newEnv(t)
	tr := &fakeTranslator{}
	fv := newFV(t, failWith(fmt.Errorf("run sandbox: %w: boom", sandbox.ErrCompile)), mismatchStep("python"), passStep("python"))
	res, err := e.builder(tr, fv).Build(context.Background(), e.hash, "python", "http")
	if err != nil || res.Attempts != 3 || !res.Built {
		t.Fatalf("%+v %v", res, err)
	}
	at := e.attempts(t, res.BuildID)
	if len(at) != 3 || at[0].Status != "compile_error" || at[1].Status != "behavior_mismatch" || at[2].Status != "verified" {
		t.Fatalf("%+v", at)
	}
	if tr.reqs[2].PreviousCode != "code 2\n" || !strings.Contains(tr.reqs[2].Feedback, "reference") {
		t.Fatalf("%+v", tr.reqs[2])
	}
	if !strings.Contains(tr.reqs[1].Feedback, "boom") {
		t.Fatalf("compiler text not fed back: %q", tr.reqs[1].Feedback)
	}
}

func TestFailureClasses(t *testing.T) {
	tests := []struct {
		name string
		step func(*env, testing.TB, string, []byte) (verify.Outcome, error)
		want string
	}{
		{"lint", failWith(fmt.Errorf("generate project: %w", plugin.InputError(errors.New("forbidden import"), false))), "lint_error"},
		{"compile", failWith(fmt.Errorf("run sandbox: %w: x", sandbox.ErrCompile)), "compile_error"},
		{"vectors", vectorsStep("python", "v1"), "candidate"},
		{"behavior", mismatchStep("python"), "behavior_mismatch"},
		{"timeout", failWith(fmt.Errorf("run sandbox: %w", sandbox.ErrTimeout)), "timeout"},
		{"too large", failWith(fmt.Errorf("run sandbox: %w", sandbox.ErrOutputTooLarge)), "sandbox_error"},
		{"parse", failWith(errors.New("parse results: empty harness output")), "sandbox_error"},
		{"harness exit", failWith(errors.New("run sandbox: harness exit 2: panic")), "sandbox_error"},
		{"result count", failWith(errors.New("harness returned 1 results for 3 vectors")), "sandbox_error"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newEnv(t)
			tr := &fakeTranslator{}
			b := e.builder(tr, newFV(t, tt.step, passStep("python")))
			res, err := b.Build(context.Background(), e.hash, "python", "cli")
			if err != nil || res.Attempts != 2 {
				t.Fatalf("%+v %v", res, err)
			}
			at := e.attempts(t, res.BuildID)
			if len(at) != 2 || at[0].Status != tt.want || at[1].Status != "verified" {
				t.Fatalf("%+v", at)
			}
			if tr.reqs[1].Feedback == "" {
				t.Fatal("no feedback for attempt 2")
			}
		})
	}
}

func TestFourAttemptsThenFailed(t *testing.T) {
	e := newEnv(t)
	tr := &fakeTranslator{}
	fv := newFV(t, failWith(fmt.Errorf("run sandbox: %w: syntax error", sandbox.ErrCompile)))
	res, err := e.builder(tr, fv).Build(context.Background(), e.hash, "python", "cli")
	f := asFailed(t, err)
	if f.Class != "attempts_exhausted" || f.Attempts != 4 || f.BuildID == "" || f.Error() != "build failed: attempts_exhausted after 4 attempts" {
		t.Fatalf("%+v", f)
	}
	if res.Rendering.Body != "" || res.Rendering.Version != 0 || res.Built {
		t.Fatalf("result carries a rendering: %+v", res)
	}
	at := e.attempts(t, f.BuildID)
	if len(at) != 4 {
		t.Fatalf("%+v", at)
	}
	for i, a := range at {
		if a.Status != "compile_error" || a.N != i+1 {
			t.Fatalf("%+v", at)
		}
		if tr.reqs[i].Attempt != i+1 {
			t.Fatalf("attempt number %d on call %d", tr.reqs[i].Attempt, i)
		}
		if i > 0 && (tr.reqs[i].PreviousCode != fmt.Sprintf("code %d\n", i) || !strings.Contains(tr.reqs[i].Feedback, "syntax error")) {
			t.Fatalf("request %d: %+v", i, tr.reqs[i])
		}
	}
	bd := e.build(t, f.BuildID)
	if bd.Status != "failed" || bd.ErrorClass != "attempts_exhausted" || bd.Version != nil {
		t.Fatalf("%+v", bd)
	}
	if _, err := e.st.VerifiedBody(context.Background(), e.hash, "python"); !errors.Is(err, catalog.ErrNotFound) {
		t.Fatalf("got %v", err)
	}
	e.released(t, "python")
}

func TestBehaviorMismatchNotVerified(t *testing.T) {
	e := newEnv(t)
	fv := newFV(t, mismatchStep("python"))
	_, err := e.builder(&fakeTranslator{}, fv).Build(context.Background(), e.hash, "python", "cli")
	f := asFailed(t, err)
	if f.Attempts != 4 {
		t.Fatalf("%+v", f)
	}
	for _, c := range fv.calls {
		if c.opt.ExpectBehavior != refBehavior {
			t.Fatalf("expect behavior %q", c.opt.ExpectBehavior)
		}
	}
	if _, err := e.st.VerifiedBody(context.Background(), e.hash, "python"); !errors.Is(err, catalog.ErrNotFound) {
		t.Fatalf("a mismatching body is served: %v", err)
	}
}

func TestVerifiedWithWrongBehaviorIsRefused(t *testing.T) {
	e := newEnv(t)
	// a verifier that wrongly reports success must not make the build succeed
	fv := newFV(t, func(e *env, t testing.TB, hash string, body []byte) (verify.Outcome, error) {
		return verify.Outcome{Version: 1, Status: "verified", BehaviorHash: otherBehavior}, nil
	})
	fv2 := newFV(t, func(e *env, t testing.TB, hash string, body []byte) (verify.Outcome, error) {
		return verify.Outcome{Version: 0, Status: "verified", BehaviorHash: refBehavior}, nil
	})
	_, err2 := e.builder(&fakeTranslator{}, fv2).Build(context.Background(), e.hash, "python", "cli")
	if f2 := asFailed(t, err2); f2.Class != "invariant" {
		t.Fatalf("version 0: %+v", f2)
	}
	_, err := e.builder(&fakeTranslator{}, fv).Build(context.Background(), e.hash, "python", "cli")
	f := asFailed(t, err)
	if f.Class != "invariant" || len(fv.calls) != 1 {
		t.Fatalf("%+v calls %d", f, len(fv.calls))
	}
	e.released(t, "python")
}

func TestContractErrorNoRetry(t *testing.T) {
	e := newEnv(t)
	tr := &fakeTranslator{}
	fv := newFV(t, failWith(fmt.Errorf("generate project: %w", plugin.InputError(errors.New("effects not supported"), true))))
	_, err := e.builder(tr, fv).Build(context.Background(), e.hash, "python", "cli")
	f := asFailed(t, err)
	if f.Class != "contract" || f.Attempts != 1 || tr.calls() != 1 {
		t.Fatalf("%+v calls %d", f, tr.calls())
	}
	at := e.attempts(t, f.BuildID)
	if len(at) != 1 || at[0].Status != "lint_error" {
		t.Fatalf("%+v", at)
	}
	if bd := e.build(t, f.BuildID); bd.Status != "failed" || bd.ErrorClass != "contract" {
		t.Fatalf("%+v", bd)
	}
	e.released(t, "python")
}

func TestSuiteChangedAborts(t *testing.T) {
	e := newEnv(t)
	tr := &fakeTranslator{}
	fv := newFV(t, failWith(fmt.Errorf("put rendering: %w", catalog.ErrSuiteChanged)))
	_, err := e.builder(tr, fv).Build(context.Background(), e.hash, "python", "cli")
	f := asFailed(t, err)
	if f.Class != "suite_changed" || tr.calls() != 1 || len(fv.calls) != 1 {
		t.Fatalf("%+v", f)
	}
	if bd := e.build(t, f.BuildID); bd.Status != "failed" || bd.ErrorClass != "suite_changed" {
		t.Fatalf("%+v", bd)
	}
	e.released(t, "python")
}

func TestUpstreamAborts(t *testing.T) {
	e := newEnv(t)
	fv := newFV(t, failWith(errors.New("run sandbox: podman error: no such image")))
	_, err := e.builder(&fakeTranslator{}, fv).Build(context.Background(), e.hash, "python", "cli")
	f := asFailed(t, err)
	if f.Class != "upstream" || len(fv.calls) != 1 {
		t.Fatalf("%+v", f)
	}
}

func TestTranslatorErrorsAbort(t *testing.T) {
	noBackoff(t)
	e := newEnv(t)
	tr := &fakeTranslator{script: func(n int, req translate.Request) (string, error) {
		return "", fmt.Errorf("%w: %w", translate.ErrTranslator, translate.ErrTransport)
	}}
	fv := newFV(t, passStep("python"))
	_, err := e.builder(tr, fv).Build(context.Background(), e.hash, "python", "cli")
	f := asFailed(t, err)
	if f.Class != "translator_transport" || f.Attempts != 2 || tr.calls() != 2 || len(fv.calls) != 0 {
		t.Fatalf("%+v calls %d", f, tr.calls())
	}
	at := e.attempts(t, f.BuildID)
	if len(at) != 2 || at[0].Status != "translator_error" || at[0].Detail != "translator_transport: translation failed" {
		t.Fatalf("%+v", at)
	}
	e.released(t, "python")
}

func TestTranslatorErrorThenSuccess(t *testing.T) {
	noBackoff(t)
	e := newEnv(t)
	tr := &fakeTranslator{script: func(n int, req translate.Request) (string, error) {
		if n == 1 {
			return "", fmt.Errorf("%w: %w", translate.ErrTranslator, translate.ErrTimeout)
		}
		return "good\n", nil
	}}
	res, err := e.builder(tr, newFV(t, passStep("python"))).Build(context.Background(), e.hash, "python", "cli")
	if err != nil || res.Attempts != 2 || !res.Built {
		t.Fatalf("%+v %v", res, err)
	}
	at := e.attempts(t, res.BuildID)
	if len(at) != 2 || at[0].Status != "translator_error" || at[1].Status != "verified" {
		t.Fatalf("%+v", at)
	}
	if tr.reqs[1].Attempt != 2 {
		t.Fatalf("%+v", tr.reqs[1])
	}
}

func TestTranslatorErrorsNotConsecutive(t *testing.T) {
	noBackoff(t)
	e := newEnv(t)
	tr := &fakeTranslator{script: func(n int, req translate.Request) (string, error) {
		if n == 1 || n == 3 {
			return "", fmt.Errorf("%w: %w", translate.ErrTranslator, translate.ErrBadAnswer)
		}
		return fmt.Sprintf("c%d\n", n), nil
	}}
	fv := newFV(t, failWith(fmt.Errorf("run sandbox: %w", sandbox.ErrTimeout)))
	_, err := e.builder(tr, fv).Build(context.Background(), e.hash, "python", "cli")
	f := asFailed(t, err)
	if f.Class != "attempts_exhausted" || f.Attempts != 4 {
		t.Fatalf("%+v", f)
	}
}

func TestCancelMidBuild(t *testing.T) {
	e := newEnv(t)
	started := make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())
	blocker := &ctxTranslator{started: started}
	b := e.builder(blocker, newFV(t, passStep("python")))
	done := make(chan error, 1)
	go func() {
		_, err := b.Build(ctx, e.hash, "python", "cli")
		done <- err
	}()
	<-started
	cancel()
	err := <-done
	f := asFailed(t, err)
	if f.Class != "canceled" || !errors.Is(err, context.Canceled) {
		t.Fatalf("%v", err)
	}
	if bd := e.build(t, f.BuildID); bd.Status != "failed" || bd.ErrorClass != "canceled" {
		t.Fatalf("%+v", bd)
	}
	if _, err := e.st.VerifiedBody(context.Background(), e.hash, "python"); !errors.Is(err, catalog.ErrNotFound) {
		t.Fatal("something was served")
	}
	e.released(t, "python")
}

// ctxTranslator blocks until its context ends.
type ctxTranslator struct{ started chan struct{} }

func (c *ctxTranslator) Name() string { return "ctx/1" }
func (c *ctxTranslator) Translate(ctx context.Context, req translate.Request) (string, error) {
	close(c.started)
	<-ctx.Done()
	return "", fmt.Errorf("%w: %w: %w", translate.ErrTranslator, translate.ErrCanceled, ctx.Err())
}

func TestCancelWhileWaitingForLock(t *testing.T) {
	e := newEnv(t)
	unlock, err := e.st.LockBuild(context.Background(), e.hash, "python", time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	tr := &fakeTranslator{}
	b := e.builder(tr, newFV(t, passStep("python")))
	_, id, err := b.Prepare(context.Background(), e.hash, "python", "cli")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	time.AfterFunc(2*time.Second, cancel)
	_, err = b.Run(ctx, id)
	f := asFailed(t, err)
	if f.Class != "canceled" || tr.calls() != 0 || !errors.Is(err, context.Canceled) {
		t.Fatalf("%v", err)
	}
	if bd := e.build(t, f.BuildID); bd.Status != "failed" || bd.ErrorClass != "canceled" {
		t.Fatalf("%+v", bd)
	}
	unlock()
	e.released(t, "python")
}

func TestLockTimeout(t *testing.T) {
	e := newEnv(t)
	unlock, err := e.st.LockBuild(context.Background(), e.hash, "python", time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	tr := &fakeTranslator{}
	b := e.builder(tr, newFV(t, passStep("python")))
	b.LockWait = 200 * time.Millisecond
	_, err = b.Build(context.Background(), e.hash, "python", "cli")
	f := asFailed(t, err)
	if f.Class != "lock_timeout" || !errors.Is(err, catalog.ErrBuildLockTimeout) || tr.calls() != 0 {
		t.Fatalf("%v", err)
	}
	if bd := e.build(t, f.BuildID); bd.Status != "failed" || bd.ErrorClass != "lock_timeout" {
		t.Fatalf("%+v", bd)
	}
}

func TestPanicReleasesLock(t *testing.T) {
	e := newEnv(t)
	fv := newFV(t, func(*env, testing.TB, string, []byte) (verify.Outcome, error) { panic("boom") })
	b := e.builder(&fakeTranslator{}, fv)
	func() {
		defer func() {
			if recover() == nil {
				t.Error("the panic was swallowed")
			}
		}()
		_, _ = b.Build(context.Background(), e.hash, "python", "cli")
	}()
	e.released(t, "python")
}

func TestConcurrentBuildsSerialize(t *testing.T) {
	e := newEnv(t)
	started := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	tr := &fakeTranslator{script: func(n int, req translate.Request) (string, error) {
		once.Do(func() { close(started) })
		<-release
		return "shared\n", nil
	}}
	fv := newFV(t, passStep("python"))
	b := e.builder(tr, fv)
	// both builds are queued before either runs, so neither Prepare can see a served rendering
	ctx := context.Background()
	_, id1, err := b.Prepare(ctx, e.hash, "python", "cli")
	if err != nil || id1 == "" {
		t.Fatalf("prepare 1: %q %v", id1, err)
	}
	_, id2, err := b.Prepare(ctx, e.hash, "python", "cli")
	if err != nil || id2 == "" || id2 == id1 {
		t.Fatalf("prepare 2: %q %v", id2, err)
	}
	type out struct {
		res Result
		err error
	}
	results := make(chan out, 2)
	run := func(id string) {
		res, err := b.Run(ctx, id)
		results <- out{res, err}
	}
	go run(id1)
	<-started // the first build holds the lock and is inside the translator
	go run(id2)
	close(release) // the second either waits for the lock or finds the result after taking it
	var rs []out
	for i := 0; i < 2; i++ {
		select {
		case o := <-results:
			if o.err != nil {
				t.Fatal(o.err)
			}
			rs = append(rs, o)
		case <-time.After(60 * time.Second):
			t.Fatal("builders did not finish")
		}
	}
	if tr.calls() != 1 || len(fv.calls) != 1 {
		t.Fatalf("translator %d verify %d", tr.calls(), len(fv.calls))
	}
	var first, second Result
	for _, o := range rs {
		switch o.res.BuildID {
		case id1:
			first = o.res
		case id2:
			second = o.res
		}
	}
	if !first.Built || second.Built || second.Attempts != 0 {
		t.Fatalf("first %+v second %+v", first, second)
	}
	if first.Rendering.Version != second.Rendering.Version || second.Rendering.Body != "shared\n" {
		t.Fatalf("%+v %+v", first, second)
	}
	for _, r := range []Result{first, second} {
		bd := e.build(t, r.BuildID)
		if bd.Status != "verified" || bd.Version == nil || *bd.Version != r.Rendering.Version {
			t.Fatalf("%+v", bd)
		}
	}
	e.released(t, "python")
}

func TestDifferentPairsDoNotBlock(t *testing.T) {
	e := newEnv(t)
	started := make(chan struct{})
	release := make(chan struct{})
	slow := &fakeTranslator{script: func(n int, req translate.Request) (string, error) {
		close(started)
		<-release
		return "slow\n", nil
	}}
	fast := &fakeTranslator{}
	fvSlow := newFV(t, passStep("python"))
	fvFast := newFV(t, passStep("perl"))
	slowDone := make(chan error, 1)
	go func() {
		_, err := e.builder(slow, fvSlow).Build(context.Background(), e.hash, "python", "cli")
		slowDone <- err
	}()
	<-started
	done := make(chan error, 1)
	go func() {
		_, err := e.builder(fast, fvFast).Build(context.Background(), e.hash, "perl", "cli")
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("a different pair was blocked")
	}
	close(release)
	if err := <-slowDone; err != nil {
		t.Fatal(err)
	}
}

func TestSlotHeldOnlyDuringTranslate(t *testing.T) {
	e := newEnv(t)
	var mu sync.Mutex
	held, takes, releases := false, 0, 0
	slot := func(ctx context.Context) (func(), error) {
		mu.Lock()
		defer mu.Unlock()
		if held {
			t.Error("slot taken twice")
		}
		held = true
		takes++
		return func() {
			mu.Lock()
			defer mu.Unlock()
			held = false
			releases++
		}, nil
	}
	isHeld := func() bool { mu.Lock(); defer mu.Unlock(); return held }
	tr := &fakeTranslator{script: func(n int, req translate.Request) (string, error) {
		if !isHeld() {
			t.Error("translate without the slot")
		}
		return "c\n", nil
	}}
	fv := newFV(t, func(e *env, tb testing.TB, hash string, body []byte) (verify.Outcome, error) {
		if isHeld() {
			t.Error("slot held during verify")
		}
		return failWith(fmt.Errorf("run sandbox: %w", sandbox.ErrTimeout))(e, tb, hash, body)
	})
	b := e.builder(tr, fv)
	b.Slot = slot
	_, err := b.Build(context.Background(), e.hash, "python", "cli")
	asFailed(t, err)
	if takes != 4 || releases != 4 || isHeld() {
		t.Fatalf("takes %d releases %d held %v", takes, releases, isHeld())
	}
}

func TestSlotError(t *testing.T) {
	e := newEnv(t)
	b := e.builder(&fakeTranslator{}, newFV(t, passStep("python")))
	b.Slot = func(ctx context.Context) (func(), error) { return nil, errors.New("slot broken") }
	_, err := b.Build(context.Background(), e.hash, "python", "cli")
	f := asFailed(t, err)
	if f.Class != "upstream" {
		t.Fatalf("%+v", f)
	}
	e.released(t, "python")
}

func TestReturnsServedNotNewer(t *testing.T) {
	e := newEnv(t)
	fv := newFV(t, func(e *env, tb testing.TB, hash string, body []byte) (verify.Outcome, error) {
		// a hand-written python v1 wins while this build runs
		e.put(tb, "python", "hand written", refBehavior, "verified")
		return passStep("python")(e, tb, hash, body)
	})
	res, err := e.builder(&fakeTranslator{}, fv).Build(context.Background(), e.hash, "python", "cli")
	if err != nil {
		t.Fatal(err)
	}
	if res.Rendering.Version != 1 || res.Rendering.Body != "hand written" || res.Built {
		t.Fatalf("%+v", res)
	}
	bd := e.build(t, res.BuildID)
	if bd.Status != "verified" || bd.Version == nil || *bd.Version != 1 {
		t.Fatalf("%+v", bd)
	}
}

func TestRunRejectsNonQueued(t *testing.T) {
	e := newEnv(t)
	b := e.builder(&fakeTranslator{}, newFV(t, passStep("python")))
	_, id, err := b.Prepare(context.Background(), e.hash, "python", "cli")
	if err != nil || id == "" {
		t.Fatal(err)
	}
	if _, err := b.Run(context.Background(), id); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Run(context.Background(), id); err == nil {
		t.Fatal("a finished build ran again")
	}
	if _, err := b.Run(context.Background(), "zz"); err == nil {
		t.Fatal("bad id accepted")
	}
}

func TestPrepareUnknownFunction(t *testing.T) {
	e := newEnv(t)
	b := e.builder(&fakeTranslator{}, newFV(t, passStep("python")))
	unknown := strings.Repeat("c", 64)
	for _, lang := range []string{"python", "go"} {
		_, _, err := b.Prepare(context.Background(), unknown, lang, "cli")
		if !errors.Is(err, catalog.ErrNotFound) || errors.Is(err, verify.ErrNoReference) {
			t.Fatalf("%s: got %v", lang, err)
		}
	}
	if e.buildCount(t) != 0 {
		t.Fatal("a build row was created")
	}
}

func TestReferenceVanishesAfterPrepare(t *testing.T) {
	e := newEnv(t)
	ws := &wrapStore{Store: e.st}
	tr := &fakeTranslator{}
	b := e.builder(tr, newFV(t, passStep("python")))
	b.store = ws
	_, id, err := b.Prepare(context.Background(), e.hash, "python", "cli")
	if err != nil || id == "" {
		t.Fatal(err)
	}
	ws.hideGo.Store(true)
	_, err = b.Run(context.Background(), id)
	f := asFailed(t, err)
	if f.Class != "no_reference" || !errors.Is(err, verify.ErrNoReference) || tr.calls() != 0 {
		t.Fatalf("%v", err)
	}
	if bd := e.build(t, id); bd.Status != "failed" || bd.ErrorClass != "no_reference" {
		t.Fatalf("%+v", bd)
	}
	e.released(t, "python")
}

func TestBadReferenceHashIsInternal(t *testing.T) {
	e := newEnv(t)
	b := e.builder(&fakeTranslator{}, newFV(t, passStep("python")))
	b.store = &wrapStore{Store: e.st, badRef: "XYZ"}
	_, err := b.Build(context.Background(), e.hash, "python", "cli")
	if f := asFailed(t, err); f.Class != "internal" {
		t.Fatalf("%+v", f)
	}
}

func TestConventionsErrorClasses(t *testing.T) {
	for lang, want := range map[string]string{"broken": "internal", "badcontract": "contract"} {
		t.Run(lang, func(t *testing.T) {
			e := newEnv(t)
			tr := &fakeTranslator{}
			_, err := e.builder(tr, newFV(t, passStep(lang))).Build(context.Background(), e.hash, lang, "cli")
			if f := asFailed(t, err); f.Class != want || tr.calls() != 0 {
				t.Fatalf("%+v", f)
			}
		})
	}
}

func TestVerifiedSurvivesCancel(t *testing.T) {
	e := newEnv(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	fv := newFV(t, func(e *env, tb testing.TB, hash string, body []byte) (verify.Outcome, error) {
		o, err := passStep("python")(e, tb, hash, body)
		cancel() // the caller gives up right after the rendering was stored
		return o, err
	})
	res, err := e.builder(&fakeTranslator{}, fv).Build(ctx, e.hash, "python", "cli")
	if err != nil || !res.Built || res.Rendering.Version != 1 {
		t.Fatalf("%+v %v", res, err)
	}
	bd := e.build(t, res.BuildID)
	if bd.Status != "verified" || bd.Version == nil || *bd.Version != 1 {
		t.Fatalf("%+v", bd)
	}
	if at := e.attempts(t, res.BuildID); len(at) != 1 || at[0].Status != "verified" {
		t.Fatalf("%+v", at)
	}
	e.released(t, "python")
}

func TestLogfOnRecordFailure(t *testing.T) {
	e := newEnv(t)
	var mu sync.Mutex
	var lines []string
	b := e.builder(&fakeTranslator{}, newFV(t, passStep("python")))
	b.store = &wrapStore{Store: e.st, failPut: true}
	b.Logf = func(format string, args ...any) {
		mu.Lock()
		defer mu.Unlock()
		lines = append(lines, fmt.Sprintf(format, args...))
	}
	res, err := b.Build(context.Background(), e.hash, "python", "cli")
	if err != nil || !res.Built {
		t.Fatalf("%+v %v", res, err)
	}
	if len(lines) != 1 || !strings.Contains(lines[0], "attempt 1") || !strings.Contains(lines[0], "verified") || strings.Contains(lines[0], "10.9.9.9") {
		t.Fatalf("%q", lines)
	}
	// nil Logf must not panic
	b.Logf = nil
	e2 := newEnv(t)
	b2 := e2.builder(&fakeTranslator{}, newFV(t, passStep("python")))
	b2.store = &wrapStore{Store: e2.st, failPut: true}
	if _, err := b2.Build(context.Background(), e2.hash, "python", "cli"); err != nil {
		t.Fatal(err)
	}
}

func TestGeneratedBodyBecomesReference(t *testing.T) {
	g := newGenEnv(t)
	ctx := context.Background()
	w := &fakeWriter{}
	fv := newFV(t, genPass(), storeAs("python", "verified", goodBehavior, nil))
	b := g.genBuilder(w, fv)
	tr := &fakeTranslator{}
	b.Translator = tr
	res, err := b.Generate(ctx, g.req(g.suite))
	if err != nil || !res.Built {
		t.Fatalf("%+v %v", res, err)
	}
	served, id, err := b.Prepare(ctx, g.hash, "python", "cli")
	if err != nil || served != nil || id == "" {
		t.Fatalf("%v %q %v", served, id, err)
	}
	out, err := b.Run(ctx, id)
	if err != nil || !out.Built {
		t.Fatalf("%+v %v", out, err)
	}
	bd := g.build(t, id)
	if bd.ReferenceVersion == nil || *bd.ReferenceVersion != res.Rendering.Version {
		t.Fatalf("%+v", bd)
	}
	if got := tr.reqs[0].Reference; got != goodCode {
		t.Fatalf("reference %q", got)
	}
	if last := fv.calls[len(fv.calls)-1]; last.lang != "python" || last.opt.ExpectBehavior != goodBehavior || last.opt.Repeat {
		t.Fatalf("%+v", last)
	}
}

func TestTranslateFromUnconfirmedIsNoReference(t *testing.T) {
	g := newGenEnv(t)
	ctx := context.Background()
	w := &fakeWriter{}
	w.proposeScript = g.proposeAll()
	b := g.genBuilder(w, newFV(t, genPass()))
	b.Translator = &fakeTranslator{}
	res, err := b.Generate(ctx, g.req(nil))
	if err != nil || !res.Unconfirmed {
		t.Fatalf("%+v %v", res, err)
	}
	if _, id, err := b.Prepare(ctx, g.hash, "python", "cli"); !errors.Is(err, verify.ErrNoReference) || id != "" {
		t.Fatalf("%q %v", id, err)
	}
	if _, id, err := b.Prepare(ctx, g.hash, "go", "cli"); !errors.Is(err, verify.ErrNoReference) || id != "" {
		t.Fatalf("go: %q %v", id, err)
	}
}

// pinReference makes the function's Go reference a bundle root by direct SQL: an edge to a rendering of a second
// function, as a store with helpers would have written.
func (e *env) pinReference(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	c := contract.Contract{Verb: "Convert", Object: "String.Helper", Inputs: []contract.Param{{Name: "text", Type: "string"}}, Outputs: []string{"string"}}
	key, _, err := e.st.Put(ctx, c)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.pool.Exec(ctx, `insert into renderings (intent_hash, lang, version, body, content_hash, behavior_hash, status, verified_at)
		values ($1, 'go', 1, 'package main', repeat('c', 64), repeat('b', 64), 'verified', now())`, key.Hash); err != nil {
		t.Fatal(err)
	}
	if _, err := e.pool.Exec(ctx, `insert into rendering_helpers (intent_hash, lang, version, helper_hash, helper_lang, helper_version,
		helper_content_hash, helper_bundle_version) values ($1, 'go', $2, $3, 'go', 1, repeat('c', 64), $4)`,
		e.hash, e.ref, key.Hash, "bv1-"+strings.Repeat("d", 64)); err != nil {
		t.Fatal(err)
	}
}

func TestPrepareRefusesBundleRoot(t *testing.T) {
	e := newEnv(t)
	e.pinReference(t)
	b := e.builder(&fakeTranslator{}, newFV(t, passStep("python")))
	_, id, err := b.Prepare(context.Background(), e.hash, "python", "cli")
	if !errors.Is(err, ErrBundleNotTranslatable) || id != "" || e.buildCount(t) != 0 {
		t.Fatalf("prepare: %v %q builds %d", err, id, e.buildCount(t))
	}
}

func TestBuildJobRefusesBundleRoot(t *testing.T) {
	e := newEnv(t)
	tr := &fakeTranslator{}
	fv := newFV(t, passStep("python"))
	b := e.builder(tr, fv)
	_, id, err := b.Prepare(context.Background(), e.hash, "python", "cli")
	if err != nil || id == "" {
		t.Fatal(err)
	}
	e.pinReference(t) // the reference became a bundle root after the row was queued
	_, err = b.Run(context.Background(), id)
	var f *Failed
	if !errors.As(err, &f) || f.Class != "bundle_not_translatable" || !errors.Is(err, ErrBundleNotTranslatable) {
		t.Fatalf("run: %v", err)
	}
	if tr.calls() != 0 || len(fv.calls) != 0 {
		t.Fatalf("translator %d verify %d", tr.calls(), len(fv.calls))
	}
}
