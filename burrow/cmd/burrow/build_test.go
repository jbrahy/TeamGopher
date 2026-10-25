package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/TeamGopher/burrow/build"
	"github.com/TeamGopher/burrow/catalog"
	"github.com/TeamGopher/burrow/contract"
	"github.com/TeamGopher/burrow/translate"
	"github.com/TeamGopher/burrow/vector"
	"github.com/TeamGopher/burrow/verify"
)

func TestBuildArgs(t *testing.T) {
	for _, tc := range []struct {
		args []string
		ok   bool
	}{
		{[]string{"build"}, false},
		{[]string{"build", "k"}, false},
		{[]string{"build", "k", "python"}, true},
		{[]string{"build", "k", "python", "x"}, false},
		{[]string{"build", "--sweep"}, true},
		{[]string{"build", "--sweep", "x"}, false},
		{[]string{"build", "x", "--sweep"}, true},
	} {
		if got := validArgs(tc.args); got != tc.ok {
			t.Errorf("validArgs(%v) = %v, want %v", tc.args, got, tc.ok)
		}
	}
	for _, args := range [][]string{{"build"}, {"build", "k"}, {"build", "k", "python", "x"}} {
		var out, errb bytes.Buffer
		if code := run(args, &out, &errb); code != 2 || !strings.Contains(errb.String(), "  build <key> <lang>") || out.Len() != 0 {
			t.Errorf("%v: exit %d stderr %q", args, code, errb.String())
		}
	}
}

func TestBuildUnknownLang(t *testing.T) {
	// No DSN is set: an unknown language is rejected before the database is touched.
	t.Setenv("BURROW_DSN", "")
	var out, errb bytes.Buffer
	code := run([]string{"build", "k@abcdefabcdef", "cobol"}, &out, &errb)
	if code != 1 || out.Len() != 0 || !strings.Contains(errb.String(), `unknown language "cobol"`) {
		t.Fatalf("exit %d stdout %q stderr %q", code, out.String(), errb.String())
	}
	t.Setenv("BURROW_LLM_URL", "nothing")
	out.Reset()
	errb.Reset()
	code = run([]string{"build", "k@abcdefabcdef", "python"}, &out, &errb)
	if code != 1 || out.Len() != 0 || !strings.Contains(errb.String(), "llm url") {
		t.Fatalf("bad llm url: exit %d stdout %q stderr %q", code, out.String(), errb.String())
	}
}

type fakeBuildClient struct {
	res      build.Result
	err      error
	attempts []catalog.BuildAttempt
	origin   string
}

func (f *fakeBuildClient) Resolve(_ context.Context, ref string) (contract.IntentKey, error) {
	if ref == "unknown" {
		return contract.IntentKey{}, catalog.ErrNotFound
	}
	return contract.IntentKey{Path: "hmac/signature/validate", Hash: strings.Repeat("ab", 32)}, nil
}

func (f *fakeBuildClient) Build(_ context.Context, hash, lang, origin string) (build.Result, error) {
	f.origin = origin
	return f.res, f.err
}

func (f *fakeBuildClient) Attempts(context.Context, string) ([]catalog.BuildAttempt, error) {
	return f.attempts, nil
}

