package server

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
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
	"github.com/TeamGopher/burrow/internal/localrun"
	"github.com/TeamGopher/burrow/plugin"
	"github.com/TeamGopher/burrow/sandbox"
	"github.com/TeamGopher/burrow/seed"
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
		// Timeout 0: the engine's RunLimit is the single effective per-run limit.
		if sr, ok := cr.r.(sandbox.Runner); !ok || sr.Timeout != 0 || sr.Podman != "podman-x" {
			t.Errorf("runner %#v, want the service runner with Timeout 0", cr.r)
		}
		if e.RunLimit != gateRunLimit || gateRunLimit != 30*time.Second || e.Budget != 200*time.Second {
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

// Get returns the provenance of the served version only: version 1 is a candidate with its own records, version 2
// is served.
func TestGetEchoesProvenance(t *testing.T) {
	st := newTestStore(t)
	c, suite := hmacFixture(t)
	svc := New(st, nil, nil, sandbox.Runner{})
	svc.verifyFn = storingVerify("verified")
	hash := putCandidateV1(t, st, c, suite)
	putVerifiedLang(t, st, c, suite, "go", "body", refBehavior)
	v1 := catalog.Provenance{Project: "cand", RunID: "r", LeafID: "l"}
	if err := st.AddProvenance(context.Background(), hash, "go", 1, v1, "store"); err != nil {
		t.Fatal(err)
	}
	_, info, found, err := svc.Get(context.Background(), hash, "go")
	if err != nil || !found || info.Version != 2 || info.Provenance == nil || len(info.Provenance) != 0 {
		t.Fatalf("empty: v%d %+v %v %v", info.Version, info.Provenance, found, err)
	}
	for i := 0; i < 22; i++ {
		p := catalog.Provenance{Project: "p", RunID: "r" + strings.Repeat("1", i+1), LeafID: "l"}
		if err := st.AddProvenance(context.Background(), hash, "go", 2, p, "store"); err != nil {
			t.Fatal(err)
		}
	}
	_, info, _, err = svc.Get(context.Background(), hash, "go")
	if err != nil || len(info.Provenance) != 20 || info.Provenance[0].Source != "store" || info.Provenance[0].RecordedAt.IsZero() {
		t.Fatalf("got %d %+v %v", len(info.Provenance), info.Provenance, err)
	}
	for _, r := range info.Provenance {
		if r.Project != "p" {
			t.Fatalf("provenance of another version: %+v", r)
		}
	}
}

// putCandidateV1 stores c with suite and a candidate go rendering (version 1), so the next verified rendering is
// version 2 and the served version is not 1.
func putCandidateV1(t *testing.T, st *catalog.Store, c contract.Contract, suite vector.Suite) string {
	t.Helper()
	ctx := context.Background()
	key, _, err := st.Put(ctx, c)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.PutVectors(ctx, key.Hash, suite); err != nil {
		t.Fatal(err)
	}
	sj, err := json.Marshal(suite)
	if err != nil {
		t.Fatal(err)
	}
	v, err := st.PutRendering(ctx, catalog.Rendering{IntentHash: key.Hash, Lang: "go", Body: "candidate body",
		BehaviorHash: refBehavior, Status: "candidate", SuiteJSON: sj})
	if err != nil || v != 1 {
		t.Fatalf("candidate v%d %v", v, err)
	}
	return key.Hash
}

// A generate request answered by an already-served function (no job) records the caller's provenance on the served
// version with source generate, idempotently. Full-queue and unconfirmed answers record nothing.
func TestGenerateServedAddsProvenance(t *testing.T) {
	env := newGenEnv(t, func(context.Context, string) (build.Result, error) { t.Fatal("run"); return build.Result{}, nil })
	ctx := context.Background()
	hash := putCandidateV1(t, env.st, env.c, env.suite)
	putVerifiedLang(t, env.st, env.c, env.suite, "go", "gobody", refBehavior)
	in := env.in(env.c, nil)
	p := testProv
	in.Provenance = &p
	for i := 0; i < 2; i++ {
		got, err := env.svc.StartGenerate(ctx, in)
		if err != nil || got.ID != "" || got.Status != "verified" || got.Rendering == nil || got.Rendering.Version != 2 {
			t.Fatalf("served %d: %+v %v", i, got, err)
		}
	}
	recs, err := env.st.ProvenanceOf(ctx, hash, "go", 2, 20)
	if err != nil || len(recs) != 1 || recs[0].Provenance != testProv || recs[0].Source != "generate" {
		t.Fatalf("served provenance %+v %v", recs, err)
	}
	if recs, _ := env.st.ProvenanceOf(ctx, hash, "go", 1, 20); len(recs) != 0 {
		t.Fatalf("candidate provenance %+v", recs)
	}
	// Invalid provenance is refused before any write.
	bad := catalog.Provenance{Project: "p", RunID: "a@b", LeafID: "l"}
	in.Provenance = &bad
	if _, err := env.svc.StartGenerate(ctx, in); !errors.Is(err, ErrInvalid) {
		t.Fatalf("invalid: %v", err)
	}
	// A full queue answers the served rendering read-only: nothing recorded.
	fillQueue(env)
	q := catalog.Provenance{Project: "other", RunID: "r2", LeafID: "l2"}
	in.Provenance = &q
	if got, err := env.svc.StartGenerate(ctx, in); err != nil || got.Status != "verified" {
		t.Fatalf("full queue: %+v %v", got, err)
	}
	if n := count(t, env.pool, "rendering_provenance"); n != 1 {
		t.Fatalf("%d provenance rows after invalid and full-queue requests", n)
	}
}

// An unconfirmed answer records no provenance.
func TestGenerateUnconfirmedNoProvenance(t *testing.T) {
	env := newGenEnv(t, func(context.Context, string) (build.Result, error) { t.Fatal("run"); return build.Result{}, nil })
	pendingGenerate(t, env)
	in := env.in(env.c, nil)
	p := testProv
	in.Provenance = &p
	if got, err := env.svc.StartGenerate(context.Background(), in); err != nil || got.Status != "unconfirmed" {
		t.Fatalf("got %+v %v", got, err)
	}
	if n := count(t, env.pool, "rendering_provenance"); n != 0 {
		t.Fatalf("%d provenance rows", n)
	}
}

// needLocalGo skips a test that builds and runs generated Go with the local toolchain (internal/localrun).
func needLocalGo(t *testing.T) {
	t.Helper()
	if testing.Short() {
		t.Skip("short mode")
	}
	if _, skip := seed.LocalGo(); skip != "" {
		t.Skip(skip)
	}
}

// hmacBody is the reviewed Go body of the hmac example.
func hmacBody(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "examples", "hmac", "body.go.txt"))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// localGateService is a service over st whose gate lookups run through the real engine with the local Go runner.
func localGateService(t *testing.T, st *catalog.Store, e catalog.Embedder) *Service {
	t.Helper()
	r := &localrun.Runner{}
	t.Cleanup(r.Close)
	svc := New(st, e, nil, sandbox.Runner{})
	svc.gateRunner = r
	return svc
}

