package server

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/TeamGopher/burrow/build"
	"github.com/TeamGopher/burrow/catalog"
	"github.com/TeamGopher/burrow/contract"
	"github.com/TeamGopher/burrow/gate"
	"github.com/TeamGopher/burrow/plugin"
	"github.com/TeamGopher/burrow/sandbox"
	"github.com/TeamGopher/burrow/vector"
	"github.com/TeamGopher/burrow/verify"
)

var errScripted = errors.New("scripted engine error")

// gateInput is a valid gate request: the hmac fixture contract and its suite.
func gateInput(t *testing.T) GateInput {
	t.Helper()
	c, suite := hmacFixture(t)
	return GateInput{Contract: c, Vectors: suite}
}

// failEmbedder fails the test when it is called.
type failEmbedder struct{ t *testing.T }

func (failEmbedder) Model() string { return "fake-model" }
func (e failEmbedder) Embed(context.Context, string, catalog.Role) ([]float32, error) {
	e.t.Error("embedder called")
	return nil, errors.New("embedder called")
}

// failVerifier fails the test when it is called.
type failVerifier struct{ t *testing.T }

func (v failVerifier) Verify(context.Context, contract.Contract, contract.Contract) (bool, error) {
	v.t.Error("verifier called")
	return false, errors.New("verifier called")
}

// hitOutcome is a scripted gate hit on the stored function c.
func hitOutcome(t *testing.T, c contract.Contract) gate.Outcome {
	t.Helper()
	k, err := c.Key()
	if err != nil {
		t.Fatal(err)
	}
	content := strings.Repeat("c", 64)
	bv, err := gate.BundleVersion(content)
	if err != nil {
		t.Fatal(err)
	}
	n := 4
	chosen, rule := k.String(), "only_pass"
	return gate.Outcome{
		Result:        "hit",
		Winner:        &gate.Candidate{Key: k, Contract: c, FoundBy: "exact"},
		Rendering:     &gate.Served{Version: 1, Body: "body", ContentHash: content, BehaviorHash: strings.Repeat("b", 64)},
		BundleVersion: bv,
		Trail: gate.Trail{Key: k.String(), KeyHash: k.Hash, Embedding: "unavailable",
			Candidates: []gate.TrailCandidate{{Key: k.String(), FoundBy: "exact", Served: true, TypeGate: "pass",
				Prefilter: "skipped", VectorGate: gate.VectorGate{Status: "pass", Passed: 3, Total: 3},
				BundleVersion: &bv, BodyBytes: &n}},
			Verdict: gate.Verdict{Result: "hit", Chosen: &chosen, Rule: &rule}, MS: 7},
	}
}

func scripted(o gate.Outcome, err error) func(context.Context, *gate.Engine, gate.Request) (gate.Outcome, error) {
	return func(context.Context, *gate.Engine, gate.Request) (gate.Outcome, error) { return o, err }
}

func TestLookupGateBusy(t *testing.T) {
	svc := New(nil, nil, nil, sandbox.Runner{})
	hold, entered := make(chan struct{}), make(chan struct{}, 2)
	svc.gateFn = func(ctx context.Context, _ *gate.Engine, _ gate.Request) (gate.Outcome, error) {
		entered <- struct{}{}
		<-hold
		return gate.Outcome{}, errScripted
	}
	in := gateInput(t)
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := svc.LookupGate(context.Background(), in); !errors.Is(err, errScripted) {
				t.Errorf("held lookup: %v", err)
			}
		}()
	}
	<-entered
	<-entered
	start := time.Now()
	_, err := svc.LookupGate(context.Background(), in)
	if !errors.Is(err, ErrBusy) || time.Since(start) > time.Second {
		t.Fatalf("third lookup: %v after %v", err, time.Since(start))
	}
	close(hold)
	wg.Wait()
}

