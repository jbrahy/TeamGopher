package server

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/TeamGopher/burrow/build"
	"github.com/TeamGopher/burrow/catalog"
	"github.com/TeamGopher/burrow/contract"
	"github.com/TeamGopher/burrow/sandbox"
	"github.com/TeamGopher/burrow/translate"
	"github.com/jackc/pgx/v5/pgxpool"
)

const refBehavior = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

type fakeTr struct {
	entered chan struct{}
	block   bool
}

func (fakeTr) Name() string { return "fake/t1" }
func (f fakeTr) Translate(ctx context.Context, _ translate.Request) (string, error) {
	if f.entered != nil {
		select {
		case f.entered <- struct{}{}:
		default:
		}
	}
	if f.block {
		<-ctx.Done()
		return "", ctx.Err()
	}
	return "", errors.New("unused")
}

// fakeRunner prepares through a real builder and runs through run.
type fakeRunner struct {
	b      *build.Builder
	run    func(ctx context.Context, id string) (build.Result, error)
	runGen func(ctx context.Context, id string) (build.Result, error)
}

func (f *fakeRunner) PrepareGenerate(ctx context.Context, req build.GenerateRequest) (build.GenerateStart, error) {
	return f.b.PrepareGenerate(ctx, req)
}

func (f *fakeRunner) RunGenerate(ctx context.Context, id string) (build.Result, error) {
	return f.runGen(ctx, id)
}

func (f *fakeRunner) Prepare(ctx context.Context, hash, lang, origin string) (*catalog.Rendering, string, error) {
	return f.b.Prepare(ctx, hash, lang, origin)
}

func (f *fakeRunner) Run(ctx context.Context, id string) (build.Result, error) {
	return f.run(ctx, id)
}

// buildEnv is a service over a throwaway schema with n functions that each
// have a verified Go rendering; hashes holds their intent hashes.
type buildEnv struct {
	svc    *Service
	st     *catalog.Store
	pool   *pgxpool.Pool
	hashes []string
}

func newBuildEnv(t *testing.T, n int) *buildEnv {
	t.Helper()
	st, pool := newTestStorePool(t)
	c, suite := hmacFixture(t)
	env := &buildEnv{st: st, pool: pool}
	objects := []string{"Hmac.Signature", "Hmac.Digest", "Hmac.Token", "Hmac.Seal", "Hmac.Stamp", "Hmac.Mark"}
	for i := 0; i < n; i++ {
		ci := c
		ci.Object = objects[i]
		env.hashes = append(env.hashes, putVerifiedLang(t, st, ci, suite, "go", "gobody", refBehavior))
	}
	env.svc = New(st, nil, nil, sandbox.Runner{})
	return env
}

func (e *buildEnv) useRunner(run func(ctx context.Context, id string) (build.Result, error)) {
	e.svc.runner = &fakeRunner{b: &build.Builder{Store: e.st, Translator: fakeTr{}, Writer: fakeWriter{}}, run: run}
}