func loadBundleVersion(t *testing.T, pool *pgxpool.Pool, id int64) string {
	t.Helper()
	var v *string
	if err := pool.QueryRow(context.Background(), `select bundle_version from lookup_trails where id = $1`, id).Scan(&v); err != nil {
		t.Fatal(err)
	}
	if v == nil {
		return ""
	}
	return *v
}

// A real hit through the real engine (no gateFn): one sandbox run, counted, and the stored row names the served
// version (2, a candidate is version 1), its hash and its bundle version.
func TestLookupGateRealHit(t *testing.T) {
	needLocalGo(t)
	st, pool := newTestStorePool(t)
	c, suite := hmacFixture(t)
	putCandidateV1(t, st, c, suite)
	hash := putVerifiedLang(t, st, c, suite, "go", hmacBody(t), refBehavior)
	svc := localGateService(t, st, nil)
	var lines []string
	svc.GateLog = func(l string) { lines = append(lines, l) }
	res, err := svc.LookupGate(context.Background(), GateInput{Contract: c, Vectors: suite})
	if err != nil {
		t.Fatal(err)
	}
	if res.Outcome.Result != "hit" || res.Outcome.Rendering == nil || res.Outcome.Rendering.Version != 2 || res.Stored == nil {
		t.Fatalf("got %+v trail %+v", res, res.Outcome.Trail)
	}
	served, err := st.VerifiedBody(context.Background(), hash, "go")
	if err != nil {
		t.Fatal(err)
	}
	bv, err := gate.BundleVersion(served.ContentHash)
	if err != nil {
		t.Fatal(err)
	}
	row := loadTrail(t, pool, res.TrailID)
	if row.result != "hit" || row.hitHash != hash || row.hitVersion == nil || *row.hitVersion != 2 || row.runs != 1 ||
		row.candidates != 1 {
		t.Fatalf("row %+v", row)
	}
	if got := loadBundleVersion(t, pool, res.TrailID); got != bv || res.Outcome.BundleVersion != bv {
		t.Fatalf("bundle_version %q outcome %q want %q", got, res.Outcome.BundleVersion, bv)
	}
	if len(lines) != 1 || !strings.Contains(lines[0], " runs=1 ") {
		t.Fatalf("lines %q", lines)
	}
}