// A slot is released when the engine fails, so failed lookups never make later ones busy.
func TestLookupGateSlotReleasedOnError(t *testing.T) {
	svc := New(nil, nil, nil, sandbox.Runner{})
	svc.gateFn = scripted(gate.Outcome{}, errScripted)
	for i := 0; i < 2*maxGateLookups+1; i++ {
		if _, err := svc.LookupGate(context.Background(), gateInput(t)); !errors.Is(err, errScripted) {
			t.Fatalf("lookup %d: %v", i, err)
		}
	}
}

func TestLookupGateRunnerLimit(t *testing.T) {
	svc := New(nil, nil, nil, sandbox.Runner{Podman: "podman-x", Timeout: 5 * time.Second})
	called := false
	svc.gateFn = func(_ context.Context, e *gate.Engine, _ gate.Request) (gate.Outcome, error) {
		called = true
		cr, ok := e.Runner.(*countingRunner)
		if !ok {
			t.Fatalf("runner is %T", e.Runner)
		}
		if cr.r.Timeout != 30*time.Second || cr.r.Podman != "podman-x" {
			t.Errorf("runner %+v, want the service runner with Timeout 30s", cr.r)
		}
		if e.RunLimit != 30*time.Second || e.Budget != 200*time.Second {
			t.Errorf("run limit %v budget %v", e.RunLimit, e.Budget)
		}
		if _, ok := e.Source.(GateSource); !ok {
			t.Errorf("source is %T", e.Source)
		}
		return gate.Outcome{}, errScripted
	}
	if _, err := svc.LookupGate(context.Background(), gateInput(t)); !errors.Is(err, errScripted) || !called {
		t.Fatalf("err %v called %v", err, called)
	}
	if svc.Runner.Timeout != 5*time.Second {
		t.Fatalf("service runner changed: %v", svc.Runner.Timeout)
	}
}

func TestLookupGateNoPrefilterByDefault(t *testing.T) {
	svc := New(nil, nil, failVerifier{t}, sandbox.Runner{})
	in := gateInput(t)
	run := func() *gate.Engine {
		var got *gate.Engine
		svc.gateFn = func(ctx context.Context, e *gate.Engine, req gate.Request) (gate.Outcome, error) {
			got = e
			return gate.Outcome{}, errScripted
		}
		if _, err := svc.LookupGate(context.Background(), in); !errors.Is(err, errScripted) {
			t.Fatal(err)
		}
		return got
	}
	e := run()
	if e.Prefilter != nil {
		// A prefilter that exists must not reach the verifier either.
		_, _ = e.Prefilter.Keep(context.Background(), in.Contract, in.Contract)
		t.Fatal("prefilter set while GatePrefilter is false")
	}
	// Enabled: the prefilter goes through the service's verifier.
	ok := &fakeVerifier{ok: false}
	svc.Verifier = ok
	svc.GatePrefilter = true
	e = run()
	if e.Prefilter == nil {
		t.Fatal("no prefilter while GatePrefilter is true")
	}
	if keep, err := e.Prefilter.Keep(context.Background(), in.Contract, in.Contract); err != nil || keep || ok.n.Load() != 1 {
		t.Fatalf("keep %v err %v calls %d", keep, err, ok.n.Load())
	}
}

// trailRow is the stored row of one trail.
type trailRow struct {
	requestID, result, reason, hitHash string
	hitVersion                         *int
	pinned                             bool
	candidates, runs                   int
	trail, contract, vectors           []byte
}

func loadTrail(t *testing.T, pool *pgxpool.Pool, id int64) trailRow {
	t.Helper()
	var r trailRow
	var reason, hit *string
	err := pool.QueryRow(context.Background(),
		`select request_id, result, reason, hit_hash, hit_version, pinned, candidates, sandbox_runs, trail::text,
		     request_contract::text, request_vectors::text from lookup_trails where id = $1`, id).
		Scan(&r.requestID, &r.result, &reason, &hit, &r.hitVersion, &r.pinned, &r.candidates, &r.runs, &r.trail,
			&r.contract, &r.vectors)
	if err != nil {
		t.Fatal(err)
	}
	if reason != nil {
		r.reason = *reason
	}
	if hit != nil {
		r.hitHash = *hit
	}
	return r
}