func TestBuildOutputs(t *testing.T) {
	ctx := context.Background()
	beh := strings.Repeat("0123456789abcdef", 4)
	const key = "hmac/signature/validate@abababababab"
	served := catalog.Rendering{Version: 2, BehaviorHash: beh, Body: "SECRET-CODE"}

	// served already
	c := &fakeBuildClient{res: build.Result{Rendering: served}}
	var errb bytes.Buffer
	out, err := buildOutput(ctx, c, "k", "python", &errb)
	if err != nil || out != "exists "+key+" python v2\n" || errb.Len() != 0 || c.origin != "cli" {
		t.Fatalf("exists: %q %q %v origin %q", out, errb.String(), err, c.origin)
	}

	// built after two attempts
	c = &fakeBuildClient{
		res:      build.Result{BuildID: "b1", Built: true, Rendering: served, Attempts: 2},
		attempts: []catalog.BuildAttempt{{Attempt: 1, Status: "compile_error", Detail: "SECRET-CODE"}, {Attempt: 2, Status: "verified"}},
	}
	errb.Reset()
	out, err = buildOutput(ctx, c, "k", "python", &errb)
	if err != nil || out != "built "+key+" python v2 behavior 0123456789ab attempts 2\n" ||
		errb.String() != "attempt 1: compile_error\nattempt 2: verified\n" {
		t.Fatalf("built: %q %q %v", out, errb.String(), err)
	}

	// another builder finished first: the rendering exists, this call did not build it
	c = &fakeBuildClient{res: build.Result{BuildID: "b1", Rendering: served, Attempts: 0}}
	errb.Reset()
	if out, err = buildOutput(ctx, c, "k", "python", &errb); err != nil || out != "exists "+key+" python v2\n" {
		t.Fatalf("raced: %q %v", out, err)
	}

	// failed
	id := strings.Repeat("c", 32)
	c = &fakeBuildClient{
		res:      build.Result{BuildID: id, Attempts: 4},
		err:      &build.Failed{BuildID: id, Class: "attempts_exhausted", Attempts: 4},
		attempts: []catalog.BuildAttempt{{Attempt: 1, Status: "candidate"}, {Attempt: 2, Status: "timeout"}, {Attempt: 3, Status: "lint_error"}, {Attempt: 4, Status: "behavior_mismatch"}},
	}
	errb.Reset()
	out, err = buildOutput(ctx, c, "k", "python", &errb)
	if out != "" || err == nil || err.Error() != "build failed: attempts_exhausted after 4 attempts (build "+id+")" {
		t.Fatalf("failed: %q %v", out, err)
	}
	if errb.String() != "attempt 1: candidate\nattempt 2: timeout\nattempt 3: lint_error\nattempt 4: behavior_mismatch\n" {
		t.Fatalf("failed stderr %q", errb.String())
	}

	// no reference and unknown key
	c = &fakeBuildClient{err: verify.ErrNoReference}
	if _, err = buildOutput(ctx, c, "k", "python", &errb); err == nil || !strings.Contains(err.Error(), "no verified go rendering") {
		t.Fatalf("no reference: %v", err)
	}
	if _, err = buildOutput(ctx, c, "unknown", "python", &errb); !errors.Is(err, catalog.ErrNotFound) {
		t.Fatalf("unknown: %v", err)
	}
	if strings.Contains(errb.String(), "SECRET-CODE") {
		t.Fatal("code on stderr")
	}
}

// blockingTranslator blocks in Translate until its context ends.
type blockingTranslator struct{ entered chan struct{} }

func (blockingTranslator) Name() string { return "fake/t1" }
func (b blockingTranslator) Translate(ctx context.Context, _ translate.Request) (string, error) {
	b.entered <- struct{}{}
	<-ctx.Done()
	return "", ctx.Err()
}

// newCmdStore returns a migrated store in a throwaway schema, dropped at cleanup.
func newCmdStore(t *testing.T) *catalog.Store {
	t.Helper()
	st, _ := newCmdStorePool(t)
	return st
}