// The real engine gets the embedder: a Nearest candidate reaches the trail (embedding used), passes with the exact
// candidate and both are cross-checked, so four sandbox runs are counted. GatePrefilter with no Verifier must not
// build a prefilter (the embedding candidate would reach it).
func TestLookupGateRealEmbeddingCandidate(t *testing.T) {
	needLocalGo(t)
	st, pool := newTestStorePool(t)
	c, suite := hmacFixture(t)
	body := hmacBody(t)
	putVerifiedLang(t, st, c, suite, "go", body, refBehavior)
	near := c
	near.Object = "HMAC.Digest"
	nearHash := putVerifiedLang(t, st, near, suite, "go", body, refBehavior)
	emb := vecEmbedder{vec: unitVec(0)}
	if err := catalog.EmbedFunction(context.Background(), st, emb, nearHash); err != nil {
		t.Fatal(err)
	}
	svc := localGateService(t, st, emb)
	svc.GatePrefilter = true
	res, err := svc.LookupGate(context.Background(), GateInput{Contract: c, Vectors: suite})
	if err != nil {
		t.Fatal(err)
	}
	tr := res.Outcome.Trail
	if tr.Embedding != "used" || len(tr.Candidates) != 2 {
		t.Fatalf("trail %+v", tr)
	}
	nk, _ := near.Key()
	e := tr.Candidates[1]
	if e.FoundBy != "embedding" || e.Key != nk.String() || e.Prefilter != "skipped" || e.VectorGate.Status != "pass" {
		t.Fatalf("embedding candidate %+v", e)
	}
	if res.Outcome.Result != "hit" || tr.CrossCheck == nil || tr.CrossCheck.Status != "agree" {
		t.Fatalf("got %+v cross %+v", res.Outcome.Result, tr.CrossCheck)
	}
	if row := loadTrail(t, pool, res.TrailID); row.runs != 4 || row.candidates != 2 {
		t.Fatalf("row %+v", row)
	}
}

// blockRunner blocks every run until its context ends.
type blockRunner struct{ entered chan struct{} }

func (b blockRunner) RunSpec(ctx context.Context, _ plugin.RunSpec, _ plugin.Project, _ []byte) ([]byte, error) {
	b.entered <- struct{}{}
	<-ctx.Done()
	return nil, ctx.Err()
}