func TestLookupGateStoresTrailHit(t *testing.T) {
	st, pool := newTestStorePool(t)
	c, suite := hmacFixture(t)
	hash := putVerified(t, st, c, "body")
	svc := New(st, nil, nil, sandbox.Runner{})
	o := hitOutcome(t, c)
	svc.gateFn = scripted(o, nil)
	res, err := svc.LookupGate(context.Background(), GateInput{Contract: c, Vectors: suite})
	if err != nil {
		t.Fatal(err)
	}
	if res.TrailID < 1 || res.Outcome.Trail.ID != res.TrailID || res.Outcome.Result != "hit" || res.Stored == nil ||
		res.Key != o.Winner.Key.String() || res.AwaitingConfirmation {
		t.Fatalf("got %+v", res)
	}
	row := loadTrail(t, pool, res.TrailID)
	if row.result != "hit" || row.reason != "" || row.hitHash != hash || row.hitVersion == nil || *row.hitVersion != 1 ||
		row.candidates != 1 || row.runs != 0 || row.pinned || row.requestID != res.Outcome.Trail.RequestID {
		t.Fatalf("row %+v", row)
	}
	if row.contract != nil || row.vectors != nil {
		t.Fatalf("hit row keeps the request: contract %s vectors %s", row.contract, row.vectors)
	}
	if !regexp.MustCompile(`^[0-9a-f]{16}$`).MatchString(row.requestID) {
		t.Fatalf("request id %q", row.requestID)
	}
	var tr gate.Trail
	if err := json.Unmarshal(row.trail, &tr); err != nil || tr.Verdict.Result != "hit" || len(tr.Candidates) != 1 {
		t.Fatalf("trail %s %v", row.trail, err)
	}
}

func TestLookupGateStoresTrailMiss(t *testing.T) {
	st, pool := newTestStorePool(t)
	in := gateInput(t)
	svc := New(st, nil, nil, sandbox.Runner{})
	// The real engine: nothing stored and no embedder is a no_candidate miss that runs nothing.
	res, err := svc.LookupGate(context.Background(), in)
	if err != nil {
		t.Fatal(err)
	}
	if res.Outcome.Result != "miss" || res.Outcome.Reason != "no_candidate" || res.Stored != nil || res.Key != "" ||
		res.Outcome.Trail.Embedding != "unavailable" {
		t.Fatalf("got %+v", res)
	}
	row := loadTrail(t, pool, res.TrailID)
	if row.result != "miss" || row.reason != "no_candidate" || row.hitHash != "" || row.hitVersion != nil || row.runs != 0 {
		t.Fatalf("row %+v", row)
	}
	var gotC contract.Contract
	if err := json.Unmarshal(row.contract, &gotC); err != nil || gotC.Verb != in.Contract.Verb || gotC.Object != in.Contract.Object {
		t.Fatalf("contract %s %v", row.contract, err)
	}
	var gotV vector.Suite
	if err := json.Unmarshal(row.vectors, &gotV); err != nil || len(gotV) != len(in.Vectors) || gotV[0].Name != in.Vectors[0].Name {
		t.Fatalf("vectors %s %v", row.vectors, err)
	}
	var n int
	if err := pool.QueryRow(context.Background(), `select count(*) from miss_log where id = $1 and reason = 'no_candidate'
		and request_vectors is not null`, res.TrailID).Scan(&n); err != nil || n != 1 {
		t.Fatalf("miss_log %d %v", n, err)
	}
	// not_eligible: the real engine runs nothing and the row has no candidates.
	c, suite := hmacFixture(t)
	c.Effects = []string{"network"}
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
	res, err = svc.LookupGate(context.Background(), GateInput{Contract: c, Vectors: suite})
	if err != nil {
		t.Fatal(err)
	}
	row = loadTrail(t, pool, res.TrailID)
	if row.reason != "not_eligible" || row.candidates != 0 || row.runs != 0 || row.contract == nil {
		t.Fatalf("not eligible row %+v", row)
	}
}