func buildCount(t *testing.T, pool *pgxpool.Pool) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(context.Background(), `select count(*) from builds`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func intp(i int) *int { return &i }

// putVerifiedLangBody stores a verified rendering of an existing function.
func putVerifiedLangBody(t *testing.T, st *catalog.Store, hash, lang, body string) {
	t.Helper()
	now := time.Now().UTC()
	r := catalog.Rendering{IntentHash: hash, Lang: lang, Body: body, BehaviorHash: refBehavior, Status: "verified", VerifiedAt: &now, SuiteJSON: storedSuiteJSON(t, st, hash)}
	if _, err := st.PutRendering(context.Background(), r); err != nil {
		t.Fatal(err)
	}
}

func TestStartBuildServed200(t *testing.T) {
	env := newBuildEnv(t, 1)
	putVerifiedLangBody(t, env.st, env.hashes[0], "python", "pybody")
	env.useRunner(func(context.Context, string) (build.Result, error) { t.Fatal("run called"); return build.Result{}, nil })
	res, err := env.svc.StartBuild(context.Background(), env.hashes[0], "python")
	if err != nil || res.ID != "" || res.Status != "verified" || res.Rendering == nil || res.Rendering.Body != "pybody" || res.Lang != "python" || res.Key == "" {
		t.Fatalf("got %+v %v", res, err)
	}
	if n := buildCount(t, env.pool); n != 0 {
		t.Fatalf("%d build rows", n)
	}
}

func TestStartBuildQueued202AndDuplicate(t *testing.T) {
	env := newBuildEnv(t, 1)
	release := make(chan struct{})
	started := make(chan string, 4)
	env.useRunner(func(ctx context.Context, id string) (build.Result, error) {
		started <- id
		<-release
		return build.Result{}, errors.New("stop")
	})
	ctx, cancel := context.WithCancel(context.Background())
	env.svc.StartBuilds(ctx)
	t.Cleanup(func() { close(release); cancel(); env.svc.WaitBuilds() })

	first, err := env.svc.StartBuild(context.Background(), env.hashes[0], "python")
	if err != nil || len(first.ID) != 32 || first.Status != "queued" || first.Rendering != nil || first.Lang != "python" {
		t.Fatalf("first: %+v %v", first, err)
	}
	if got := <-started; got != first.ID {
		t.Fatalf("ran %q", got)
	}
	// the build is running now: a duplicate gets the same id and no second row
	again, err := env.svc.StartBuild(context.Background(), env.hashes[0], "python")
	if err != nil || again.ID != first.ID || again.Status != "queued" && again.Status != "running" {
		t.Fatalf("duplicate: %+v %v", again, err)
	}
	if n := buildCount(t, env.pool); n != 1 {
		t.Fatalf("%d build rows, want 1", n)
	}
}

func TestStartBuildDuplicateAfterRowFinished(t *testing.T) {
	// the window between Run finishing the row and the worker releasing the slot
	env := newBuildEnv(t, 2)
	ctx := context.Background()
	env.useRunner(func(context.Context, string) (build.Result, error) { t.Fatal("run called"); return build.Result{}, nil })
	hold := func(hash string) string {
		id, err := env.st.CreateBuild(ctx, hash, "python", "http", "fake/t1")
		if err != nil {
			t.Fatal(err)
		}
		if err := env.st.StartBuild(ctx, id, 1); err != nil {
			t.Fatal(err)
		}
		env.svc.bmu.Lock()
		env.svc.active[hash+"/python"] = id
		env.svc.bmu.Unlock()
		return id
	}
	failed := hold(env.hashes[0])
	if err := env.st.FinishBuild(ctx, failed, "failed", nil, "attempts_exhausted"); err != nil {
		t.Fatal(err)
	}
	r, err := env.svc.StartBuild(ctx, env.hashes[0], "python")
	if err != nil || r.ID != failed || r.Status != "failed" || r.Rendering != nil {
		t.Fatalf("failed row: %+v %v", r, err)
	}
	ok := hold(env.hashes[1])
	putVerifiedLangBody(t, env.st, env.hashes[1], "python", "pybody")
	if err := env.st.FinishBuild(ctx, ok, "verified", intp(1), ""); err != nil {
		t.Fatal(err)
	}
	r, err = env.svc.StartBuild(ctx, env.hashes[1], "python")
	if err != nil || r.ID != "" || r.Status != "verified" || r.Rendering == nil || r.Rendering.Body != "pybody" {
		t.Fatalf("verified row: %+v %v", r, err)
	}
}

func TestStartBuildVerifiedRowWithoutServedRendering(t *testing.T) {
	// the row says verified but no rendering is served yet: retryable 409, not a
	// 202 with status verified and a null rendering
	env := newBuildEnv(t, 1)
	ctx := context.Background()
	env.useRunner(func(context.Context, string) (build.Result, error) { t.Fatal("run called"); return build.Result{}, nil })
	id, err := env.st.CreateBuild(ctx, env.hashes[0], "python", "http", "fake/t1")
	if err != nil {
		t.Fatal(err)
	}
	if err := env.st.StartBuild(ctx, id, 1); err != nil {
		t.Fatal(err)
	}
	env.svc.bmu.Lock()
	env.svc.active[env.hashes[0]+"/python"] = id
	env.svc.bmu.Unlock()
	if err := env.st.FinishBuild(ctx, id, "verified", intp(1), ""); err != nil {
		t.Fatal(err)
	}
	r, err := env.svc.StartBuild(ctx, env.hashes[0], "python")
	if !errors.Is(err, errBuildRunning) {
		t.Fatalf("got %+v %v, want errBuildRunning", r, err)
	}
	if r.Status != "" || r.ID != "" || r.Rendering != nil {
		t.Fatalf("partial answer leaked: %+v", r)
	}
	// once the rendering is served the same request answers 200 with it
	putVerifiedLangBody(t, env.st, env.hashes[0], "python", "pybody")
	r, err = env.svc.StartBuild(ctx, env.hashes[0], "python")
	if err != nil || r.ID != "" || r.Status != "verified" || r.Rendering == nil || r.Rendering.Body != "pybody" {
		t.Fatalf("after served: %+v %v", r, err)
	}
}

func TestStartBuildQueueFull429(t *testing.T) {
	env := newBuildEnv(t, maxBuilds+1)
	release := make(chan struct{})
	env.useRunner(func(ctx context.Context, id string) (build.Result, error) {
		<-release
		return build.Result{}, errors.New("stop")
	})
	ctx, cancel := context.WithCancel(context.Background())
	env.svc.StartBuilds(ctx)
	t.Cleanup(func() { close(release); cancel(); env.svc.WaitBuilds() })
	for i := 0; i < maxBuilds; i++ {
		if _, err := env.svc.StartBuild(context.Background(), env.hashes[i], "python"); err != nil {
			t.Fatalf("build %d: %v", i, err)
		}
	}
	before := buildCount(t, env.pool)
	_, err := env.svc.StartBuild(context.Background(), env.hashes[maxBuilds], "python")
	if !errors.Is(err, ErrBusy) || !errors.Is(err, errBuildsBusy) {
		t.Fatalf("got %v", err)
	}
	if n := buildCount(t, env.pool); n != before {
		t.Fatalf("a row was created for a rejected build: %d -> %d", before, n)
	}
	// a served rendering is still answered when the queue is full
	putVerifiedLangBody(t, env.st, env.hashes[maxBuilds], "python", "pybody")
	if r, err := env.svc.StartBuild(context.Background(), env.hashes[maxBuilds], "python"); err != nil || r.ID != "" || r.Status != "verified" || r.Rendering == nil || r.Rendering.Body != "pybody" {
		t.Fatalf("served when full: %+v %v", r, err)
	}
	// a duplicate of a queued one still answers with its id
	if r, err := env.svc.StartBuild(context.Background(), env.hashes[0], "python"); err != nil || r.ID == "" {
		t.Fatalf("duplicate when full: %+v %v", r, err)
	}
}

func TestStartBuildNoReference409(t *testing.T) {
	env := newBuildEnv(t, 0)
	c, suite := hmacFixture(t)
	key, _, err := env.st.Put(context.Background(), c)
	if err != nil {
		t.Fatal(err)
	}
	_ = suite
	env.svc.runner = &fakeRunner{b: &build.Builder{Store: env.st, Translator: fakeTr{}}}
	_, err = env.svc.StartBuild(context.Background(), key.Hash, "python")
	if err == nil || !strings.Contains(err.Error(), "no verified go rendering") {
		t.Fatalf("got %v", err)
	}
	if _, err := env.svc.StartBuild(context.Background(), strings.Repeat("0", 64), "python"); !errors.Is(err, catalog.ErrNotFound) {
		t.Fatalf("unknown: %v", err)
	}
	if _, err := env.svc.StartBuild(context.Background(), "bad", "python"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("bad key: %v", err)
	}
	if _, err := env.svc.StartBuild(context.Background(), key.Hash, "cobol"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("bad lang: %v", err)
	}
	if n := buildCount(t, env.pool); n != 0 {
		t.Fatalf("%d build rows", n)
	}
}

func TestBuildStatusShapes(t *testing.T) {
	env := newBuildEnv(t, 1)
	ctx := context.Background()
	h := env.hashes[0]
	mk := func() string {
		id, err := env.st.CreateBuild(ctx, h, "python", "http", "fake/t1")
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	q := mk()
	info, err := env.svc.BuildStatus(ctx, q)
	if err != nil || info.Status != "queued" || info.ID != q || info.Attempts != 0 || info.ErrorClass != "" || info.Rendering != nil || info.FinishedAt != nil || info.CreatedAt.IsZero() || info.Lang != "python" || info.Key == "" {
		t.Fatalf("queued: %+v %v", info, err)
	}
	run := mk()
	if err := env.st.StartBuild(ctx, run, 1); err != nil {
		t.Fatal(err)
	}
	if info, err = env.svc.BuildStatus(ctx, run); err != nil || info.Status != "running" {
		t.Fatalf("running: %+v %v", info, err)
	}
	failed := mk()
	_ = env.st.StartBuild(ctx, failed, 1)
	_ = env.st.PutBuildAttempt(ctx, failed, catalog.BuildAttempt{Attempt: 1, Status: "compile_error", Duration: time.Second})
	if err := env.st.FinishBuild(ctx, failed, "failed", nil, "attempts_exhausted"); err != nil {
		t.Fatal(err)
	}
	if info, err = env.svc.BuildStatus(ctx, failed); err != nil || info.Status != "failed" || info.ErrorClass != "attempts_exhausted" || info.Attempts != 1 || info.FinishedAt == nil || info.Rendering != nil {
		t.Fatalf("failed: %+v %v", info, err)
	}
	ok := mk()
	_ = env.st.StartBuild(ctx, ok, 1)
	putVerifiedLangBody(t, env.st, h, "python", "pybody")
	if err := env.st.FinishBuild(ctx, ok, "verified", intp(1), ""); err != nil {
		t.Fatal(err)
	}
	if info, err = env.svc.BuildStatus(ctx, ok); err != nil || info.Status != "verified" || info.Rendering == nil || info.Rendering.Body != "pybody" || info.ErrorClass != "" {
		t.Fatalf("verified: %+v %v", info, err)
	}
	if _, err := env.svc.BuildStatus(ctx, "XYZ"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("bad id: %v", err)
	}
	if _, err := env.svc.BuildStatus(ctx, strings.Repeat("0", 32)); !errors.Is(err, catalog.ErrNotFound) {
		t.Fatalf("unknown: %v", err)
	}
}

// slowVerifier blocks inside Verify until released.
type slowVerifier struct {
	in      chan struct{}
	release chan struct{}
}

func (v slowVerifier) Verify(ctx context.Context, _, _ contract.Contract) (bool, error) {
	v.in <- struct{}{}
	select {
	case <-v.release:
	case <-ctx.Done():
	}
	return true, nil
}

func TestSharedModelSlot(t *testing.T) {
	waiting := make(chan struct{}, 1)
	sv := slowVerifier{in: make(chan struct{}, 1), release: make(chan struct{})}
	svc := New(nil, nil, sv, sandbox.Runner{})
	svc.waiting = func() { waiting <- struct{}{} }
	svc.Builder = &build.Builder{}
	wctx, stop := context.WithCancel(context.Background())
	svc.StartBuilds(wctx)
	defer func() { stop(); svc.WaitBuilds() }()
	if svc.Builder.Slot == nil {
		t.Fatal("StartBuilds did not give the builder the shared slot")
	}
	rel, err := svc.Builder.Slot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := serialVerifier{svc}.Verify(context.Background(), contract.Contract{}, contract.Contract{})
		done <- err
	}()
	select {
	case <-waiting:
	case <-time.After(5 * time.Second):
		t.Fatal("lookup verification did not wait for the slot")
	}
	select {
	case <-sv.in:
		t.Fatal("verifier ran while a translation held the slot")
	case <-time.After(100 * time.Millisecond):
	}
	rel()
	select {
	case <-sv.in:
	case <-time.After(5 * time.Second):
		t.Fatal("verifier never ran")
	}
	// and the other direction: a held verification blocks the translator's slot
	cctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if _, err := svc.Builder.Slot(cctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("slot while verifying: %v", err)
	}
	close(sv.release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestShutdownMarksCanceled(t *testing.T) {
	env := newBuildEnv(t, 2)
	entered := make(chan struct{}, 1)
	env.svc.Builder = &build.Builder{Store: env.st, Runner: sandbox.Runner{}, Translator: fakeTr{entered: entered, block: true}}
	ctx, cancel := context.WithCancel(context.Background())
	env.svc.StartBuilds(ctx)
	running, err := env.svc.StartBuild(context.Background(), env.hashes[0], "python")
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-entered:
	case <-time.After(30 * time.Second):
		t.Fatal("translator never entered")
	}
	waiting, err := env.svc.StartBuild(context.Background(), env.hashes[1], "python")
	if err != nil {
		t.Fatal(err)
	}
	cancel()
	done := make(chan struct{})
	go func() { env.svc.WaitBuilds(); close(done) }()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("WaitBuilds did not return")
	}
	for _, id := range []string{running.ID, waiting.ID} {
		info, err := env.svc.BuildStatus(context.Background(), id)
		if err != nil || info.Status != "failed" || info.ErrorClass != "canceled" || info.FinishedAt == nil {
			t.Fatalf("%s: %+v %v", id, info, err)
		}
	}
	if len(env.svc.active) != 0 {
		t.Fatalf("active builds left: %v", env.svc.active)
	}

	// a crash leaves rows queued or running; the next startup marks them interrupted
	crashed, _ := env.st.CreateBuild(context.Background(), env.hashes[0], "python", "http", "fake/t1")
	_ = env.st.StartBuild(context.Background(), crashed, 1)
	n, err := env.st.FailInterruptedBuilds(context.Background(), "http")
	if err != nil || n != 1 {
		t.Fatalf("sweep: %d %v", n, err)
	}
	if info, _ := env.svc.BuildStatus(context.Background(), crashed); info.Status != "failed" || info.ErrorClass != "interrupted" {
		t.Fatalf("crashed: %+v", info)
	}
}

func TestBuildPanicFinishesInternal(t *testing.T) {
	env := newBuildEnv(t, 2)
	logs := make(chan string, 16)
	env.svc.BuildLog = func(l string) { logs <- l }
	calls := 0
	env.useRunner(func(context.Context, string) (build.Result, error) {
		calls++
		if calls == 1 {
			panic("secret-panic-text")
		}
		return build.Result{}, errors.New("database " + marker)
	})
	ctx, cancel := context.WithCancel(context.Background())
	env.svc.StartBuilds(ctx)
	var all []string
	waitLog := func(want string) {
		t.Helper()
		timeout := time.After(60 * time.Second)
		for {
			select {
			case l := <-logs:
				all = append(all, l)
				if strings.Contains(l, want) {
					return
				}
			case <-timeout:
				t.Fatalf("no log line %q in %v", want, all)
			}
		}
	}
	first, err := env.svc.StartBuild(context.Background(), env.hashes[0], "python")
	if err != nil {
		t.Fatal(err)
	}
	waitLog("id=" + first.ID + " kind=translate failed class=internal")
	// the worker survived the panic: a second build runs and a database
	// error from Run finishes it as upstream
	second, err := env.svc.StartBuild(context.Background(), env.hashes[1], "python")
	if err != nil {
		t.Fatal(err)
	}
	waitLog("id=" + second.ID + " kind=translate failed class=upstream")
	for id, class := range map[string]string{first.ID: "internal", second.ID: "upstream"} {
		if info, err := env.svc.BuildStatus(context.Background(), id); err != nil || info.Status != "failed" || info.ErrorClass != class {
			t.Fatalf("%s: %+v %v", id, info, err)
		}
	}
	cancel()
	env.svc.WaitBuilds()
	if j := strings.Join(all, "\n"); strings.Contains(j, "secret-panic-text") || strings.Contains(j, marker) {
		t.Fatalf("log leaks: %s", j)
	}
}

func TestBuildTimeoutCoversWorstCase(t *testing.T) {
	if buildTimeout != 45*time.Minute {
		t.Fatalf("buildTimeout %v", buildTimeout)
	}
}

func TestStartBuildNotConfigured(t *testing.T) {
	svc := New(nil, nil, nil, sandbox.Runner{})
	_, err := svc.StartBuild(context.Background(), "hmac/signature/validate@bc103e9a75b9", "python")
	if !errors.Is(err, errBuildsNotConfigured) {
		t.Fatalf("err = %v, want errBuildsNotConfigured", err)
	}
	if got := upstreamClass(err); got != "builds_not_configured" {
		t.Errorf("class %q", got)
	}
}