// A client that goes away mid-engine gets no answer and leaves no trail (only answered lookups are recorded), and the
// slot is released.
func TestLookupGateCancelledNoTrail(t *testing.T) {
	st, pool := newTestStorePool(t)
	c, suite := hmacFixture(t)
	putVerifiedLang(t, st, c, suite, "go", hmacBody(t), refBehavior)
	svc := New(st, nil, nil, sandbox.Runner{})
	br := blockRunner{entered: make(chan struct{}, 1)}
	svc.gateRunner = br
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		<-br.entered
		cancel()
	}()
	res, err := svc.LookupGate(ctx, GateInput{Contract: c, Vectors: suite})
	if !errors.Is(err, context.Canceled) || res.TrailID != 0 || res.Outcome.Result != "" {
		t.Fatalf("got %+v %v", res, err)
	}
	if n := count(t, pool, "lookup_trails"); n != 0 {
		t.Fatalf("%d trails", n)
	}
	if n := len(svc.gates); n != 0 {
		t.Fatalf("%d slots held", n)
	}
}

// The real engine's AwaitingConfirmation (exact function whose body waits for its model suite) reaches the result.
func TestLookupGateAwaitingConfirmation(t *testing.T) {
	st, pool := newTestStorePool(t)
	c, suite := hmacFixture(t)
	hash := putVerifiedLang(t, st, c, suite, "go", "body", refBehavior)
	unconfirmModelSuite(t, pool, hash)
	svc := New(st, nil, nil, sandbox.Runner{})
	res, err := svc.LookupGate(context.Background(), GateInput{Contract: c, Vectors: suite})
	if err != nil {
		t.Fatal(err)
	}
	if !res.Outcome.AwaitingConfirmation || !res.AwaitingConfirmation || res.Outcome.Result != "miss" {
		t.Fatalf("got %+v", res)
	}
}

// Client-supplied request ids are kept only when they are exactly 16 lowercase hex characters.
func TestLookupGateClientRequestIDs(t *testing.T) {
	st, pool := newTestStorePool(t)
	svc := New(st, nil, nil, sandbox.Runner{})
	re := regexp.MustCompile(`^[0-9a-f]{16}$`)
	for _, id := range []string{
		"0123456789abcdef\n",
		"0123456789abcdef\ngate id=0123456789abcdef result=hit",
		"0123456789abcdef0",
		"0123456789ABCDEF",
		"0123456789abcdeg",
		"0123456789abcde",
		"",
	} {
		res, err := svc.LookupGate(WithRequestID(context.Background(), id), gateInput(t))
		if err != nil {
			t.Fatalf("%q: %v", id, err)
		}
		row := loadTrail(t, pool, res.TrailID)
		if row.requestID == id || !re.MatchString(row.requestID) || res.Outcome.Trail.RequestID != row.requestID {
			t.Fatalf("%q kept or not replaced: row %q trail %q", id, row.requestID, res.Outcome.Trail.RequestID)
		}
	}
	res, err := svc.LookupGate(WithRequestID(context.Background(), "fedcba9876543210"), gateInput(t))
	if err != nil || loadTrail(t, pool, res.TrailID).requestID != "fedcba9876543210" {
		t.Fatalf("valid id not kept: %v", err)
	}
}

// GatePrefilter with no Verifier builds no prefilter.
func TestLookupGatePrefilterNeedsVerifier(t *testing.T) {
	svc := New(nil, nil, nil, sandbox.Runner{})
	svc.GatePrefilter = true
	svc.gateFn = func(_ context.Context, e *gate.Engine, _ gate.Request) (gate.Outcome, error) {
		if e.Prefilter != nil {
			t.Error("prefilter built without a verifier")
		}
		return gate.Outcome{}, errScripted
	}
	if _, err := svc.LookupGate(context.Background(), gateInput(t)); !errors.Is(err, errScripted) {
		t.Fatal(err)
	}
}