func TestLookupGateTrailFailureIsError(t *testing.T) {
	st, pool := newTestStorePool(t)
	c, suite := hmacFixture(t)
	c.Verb = "SecretVerbText"
	// A hit on a function that is not stored: the database refuses hit_hash.
	svc := New(st, nil, nil, sandbox.Runner{})
	svc.gateFn = scripted(hitOutcome(t, c), nil)
	var lines []string
	svc.GateLog = func(l string) { lines = append(lines, l) }
	res, err := svc.LookupGate(context.Background(), GateInput{Contract: c, Vectors: suite})
	if !errors.Is(err, ErrGateTrail) || err.Error() != ErrGateTrail.Error() {
		t.Fatalf("err %v", err)
	}
	if res.Outcome.Result != "" || res.Stored != nil || res.TrailID != 0 || res.Outcome.Winner != nil {
		t.Fatalf("answer returned without its record: %+v", res)
	}
	for _, l := range lines {
		if strings.Contains(l, "SecretVerbText") || strings.Contains(l, "Failing row") || strings.Contains(l, "hit_hash") {
			t.Fatalf("log line carries detail: %q", l)
		}
	}
	if n := count(t, pool, "lookup_trails"); n != 0 {
		t.Fatalf("%d trails", n)
	}
	// The slot was released: the next lookup is not busy.
	for i := 0; i < maxGateLookups; i++ {
		if _, err := svc.LookupGate(context.Background(), GateInput{Contract: c, Vectors: suite}); !errors.Is(err, ErrGateTrail) {
			t.Fatalf("lookup %d after a trail failure: %v", i, err)
		}
	}
}

func TestLookupGateRequestIDLinked(t *testing.T) {
	st, pool := newTestStorePool(t)
	svc := New(st, nil, nil, sandbox.Runner{})
	ctx := WithRequestID(context.Background(), "0123456789abcdef")
	if RequestID(ctx) != "0123456789abcdef" || RequestID(context.Background()) != "" {
		t.Fatal("request id not carried")
	}
	res, err := svc.LookupGate(ctx, gateInput(t))
	if err != nil {
		t.Fatal(err)
	}
	row := loadTrail(t, pool, res.TrailID)
	if res.Outcome.Trail.RequestID != "0123456789abcdef" || row.requestID != "0123456789abcdef" {
		t.Fatalf("trail %q row %q", res.Outcome.Trail.RequestID, row.requestID)
	}
	var tr gate.Trail
	if err := json.Unmarshal(row.trail, &tr); err != nil || tr.RequestID != "0123456789abcdef" {
		t.Fatalf("stored trail %s %v", row.trail, err)
	}
}

func TestLookupGateLogHasNoValues(t *testing.T) {
	st := newTestStore(t)
	c, suite := hmacFixture(t)
	putVerified(t, st, c, "body")
	svc := New(st, nil, nil, sandbox.Runner{})
	var lines []string
	svc.GateLog = func(l string) { lines = append(lines, l) }
	ctx := WithRequestID(context.Background(), "00000000000000aa")
	svc.gateFn = scripted(hitOutcome(t, c), nil)
	if _, err := svc.LookupGate(ctx, GateInput{Contract: c, Vectors: suite}); err != nil {
		t.Fatal(err)
	}
	svc.gateFn = nil
	other := c
	other.Object = "Hmac.Other"
	if _, err := svc.LookupGate(ctx, GateInput{Contract: other, Vectors: suite}); err != nil {
		t.Fatal(err)
	}
	if len(lines) != 2 {
		t.Fatalf("lines %q", lines)
	}
	re := regexp.MustCompile(`^gate id=[0-9a-f]{16} result=(hit|miss) reason=\S* candidates=\d runs=\d ms=\d+$`)
	k, _ := c.Key()
	for _, l := range lines {
		if !re.MatchString(l) {
			t.Errorf("line %q", l)
		}
		for _, bad := range []string{k.Path, k.Hash[:12], "Hmac", "body"} {
			if strings.Contains(l, bad) {
				t.Errorf("line %q carries %q", l, bad)
			}
		}
	}
	if !strings.Contains(lines[0], "result=hit reason= ") || !strings.Contains(lines[1], "result=miss reason=no_candidate ") {
		t.Fatalf("lines %q", lines)
	}
}