// newCmdStorePool is newCmdStore that also returns the store's pool (its search path is the throwaway schema).
func newCmdStorePool(t *testing.T) (*catalog.Store, *pgxpool.Pool) {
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
	t.Cleanup(admin.Close)
	if _, err := admin.Exec(ctx, "CREATE SCHEMA "+schema+"; COMMENT ON SCHEMA "+schema+" IS 'burrow_test_created="+time.Now().UTC().Format(time.RFC3339)+"'"); err != nil {
		t.Fatal("create test schema failed")
	}
	t.Cleanup(func() {
		if _, err := admin.Exec(context.Background(), "DROP SCHEMA "+schema+" CASCADE"); err != nil {
			t.Errorf("drop test schema failed")
		}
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
	if err := catalog.Migrate(ctx, pool); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	return catalog.NewStore(pool), pool
}

func TestBuildCanceledFinishesCanceled(t *testing.T) {
	st := newCmdStore(t)
	ctx := context.Background()
	c, err := loadContract("../../examples/hmac/contract.json")
	if err != nil {
		t.Fatal(err)
	}
	key, _, err := st.Put(ctx, c)
	if err != nil {
		t.Fatal(err)
	}
	f, err := os.Open("../../examples/hmac/vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	suite, err := vector.Load(f)
	f.Close()
	if err != nil {
		t.Fatal(err)
	}
	if err := st.PutVectors(ctx, key.Hash, suite); err != nil {
		t.Fatal(err)
	}
	sj, _ := json.Marshal(suite)
	now := time.Now().UTC()
	if _, err := st.PutRendering(ctx, catalog.Rendering{IntentHash: key.Hash, Lang: "go", Body: "gobody", BehaviorHash: strings.Repeat("a", 64),
		Status: "verified", VerifiedAt: &now, SuiteJSON: sj}); err != nil {
		t.Fatal(err)
	}

	entered := make(chan struct{}, 1)
	b := &build.Builder{Store: st, Translator: blockingTranslator{entered}}
	bctx, cancel := context.WithCancel(ctx)
	defer cancel()
	type result struct {
		out string
		err error
	}
	done := make(chan result, 1)
	var errb bytes.Buffer
	go func() {
		out, err := buildOutput(bctx, realBuildClient{st: st, b: b}, key.Hash, "python", &errb)
		done <- result{out, err}
	}()
	select {
	case <-entered:
	case <-time.After(60 * time.Second):
		t.Fatal("translator never entered")
	}
	cancel()
	var r result
	select {
	case r = <-done:
	case <-time.After(60 * time.Second):
		t.Fatal("build did not stop")
	}
	var ce *canceledError
	if r.out != "" || !errors.As(r.err, &ce) || ce.id == "" || r.err.Error() != "build canceled (build "+ce.id+")" {
		t.Fatalf("got %q %v", r.out, r.err)
	}
	if exitCodeFor(r.err) != 130 || exitCodeFor(errors.New("x")) != 1 {
		t.Fatal("exit codes")
	}
	bd, err := st.GetBuild(ctx, ce.id)
	if err != nil || bd.Status != "failed" || bd.ErrorClass != "canceled" || bd.FinishedAt == nil {
		t.Fatalf("row: %+v %v", bd, err)
	}
	unlock, err := st.LockBuild(ctx, key.Hash, "python", 0)
	if err != nil {
		t.Fatalf("lock still held: %v", err)
	}
	unlock()

	// --sweep fails only the cli rows a SIGKILLed build left behind
	cli, _ := st.CreateBuild(ctx, key.Hash, "python", "cli", "t")
	_ = st.StartBuild(ctx, cli, 1)
	httpID, _ := st.CreateBuild(ctx, key.Hash, "python", "http", "t")
	out, err := sweepBuildsOutput(ctx, st)
	if err != nil || out != "interrupted 1\n" {
		t.Fatalf("sweep: %q %v", out, err)
	}
	if bd, _ := st.GetBuild(ctx, cli); bd.Status != "failed" || bd.ErrorClass != "interrupted" {
		t.Fatalf("cli row: %+v", bd)
	}
	if bd, _ := st.GetBuild(ctx, httpID); bd.Status != "queued" {
		t.Fatalf("http row touched: %+v", bd)
	}
}

func TestBuildCommandTimeoutCoversWorstCase(t *testing.T) {
	if buildTimeout != 45*time.Minute {
		t.Fatalf("buildTimeout %v", buildTimeout)
	}
}