func TestLookupExactNeverEmbeds(t *testing.T) {
	st := newTestStore(t)
	c, _ := hmacFixture(t)
	putVerified(t, st, c, "func Run() {}")
	svc := New(st, failEmbedder{t}, failVerifier{t}, sandbox.Runner{})
	res, err := svc.LookupExact(context.Background(), c, "go")
	if err != nil {
		t.Fatal(err)
	}
	k, _ := c.Key()
	if res.Outcome != "exact" || res.Key != k.String() || res.Contract == nil || res.Rendering == nil ||
		res.Rendering.Body != "func Run() {}" || res.Considered != nil || res.AwaitingConfirmation {
		t.Fatalf("exact: %+v", res)
	}
	other := c
	other.Object = "Hmac.Other"
	res, err = svc.LookupExact(context.Background(), other, "go")
	if err != nil {
		t.Fatal(err)
	}
	if res.Outcome != "none" || res.Considered == nil || len(res.Considered) != 0 || res.Key != "" || res.Rendering != nil {
		t.Fatalf("none: %+v", res)
	}
	// Exact key, no rendering in the language: exact with no rendering.
	res, err = svc.LookupExact(context.Background(), c, "python")
	if err != nil || res.Outcome != "exact" || res.Rendering != nil {
		t.Fatalf("python: %+v %v", res, err)
	}
	if _, err := svc.LookupExact(context.Background(), c, "cobol"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("bad lang: %v", err)
	}
	bad := c
	bad.Verb = ""
	if _, err := svc.LookupExact(context.Background(), bad, "go"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("bad contract: %v", err)
	}
}

// storingVerify stores body as a rendering with status (verified or candidate) and reports it like verify does.
func storingVerify(status string) func(context.Context, *catalog.Store, sandbox.Runner, plugin.Language, string, []byte, verify.Options) (verify.Outcome, error) {
	return func(ctx context.Context, st *catalog.Store, _ sandbox.Runner, _ plugin.Language, hash string, body []byte, _ verify.Options) (verify.Outcome, error) {
		r := catalog.Rendering{IntentHash: hash, Lang: "go", Body: string(body), BehaviorHash: refBehavior, Status: status}
		if status == "verified" {
			now := time.Now().UTC()
			r.VerifiedAt = &now
		}
		sj, err := json.Marshal(mustVectors(ctx, st, hash))
		if err != nil {
			return verify.Outcome{}, err
		}
		r.SuiteJSON = sj
		v, err := st.PutRendering(ctx, r)
		if err != nil {
			return verify.Outcome{}, err
		}
		out := verify.Outcome{Version: v, Status: status, BehaviorHash: refBehavior}
		if status == "candidate" {
			items := []verify.VectorFailure{{Name: "v0", Expected: "1", Actual: "2"}}
			return out, &verify.Failures{Items: items}
		}
		return out, nil
	}
}

func mustVectors(ctx context.Context, st *catalog.Store, hash string) vector.Suite {
	s, err := st.Vectors(ctx, hash)
	if err != nil {
		panic(err)
	}
	return s
}

var testProv = catalog.Provenance{Project: "news-site", RunID: "20261025T1830Z-7", LeafID: "l12"}

func TestStoreProvenanceRecorded(t *testing.T) {
	st := newTestStore(t)
	c, suite := hmacFixture(t)
	svc := New(st, nil, nil, sandbox.Runner{})
	svc.verifyFn = storingVerify("verified")
	p := testProv
	res, err := svc.Store(context.Background(), StoreInput{Contract: c, Vectors: suite, Body: []byte("body"), Lang: "go", Provenance: &p})
	if err != nil {
		t.Fatal(err)
	}
	if res.Provenance == nil || *res.Provenance != testProv {
		t.Fatalf("echo %+v", res.Provenance)
	}
	k, _ := c.Key()
	got, err := st.ProvenanceOf(context.Background(), k.Hash, "go", 1, 20)
	if err != nil || len(got) != 1 || got[0].Provenance != testProv || got[0].Source != "store" {
		t.Fatalf("provenance %+v %v", got, err)
	}
	// A store without provenance echoes nil and records nothing more.
	res, err = svc.Store(context.Background(), StoreInput{Contract: c, Vectors: suite, Body: []byte("body"), Lang: "go"})
	if err != nil || res.Provenance != nil {
		t.Fatalf("no provenance: %+v %v", res, err)
	}
	if got, _ := st.ProvenanceOf(context.Background(), k.Hash, "go", 1, 20); len(got) != 1 {
		t.Fatalf("provenance after a plain store %+v", got)
	}
}

func TestStoreProvenanceCandidateRecorded(t *testing.T) {
	st := newTestStore(t)
	c, suite := hmacFixture(t)
	svc := New(st, nil, nil, sandbox.Runner{})
	svc.verifyFn = storingVerify("candidate")
	p := testProv
	res, err := svc.Store(context.Background(), StoreInput{Contract: c, Vectors: suite, Body: []byte("body"), Lang: "go", Provenance: &p})
	if err != nil || res.Status != "candidate" || res.Version != 1 {
		t.Fatalf("%+v %v", res, err)
	}
	k, _ := c.Key()
	got, err := st.ProvenanceOf(context.Background(), k.Hash, "go", 1, 20)
	if err != nil || len(got) != 1 || got[0].Source != "store" {
		t.Fatalf("provenance %+v %v", got, err)
	}
}

func TestStoreProvenanceInvalidNoWrite(t *testing.T) {
	st, pool := newTestStorePool(t)
	c, suite := hmacFixture(t)
	svc := New(st, nil, nil, sandbox.Runner{})
	svc.verifyFn = storingVerify("verified")
	for _, p := range []catalog.Provenance{
		{Project: "a@b", RunID: "r", LeafID: "l"},
		{Project: "p", RunID: "has space", LeafID: "l"},
		{Project: "p", RunID: "r", LeafID: strings.Repeat("x", 65)},
		{Project: "p", RunID: "r@x", LeafID: "l"},
		{Project: "p", RunID: "r"},
	} {
		p := p
		_, err := svc.Store(context.Background(), StoreInput{Contract: c, Vectors: suite, Body: []byte("body"), Lang: "go", Provenance: &p})
		if !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "provenance.") {
			t.Fatalf("%+v: %v", p, err)
		}
	}
	for _, table := range []string{"functions", "renderings", "rendering_provenance"} {
		if n := count(t, pool, table); n != 0 {
			t.Fatalf("%d rows in %s", n, table)
		}
	}
}

func TestStoreReusedAddsProvenance(t *testing.T) {
	st := newTestStore(t)
	c, suite := hmacFixture(t)
	hash := putVerifiedLang(t, st, c, suite, "go", "body", refBehavior)
	svc := New(st, nil, nil, sandbox.Runner{})
	svc.verifyFn = stubVerify(verify.Outcome{Version: 9}, errors.New("verify ran for a reused body"))
	p := testProv
	res, err := svc.Store(context.Background(), StoreInput{Contract: c, Vectors: suite, Body: []byte("body"), Lang: "go", Provenance: &p})
	if err != nil || !res.Reused || res.Version != 1 {
		t.Fatalf("%+v %v", res, err)
	}
	q := catalog.Provenance{Project: "other", RunID: "r:2", LeafID: "l1"}
	if _, err := svc.Store(context.Background(), StoreInput{Contract: c, Vectors: suite, Body: []byte("body"), Lang: "go", Provenance: &q}); err != nil {
		t.Fatal(err)
	}
	got, err := st.ProvenanceOf(context.Background(), hash, "go", 1, 20)
	if err != nil || len(got) != 2 {
		t.Fatalf("provenance %+v %v", got, err)
	}
}

func TestGenerateProvenanceCopied(t *testing.T) {
	env := newGenEnv(t, nil)
	env.svc.runner.(*fakeRunner).runGen = func(ctx context.Context, id string) (build.Result, error) {
		// The job stores a verified rendering and finishes the row with it.
		k, _ := env.c.Key()
		putVerifiedLangBody(t, env.st, k.Hash, "go", "gobody")
		v := 1
		if err := env.st.FinishBuild(ctx, id, "verified", &v, ""); err != nil {
			return build.Result{}, err
		}
		return build.Result{Attempts: 1}, nil
	}
	logs := make(chan string, 16)
	env.svc.BuildLog = func(l string) { logs <- l }
	defer env.start(t)()
	in := env.in(env.c, env.suite)
	p := testProv
	in.Provenance = &p
	got, err := env.svc.StartGenerate(context.Background(), in)
	if err != nil {
		t.Fatal(err)
	}
	waitLog(t, logs, "build id="+got.ID+" kind=generate verified attempts=1 model_calls=0")
	info, err := env.svc.BuildStatus(context.Background(), got.ID)
	if err != nil || info.Provenance == nil || *info.Provenance != testProv {
		t.Fatalf("build status %+v %v", info, err)
	}
	k, _ := env.c.Key()
	recs, err := env.st.ProvenanceOf(context.Background(), k.Hash, "go", 1, 20)
	if err != nil || len(recs) != 1 || recs[0].Provenance != testProv || recs[0].Source != "generate" {
		t.Fatalf("provenance %+v %v", recs, err)
	}
	// Invalid provenance is refused before anything is written.
	bad := catalog.Provenance{Project: "p", RunID: "a@b", LeafID: "l"}
	in2 := env.in(env.contractN(1), env.suite)
	in2.Provenance = &bad
	if _, err := env.svc.StartGenerate(context.Background(), in2); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "provenance.run_id") {
		t.Fatalf("invalid: %v", err)
	}
	k2, _ := env.contractN(1).Key()
	if _, err := env.st.Get(context.Background(), k2.Hash); !errors.Is(err, catalog.ErrNotFound) {
		t.Fatalf("invalid generate wrote the function: %v", err)
	}
}

func TestGetEchoesProvenance(t *testing.T) {
	st := newTestStore(t)
	c, suite := hmacFixture(t)
	svc := New(st, nil, nil, sandbox.Runner{})
	svc.verifyFn = storingVerify("verified")
	hash := putVerifiedLang(t, st, c, suite, "go", "body", refBehavior)
	_, info, found, err := svc.Get(context.Background(), hash, "go")
	if err != nil || !found || info.Provenance == nil || len(info.Provenance) != 0 {
		t.Fatalf("empty: %+v %v %v", info.Provenance, found, err)
	}
	for i := 0; i < 22; i++ {
		p := catalog.Provenance{Project: "p", RunID: "r" + strings.Repeat("1", i+1), LeafID: "l"}
		if err := st.AddProvenance(context.Background(), hash, "go", 1, p, "store"); err != nil {
			t.Fatal(err)
		}
	}
	_, info, _, err = svc.Get(context.Background(), hash, "go")
	if err != nil || len(info.Provenance) != 20 || info.Provenance[0].Source != "store" || info.Provenance[0].RecordedAt.IsZero() {
		t.Fatalf("got %d %+v %v", len(info.Provenance), info.Provenance, err)
	}
}
