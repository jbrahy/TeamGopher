package server

import (
	"context"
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
	"github.com/TeamGopher/burrow/plugin/langs"
	"github.com/TeamGopher/burrow/sandbox"
	"github.com/TeamGopher/burrow/vector"
	"github.com/TeamGopher/burrow/verify"
)

func hmacFixture(t *testing.T) (contract.Contract, vector.Suite) {
	t.Helper()
	dir := filepath.Join("..", "examples", "hmac")
	cb, err := os.ReadFile(filepath.Join(dir, "contract.json"))
	if err != nil {
		t.Fatal(err)
	}
	c, err := contract.Load(strings.NewReader(string(cb)))
	if err != nil {
		t.Fatal(err)
	}
	vb, err := os.ReadFile(filepath.Join(dir, "vectors.json"))
	if err != nil {
		t.Fatal(err)
	}
	s, err := vector.Load(strings.NewReader(string(vb)))
	if err != nil {
		t.Fatal(err)
	}
	return c, s
}

func otherContract(verb string) contract.Contract {
	return contract.Contract{
		Verb: verb, Object: "Text.Slug",
		Inputs:  []contract.Param{{Name: "s", Type: "string"}},
		Outputs: []string{"string"},
	}
}

// vecEmbedder returns one fixed vector or error for every text.
type vecEmbedder struct {
	vec []float32
	err error
}

func (e vecEmbedder) Model() string { return "fake-model" }
func (e vecEmbedder) Embed(context.Context, string, catalog.Role) ([]float32, error) {
	return e.vec, e.err
}

func unitVec(i int) []float32 {
	v := make([]float32, catalog.EmbeddingDim)
	v[i] = 1
	return v
}

type fakeVerifier struct {
	ok  bool
	err error
	fn  func(ctx context.Context) (bool, error)
	n   atomic.Int32
	cur atomic.Int32
	max atomic.Int32
}

func (f *fakeVerifier) Verify(ctx context.Context, _, _ contract.Contract) (bool, error) {
	f.n.Add(1)
	c := f.cur.Add(1)
	for m := f.max.Load(); c > m && !f.max.CompareAndSwap(m, c); m = f.max.Load() {
	}
	defer f.cur.Add(-1)
	if f.fn != nil {
		return f.fn(ctx)
	}
	return f.ok, f.err
}

// storedSuiteJSON returns the suite stored for hash as JSON, storing a
// one-vector placeholder first when there is none.
func storedSuiteJSON(t *testing.T, st *catalog.Store, hash string) []byte {
	t.Helper()
	ctx := context.Background()
	if _, err := st.Vectors(ctx, hash); errors.Is(err, catalog.ErrNotFound) {
		ph := vector.Suite{{Name: "placeholder", Category: "happy", Input: []json.RawMessage{json.RawMessage(`"x"`)}, Expect: vector.Expect{Output: []json.RawMessage{json.RawMessage(`true`)}}}}
		if err := st.PutVectors(ctx, hash, ph); err != nil {
			t.Fatal(err)
		}
	}
	suite, err := st.Vectors(ctx, hash)
	if err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(suite)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func putVerified(t *testing.T, st *catalog.Store, c contract.Contract, body string) string {
	t.Helper()
	key, _, err := st.Put(context.Background(), c)
	if err != nil {
		t.Fatal(err)
	}
	ver := time.Now().UTC()
	_, err = st.PutRendering(context.Background(), catalog.Rendering{
		IntentHash: key.Hash, Lang: "go", Body: body, BehaviorHash: strings.Repeat("a", 64),
		Status: "verified", VerifiedAt: &ver, SuiteJSON: storedSuiteJSON(t, st, key.Hash),
	})
	if err != nil {
		t.Fatal(err)
	}
	return key.Hash
}

func TestLookupExactWithRendering(t *testing.T) {
	st := newTestStore(t)
	c, _ := hmacFixture(t)
	putVerified(t, st, c, "func Run() {}")
	svc := New(st, nil, nil, sandbox.Runner{})
	res, err := svc.Lookup(context.Background(), c, "go")
	if err != nil {
		t.Fatal(err)
	}
	key, _ := c.Key()
	if res.Outcome != "exact" || res.Key != key.String() {
		t.Fatalf("got %q %q", res.Outcome, res.Key)
	}
	if res.Contract == nil || res.Contract.Object != c.Object {
		t.Fatalf("contract = %+v", res.Contract)
	}
	r := res.Rendering
	if r == nil || r.Lang != "go" || r.Version != 1 || r.Body != "func Run() {}" || r.ContentHash == "" || r.BehaviorHash == "" || r.VerifiedAt.IsZero() {
		t.Fatalf("rendering = %+v", r)
	}
	if res.Considered != nil {
		t.Fatalf("considered = %v", res.Considered)
	}
}

func TestLookupExactWithoutRendering(t *testing.T) {
	st := newTestStore(t)
	c, _ := hmacFixture(t)
	if _, _, err := st.Put(context.Background(), c); err != nil {
		t.Fatal(err)
	}
	svc := New(st, nil, nil, sandbox.Runner{})
	res, err := svc.Lookup(context.Background(), c, "go")
	if err != nil {
		t.Fatal(err)
	}
	if res.Outcome != "exact" || res.Rendering != nil || res.Contract == nil {
		t.Fatalf("got %+v", res)
	}
}

func embedStored(t *testing.T, st *catalog.Store, hash string, i int) {
	t.Helper()
	if err := st.SetEmbedding(context.Background(), hash, unitVec(i), "fake-model"); err != nil {
		t.Fatal(err)
	}
}

func TestLookupSimilar(t *testing.T) {
	st := newTestStore(t)
	stored := otherContract("Slugify")
	h := putVerified(t, st, stored, "body")
	embedStored(t, st, h, 3)
	want := otherContract("Slug")
	svc := New(st, vecEmbedder{vec: unitVec(3)}, &fakeVerifier{ok: true}, sandbox.Runner{})
	res, err := svc.Lookup(context.Background(), want, "go")
	if err != nil {
		t.Fatal(err)
	}
	k, _ := stored.Key()
	if res.Outcome != "similar" || res.Key != k.String() || res.Contract == nil || res.Rendering == nil {
		t.Fatalf("got %+v", res)
	}
	if res.Considered != nil {
		t.Fatalf("considered = %v", res.Considered)
	}
}

func TestLookupNoneListsConsidered(t *testing.T) {
	st := newTestStore(t)
	var keys []string
	for i, v := range []string{"Slugify", "Slugged"} {
		c := otherContract(v)
		h := putVerified(t, st, c, "body")
		embedStored(t, st, h, i)
		k, _ := c.Key()
		keys = append(keys, k.String())
	}
	svc := New(st, vecEmbedder{vec: unitVec(0)}, &fakeVerifier{ok: false}, sandbox.Runner{})
	res, err := svc.Lookup(context.Background(), otherContract("Slug"), "go")
	if err != nil {
		t.Fatal(err)
	}
	if res.Outcome != "none" || res.Key != "" || res.Contract != nil || res.Rendering != nil {
		t.Fatalf("got %+v", res)
	}
	if len(res.Considered) != 2 || res.Considered[0] != keys[0] || res.Considered[1] != keys[1] {
		t.Fatalf("considered = %v want %v", res.Considered, keys)
	}
}

func TestLookupNoneEmptyConsideredNotNil(t *testing.T) {
	st := newTestStore(t)
	svc := New(st, vecEmbedder{vec: unitVec(0)}, &fakeVerifier{}, sandbox.Runner{})
	res, err := svc.Lookup(context.Background(), otherContract("Slug"), "go")
	if err != nil {
		t.Fatal(err)
	}
	if res.Outcome != "none" || res.Considered == nil || len(res.Considered) != 0 {
		t.Fatalf("got %+v", res)
	}
}

func TestLookupErrorsPropagate(t *testing.T) {
	st := newTestStore(t)
	h := putVerified(t, st, otherContract("Slugify"), "body")
	embedStored(t, st, h, 1)
	want := otherContract("Slug")

	verr := errors.New("verifier down")
	svc := New(st, vecEmbedder{vec: unitVec(1)}, &fakeVerifier{err: verr}, sandbox.Runner{})
	if _, err := svc.Lookup(context.Background(), want, "go"); !errors.Is(err, verr) {
		t.Fatalf("verifier err = %v", err)
	}
	svc = New(st, vecEmbedder{err: catalog.ErrEmbedder}, &fakeVerifier{}, sandbox.Runner{})
	if _, err := svc.Lookup(context.Background(), want, "go"); !errors.Is(err, catalog.ErrEmbedder) {
		t.Fatalf("embedder err = %v", err)
	}
}

func TestLookupSerializesVerifier(t *testing.T) {
	st := newTestStore(t)
	h := putVerified(t, st, otherContract("Slugify"), "body")
	embedStored(t, st, h, 1)
	proceed := make(chan struct{})
	var once sync.Once
	v := &fakeVerifier{fn: func(context.Context) (bool, error) {
		select {
		case <-proceed:
		case <-time.After(3 * time.Second):
		}
		return false, nil
	}}
	svc := New(st, vecEmbedder{vec: unitVec(1)}, v, sandbox.Runner{})
	svc.waiting = func() { once.Do(func() { close(proceed) }) }
	errs := make(chan error, 2)
	for i := 0; i < 2; i++ {
		go func() {
			_, err := svc.Lookup(context.Background(), otherContract("Slug"), "go")
			errs <- err
		}()
	}
	for i := 0; i < 2; i++ {
		select {
		case err := <-errs:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(20 * time.Second):
			t.Fatal("lookups did not finish")
		}
	}
	if v.n.Load() != 2 {
		t.Fatalf("verify calls = %d", v.n.Load())
	}
	if m := v.max.Load(); m != 1 {
		t.Fatalf("max concurrent verifier calls = %d, want 1", m)
	}
}

func TestLookupCancelledWhileWaitingForVerifier(t *testing.T) {
	st := newTestStore(t)
	h := putVerified(t, st, otherContract("Slugify"), "body")
	embedStored(t, st, h, 1)
	release := make(chan struct{})
	holding := make(chan struct{}, 1)
	v := &fakeVerifier{fn: func(context.Context) (bool, error) {
		holding <- struct{}{}
		<-release
		return false, nil
	}}
	svc := New(st, vecEmbedder{vec: unitVec(1)}, v, sandbox.Runner{})
	waiting := make(chan struct{}, 1)
	svc.waiting = func() { waiting <- struct{}{} }
	first := make(chan error, 1)
	go func() {
		_, err := svc.Lookup(context.Background(), otherContract("Slug"), "go")
		first <- err
	}()
	select {
	case <-holding:
	case <-time.After(20 * time.Second):
		t.Fatal("first lookup never reached the verifier")
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	second := make(chan error, 1)
	go func() {
		_, err := svc.Lookup(ctx, otherContract("Slug"), "go")
		second <- err
	}()
	select {
	case <-waiting:
	case <-time.After(20 * time.Second):
		close(release)
		t.Fatal("second lookup never waited for the slot")
	}
	start := time.Now()
	cancel()
	select {
	case err := <-second:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v", err)
		}
		if d := time.Since(start); d > time.Second {
			t.Fatalf("took %v", d)
		}
	case <-time.After(5 * time.Second):
		close(release)
		t.Fatal("cancelled lookup did not return")
	}
	if n := v.n.Load(); n != 1 {
		t.Fatalf("verifier calls = %d, want 1", n)
	}
	close(release)
	select {
	case err := <-first:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("first lookup did not finish")
	}
}

func TestSerialVerifierCancelledNeverVerifies(t *testing.T) {
	v := &fakeVerifier{ok: true}
	svc := New(nil, nil, v, sandbox.Runner{})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := serialVerifier{svc}.Verify(ctx, contract.Contract{}, contract.Contract{})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
	if v.n.Load() != 0 {
		t.Fatal("verifier ran for a cancelled context")
	}
}

func stubVerify(out verify.Outcome, err error) func(context.Context, *catalog.Store, sandbox.Runner, plugin.Language, string, []byte, verify.Options) (verify.Outcome, error) {
	return func(context.Context, *catalog.Store, sandbox.Runner, plugin.Language, string, []byte, verify.Options) (verify.Outcome, error) {
		return out, err
	}
}

func TestStoreGoodBody(t *testing.T) {
	st := newTestStore(t)
	c, suite := hmacFixture(t)
	svc := New(st, vecEmbedder{vec: unitVec(2)}, nil, sandbox.Runner{})
	svc.verifyFn = stubVerify(verify.Outcome{Version: 1, Status: "verified", BehaviorHash: strings.Repeat("ab", 32)}, nil)
	res, err := svc.Store(context.Background(), StoreInput{Contract: c, Vectors: suite, Body: []byte("body"), Lang: "go"})
	if err != nil {
		t.Fatal(err)
	}
	k, _ := c.Key()
	if res.Key != k.String() || !res.Created || res.Status != "verified" || res.Version != 1 ||
		res.Behavior != strings.Repeat("ab", 6) || !res.Embedded || res.EmbedError != "" || res.Failures != nil {
		t.Fatalf("got %+v", res)
	}
	if _, err := st.Vectors(context.Background(), k.Hash); err != nil {
		t.Fatal(err)
	}
	need, err := st.NeedsEmbedding(context.Background(), "fake-model")
	if err != nil || len(need) != 0 {
		t.Fatalf("needs embedding %v %v", need, err)
	}
	// second store: same suite is a no-op, not created
	res, err = svc.Store(context.Background(), StoreInput{Contract: c, Vectors: suite, Body: []byte("body"), Lang: "go"})
	if err != nil || res.Created {
		t.Fatalf("second store %+v %v", res, err)
	}
}

func TestStoreBadBodyCandidate(t *testing.T) {
	st := newTestStore(t)
	c, suite := hmacFixture(t)
	var items []verify.VectorFailure
	for i := 0; i < 15; i++ {
		items = append(items, verify.VectorFailure{Name: fmt.Sprintf("v%d", i), Expected: strings.Repeat("e", 500), Actual: strings.Repeat("a", 300)})
	}
	svc := New(st, nil, nil, sandbox.Runner{})
	svc.verifyFn = stubVerify(verify.Outcome{Version: 2, Status: "candidate", Failing: items}, &verify.Failures{Items: items})
	res, err := svc.Store(context.Background(), StoreInput{Contract: c, Vectors: suite, Body: []byte("body"), Lang: "go"})
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	if res.Status != "candidate" || res.Version != 2 || res.Embedded || res.EmbedError != "" {
		t.Fatalf("got %+v", res)
	}
	if len(res.Failures) != 10 {
		t.Fatalf("failures = %d", len(res.Failures))
	}
	f := res.Failures[0]
	if f.Vector != "v0" || len(f.Expected) > 200 || len(f.Actual) > 200 || f.Expected == "" {
		t.Fatalf("failure = %+v", f)
	}
}

func TestStoreDifferentVectors(t *testing.T) {
	st := newTestStore(t)
	c, suite := hmacFixture(t)
	svc := New(st, nil, nil, sandbox.Runner{})
	calls := 0
	svc.verifyFn = func(context.Context, *catalog.Store, sandbox.Runner, plugin.Language, string, []byte, verify.Options) (verify.Outcome, error) {
		calls++
		return verify.Outcome{Version: 1, Status: "verified", BehaviorHash: strings.Repeat("c", 64)}, nil
	}
	if _, err := svc.Store(context.Background(), StoreInput{Contract: c, Vectors: suite, Body: []byte("body"), Lang: "go"}); err != nil {
		t.Fatal(err)
	}
	other := append(vector.Suite(nil), suite[:len(suite)-1]...)
	_, err := svc.Store(context.Background(), StoreInput{Contract: c, Vectors: other, Body: []byte("body2"), Lang: "go"})
	if !errors.Is(err, catalog.ErrVectorsExist) {
		t.Fatalf("err = %v", err)
	}
	if calls != 1 {
		t.Fatalf("verify calls = %d", calls)
	}
}

func TestStoreRejectsBeforeDB(t *testing.T) {
	// a nil store would panic if touched
	svc := New(nil, nil, nil, sandbox.Runner{})
	svc.verifyFn = func(context.Context, *catalog.Store, sandbox.Runner, plugin.Language, string, []byte, verify.Options) (verify.Outcome, error) {
		t.Fatal("verify reached")
		return verify.Outcome{}, nil
	}
	c, suite := hmacFixture(t)
	big := make(vector.Suite, 1001)
	for i := range big {
		big[i] = suite[0]
	}
	cases := []struct {
		name  string
		c     contract.Contract
		suite vector.Suite
		body  []byte
		want  string
	}{
		{"empty suite", c, nil, []byte("b"), "at least one vector"},
		{"invalid contract", contract.Contract{}, suite, []byte("b"), "verb must not be empty"},
		{"empty body", c, suite, nil, "body must not be empty"},
		{"oversize body", c, suite, make([]byte, catalog.MaxBodyBytes), fmt.Sprintf("body must be under %d bytes", catalog.MaxBodyBytes)},
		{"too many vectors", c, big, []byte("b"), "vectors must not exceed 1000 entries"},
	}
	for _, tc := range cases {
		_, err := svc.Store(context.Background(), StoreInput{Contract: tc.c, Vectors: tc.suite, Body: tc.body, Lang: "go"})
		if !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v", tc.name, err)
		}
		if errors.Is(err, ErrBusy) {
			t.Errorf("%s: err is ErrBusy", tc.name)
		}
	}
}

func TestStoreEmbedderDown(t *testing.T) {
	st := newTestStore(t)
	c, suite := hmacFixture(t)
	for _, tc := range []struct {
		err  error
		want string
	}{
		{errors.New("boom SECRET"), "embedder error"},
		{context.DeadlineExceeded, "embedder timeout"},
	} {
		svc := New(st, vecEmbedder{err: tc.err}, nil, sandbox.Runner{})
		svc.verifyFn = stubVerify(verify.Outcome{Version: 1, Status: "verified", BehaviorHash: strings.Repeat("d", 64)}, nil)
		res, err := svc.Store(context.Background(), StoreInput{Contract: c, Vectors: suite, Body: []byte("body"), Lang: "go"})
		if err != nil {
			t.Fatal(err)
		}
		if res.Status != "verified" || res.Embedded || res.EmbedError != tc.want {
			t.Fatalf("got %+v want class %q", res, tc.want)
		}
	}
}

func TestStoreVerifyErrorReturned(t *testing.T) {
	st := newTestStore(t)
	c, suite := hmacFixture(t)
	boom := errors.New("compile failed")
	svc := New(st, nil, nil, sandbox.Runner{})
	svc.verifyFn = stubVerify(verify.Outcome{}, boom)
	_, err := svc.Store(context.Background(), StoreInput{Contract: c, Vectors: suite, Body: []byte("body"), Lang: "go"})
	if !errors.Is(err, boom) || errors.Is(err, ErrInvalid) || errors.Is(err, ErrBusy) {
		t.Fatalf("err = %v", err)
	}
}

// assertSlotsFree proves no store slot is held: maxStores concurrent stores
// all enter verifyFn, one more gets ErrBusy at once, then all finish.
func assertSlotsFree(t *testing.T, svc *Service, c contract.Contract, suite vector.Suite) {
	t.Helper()
	saved := svc.verifyFn
	defer func() { svc.verifyFn = saved }()
	block := make(chan struct{})
	entered := make(chan struct{}, maxStores)
	svc.verifyFn = func(context.Context, *catalog.Store, sandbox.Runner, plugin.Language, string, []byte, verify.Options) (verify.Outcome, error) {
		entered <- struct{}{}
		<-block
		return verify.Outcome{Version: 1, Status: "verified", BehaviorHash: strings.Repeat("f", 64)}, nil
	}
	errs := make(chan error, maxStores)
	for i := 0; i < maxStores; i++ {
		go func() {
			_, err := svc.Store(context.Background(), StoreInput{Contract: c, Vectors: suite, Body: []byte("body"), Lang: "go"})
			errs <- err
		}()
	}
	for i := 0; i < maxStores; i++ {
		select {
		case <-entered:
		case err := <-errs:
			close(block)
			t.Fatalf("store %d ended before verify: %v", i, err)
		case <-time.After(20 * time.Second):
			close(block)
			t.Fatalf("only %d of %d stores entered verify", i, maxStores)
		}
	}
	start := time.Now()
	_, err := svc.Store(context.Background(), StoreInput{Contract: c, Vectors: suite, Body: []byte("body"), Lang: "go"})
	if !errors.Is(err, ErrBusy) || errors.Is(err, ErrInvalid) {
		close(block)
		t.Fatalf("extra store err = %v", err)
	}
	if time.Since(start) > time.Second {
		close(block)
		t.Fatal("ErrBusy was not immediate")
	}
	close(block)
	for i := 0; i < maxStores; i++ {
		select {
		case err := <-errs:
			if err != nil {
				t.Fatalf("blocked store: %v", err)
			}
		case <-time.After(20 * time.Second):
			t.Fatal("blocked stores did not finish")
		}
	}
}

func TestStoreBusy(t *testing.T) {
	st := newTestStore(t)
	c, suite := hmacFixture(t)
	assertSlotsFree(t, New(st, nil, nil, sandbox.Runner{}), c, suite)
}

func TestStoreReleasesSlotOnEveryPath(t *testing.T) {
	st := newTestStore(t)
	c, suite := hmacFixture(t)
	ok := verify.Outcome{Version: 1, Status: "verified", BehaviorHash: strings.Repeat("e", 64)}
	items := []verify.VectorFailure{{Name: "v", Expected: "x", Actual: "y"}}
	other := append(vector.Suite(nil), suite[:len(suite)-1]...)
	cases := []struct {
		name  string
		suite vector.Suite
		fn    func(context.Context, *catalog.Store, sandbox.Runner, plugin.Language, string, []byte, verify.Options) (verify.Outcome, error)
		check func(error) bool
	}{
		{"validation error", nil, stubVerify(ok, nil), func(e error) bool { return errors.Is(e, ErrInvalid) }},
		{"vectors differ", other, stubVerify(ok, nil), func(e error) bool { return errors.Is(e, catalog.ErrVectorsExist) }},
		{"verify error", suite, stubVerify(verify.Outcome{}, errors.New("compile failed")), func(e error) bool { return e != nil }},
		{"candidate", suite, stubVerify(verify.Outcome{Version: 2, Status: "candidate", Failing: items}, &verify.Failures{Items: items}), func(e error) bool { return e == nil }},
		{"success", suite, stubVerify(ok, nil), func(e error) bool { return e == nil }},
	}
	svc := New(st, nil, nil, sandbox.Runner{})
	svc.verifyFn = stubVerify(ok, nil)
	if _, err := svc.Store(context.Background(), StoreInput{Contract: c, Vectors: suite, Body: []byte("body"), Lang: "go"}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range cases {
		svc.verifyFn = tc.fn
		_, err := svc.Store(context.Background(), StoreInput{Contract: c, Vectors: tc.suite, Body: []byte("body"), Lang: "go"})
		if !tc.check(err) {
			t.Fatalf("%s: err = %v", tc.name, err)
		}
		assertSlotsFree(t, svc, c, suite)
	}
}

func TestStoreForbiddenImportIsInvalid(t *testing.T) {
	st := newTestStore(t)
	c, suite := hmacFixture(t)
	svc := New(st, nil, nil, sandbox.Runner{})
	body := "package main\nimport \"os\"\nfunc Run(in In) (Out, error) { _ = os.Args; return Out{}, nil }"
	_, err := svc.Store(context.Background(), StoreInput{Contract: c, Vectors: suite, Body: []byte(body), Lang: "go"})
	if !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "import not allowed: os") {
		t.Fatalf("got %v", err)
	}
}

func TestStoreContractProblemLabelled(t *testing.T) {
	st := newTestStore(t)
	c, suite := hmacFixture(t)
	c.Effects = []string{"fs"}
	svc := New(st, nil, nil, sandbox.Runner{})
	_, err := svc.Store(context.Background(), StoreInput{Contract: c, Vectors: suite, Body: []byte("package main\nfunc Run(in In) (Out, error) { return Out{}, nil }"), Lang: "go"})
	if !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "invalid request: contract: generate project: effects not supported") || strings.Contains(err.Error(), "body:") {
		t.Fatalf("got %v", err)
	}
}

func TestLookupCacheSitsOutsideSerialSlot(t *testing.T) {
	st := newTestStore(t)
	stored := otherContract("Slugify")
	h := putVerified(t, st, stored, "body")
	embedStored(t, st, h, 3)
	fv := &fakeVerifier{ok: true}
	svc := New(st, vecEmbedder{vec: unitVec(3)}, fv, sandbox.Runner{})
	svc.CacheName = "fake-model/p2"
	want := otherContract("Slug")

	if res, err := svc.Lookup(context.Background(), want, "go"); err != nil || res.Outcome != "similar" {
		t.Fatalf("first lookup: %+v, %v", res, err)
	}
	svc.verifier <- struct{}{}
	defer func() { <-svc.verifier }()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		res, err := svc.Lookup(ctx, want, "go")
		if err == nil && res.Outcome != "similar" {
			err = errors.New("outcome " + res.Outcome)
		}
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("cache hit waited for the verifier slot")
	}
	if n := fv.n.Load(); n != 1 {
		t.Fatalf("verifier calls = %d, want 1", n)
	}
}

func TestLookupBadCacheNameIsError(t *testing.T) {
	st := newTestStore(t)
	h := putVerified(t, st, otherContract("Slugify"), "body")
	embedStored(t, st, h, 3)
	svc := New(st, vecEmbedder{vec: unitVec(3)}, &fakeVerifier{ok: true}, sandbox.Runner{})
	svc.CacheName = "Bad Name"
	if _, err := svc.Lookup(context.Background(), otherContract("Slug"), "go"); err == nil {
		t.Fatal("bad cache name accepted")
	}
}

type preFailVerifier struct{ fakeVerifier }

func (*preFailVerifier) PreCheck(contract.Contract, contract.Contract) (bool, error) {
	return false, nil
}

func TestLookupPreCheckFailsOutsideSerialSlot(t *testing.T) {
	st := newTestStore(t)
	h := putVerified(t, st, otherContract("Slugify"), "body")
	embedStored(t, st, h, 3)
	pv := &preFailVerifier{fakeVerifier{ok: true}}
	svc := New(st, vecEmbedder{vec: unitVec(3)}, pv, sandbox.Runner{})
	svc.CacheName = "fake-model/p2"
	svc.verifier <- struct{}{}
	defer func() { <-svc.verifier }()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	res, err := svc.Lookup(ctx, otherContract("Slug"), "go")
	if err != nil || res.Outcome != "none" || pv.n.Load() != 0 {
		t.Fatalf("%+v %v calls %d", res, err, pv.n.Load())
	}
}

// recordingVerify returns a verifyFn that stores body as a rendering with the
// given status, as the real verify does, and counts its calls.
func recordingVerify(n *atomic.Int32, status string) func(context.Context, *catalog.Store, sandbox.Runner, plugin.Language, string, []byte, verify.Options) (verify.Outcome, error) {
	return func(ctx context.Context, st *catalog.Store, _ sandbox.Runner, lang plugin.Language, hash string, body []byte, _ verify.Options) (verify.Outcome, error) {
		n.Add(1)
		beh := strings.Repeat("ab", 32)
		r := catalog.Rendering{IntentHash: hash, Lang: lang.Name(), Body: string(body), BehaviorHash: beh, Status: status}
		if status == "verified" {
			now := time.Now()
			r.VerifiedAt = &now
			suite, err := st.Vectors(ctx, hash)
			if err != nil {
				return verify.Outcome{}, err
			}
			if r.SuiteJSON, err = json.Marshal(suite); err != nil {
				return verify.Outcome{}, err
			}
		}
		v, err := st.PutRendering(ctx, r)
		if err != nil {
			return verify.Outcome{}, err
		}
		if status == "candidate" {
			items := []verify.VectorFailure{{Name: "v", Expected: "e", Actual: "a"}}
			return verify.Outcome{Version: v, Status: status, Failing: items}, &verify.Failures{Items: items}
		}
		return verify.Outcome{Version: v, Status: status, BehaviorHash: beh}, nil
	}
}

func TestStoreIdenticalBodyIsReused(t *testing.T) {
	st := newTestStore(t)
	c, suite := hmacFixture(t)
	svc := New(st, vecEmbedder{vec: unitVec(2)}, nil, sandbox.Runner{})
	var calls atomic.Int32
	svc.verifyFn = recordingVerify(&calls, "verified")
	ctx := context.Background()
	first, err := svc.Store(ctx, StoreInput{Contract: c, Vectors: suite, Body: []byte("body"), Lang: "go"})
	if err != nil || first.Reused || calls.Load() != 1 {
		t.Fatalf("first %+v %v calls %d", first, err, calls.Load())
	}
	second, err := svc.Store(ctx, StoreInput{Contract: c, Vectors: suite, Body: []byte("body"), Lang: "go"})
	if err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 1 {
		t.Fatalf("verify calls = %d, want 1", calls.Load())
	}
	if !second.Reused || second.Created || second.Status != "verified" || second.Version != first.Version ||
		second.Behavior != first.Behavior || second.Key != first.Key || !second.Embedded || second.EmbedError != "" {
		t.Fatalf("second %+v, first %+v", second, first)
	}
	if !first.Served || !second.Served {
		t.Fatalf("first body must be served: %+v %+v", first, second)
	}
	// a changed body runs verify and gets a new version
	third, err := svc.Store(ctx, StoreInput{Contract: c, Vectors: suite, Body: []byte("body2"), Lang: "go"})
	if err != nil || third.Reused || calls.Load() != 2 || third.Version != first.Version+1 {
		t.Fatalf("third %+v %v calls %d", third, err, calls.Load())
	}
}

func TestStoreSecondPassingBodyIsVerifiedButNotServed(t *testing.T) {
	st := newTestStore(t)
	c, suite := hmacFixture(t)
	svc := New(st, vecEmbedder{vec: unitVec(2)}, nil, sandbox.Runner{})
	var calls atomic.Int32
	svc.verifyFn = recordingVerify(&calls, "verified")
	ctx := context.Background()
	first, err := svc.Store(ctx, StoreInput{Contract: c, Vectors: suite, Body: []byte("body"), Lang: "go"})
	if err != nil || first.Version != 1 || !first.Served || first.Reused {
		t.Fatalf("first %+v %v", first, err)
	}
	second, err := svc.Store(ctx, StoreInput{Contract: c, Vectors: suite, Body: []byte("body2"), Lang: "go"})
	if err != nil || second.Status != "verified" || second.Version != 2 || second.Served || second.Reused {
		t.Fatalf("second %+v %v", second, err)
	}
	// lookups still return the first body
	res, err := svc.Lookup(ctx, c, "go")
	if err != nil || res.Rendering == nil || res.Rendering.Version != 1 || res.Rendering.Body != "body" {
		t.Fatalf("lookup %+v %v", res.Rendering, err)
	}
	k, info, found, err := svc.Get(ctx, first.Key, "go")
	if err != nil || !found || k != first.Key || info.Version != 1 || info.Body != "body" {
		t.Fatalf("get %+v %v", info, err)
	}
	// a repeat of either body is reused, with the right served flag and no verify
	for _, tc := range []struct {
		body    string
		version int
		served  bool
	}{{"body2", 2, false}, {"body", 1, true}} {
		r, err := svc.Store(ctx, StoreInput{Contract: c, Vectors: suite, Body: []byte(tc.body), Lang: "go"})
		if err != nil || !r.Reused || r.Version != tc.version || r.Served != tc.served || r.Behavior == "" || calls.Load() != 2 {
			t.Fatalf("%s: %+v %v calls %d", tc.body, r, err, calls.Load())
		}
	}
}

func TestStoreCandidateOnlyFunctionIsNotEmbedded(t *testing.T) {
	st := newTestStore(t)
	c, suite := hmacFixture(t)
	svc := New(st, vecEmbedder{vec: unitVec(2)}, nil, sandbox.Runner{})
	var calls atomic.Int32
	svc.verifyFn = recordingVerify(&calls, "candidate")
	ctx := context.Background()
	res, err := svc.Store(ctx, StoreInput{Contract: c, Vectors: suite, Body: []byte("bad"), Lang: "go"})
	if err != nil || res.Status != "candidate" || res.Embedded || res.EmbedError != "" || res.Served {
		t.Fatalf("res %+v %v", res, err)
	}
	k, _ := c.Key()
	if has, _ := st.HasEmbedding(ctx, k.Hash, "fake-model"); has {
		t.Fatal("candidate-only function was embedded")
	}
	// once a body passes the function is embedded
	svc.verifyFn = recordingVerify(&calls, "verified")
	res, err = svc.Store(ctx, StoreInput{Contract: c, Vectors: suite, Body: []byte("good"), Lang: "go"})
	if err != nil || !res.Embedded || !res.Served {
		t.Fatalf("res %+v %v", res, err)
	}
	if has, _ := st.HasEmbedding(ctx, k.Hash, "fake-model"); !has {
		t.Fatal("verified function not embedded")
	}
}

func TestStoreCandidateOfVerifiedFunctionEmbeds(t *testing.T) {
	st := newTestStore(t)
	c, suite := hmacFixture(t)
	svc := New(st, nil, nil, sandbox.Runner{})
	var calls atomic.Int32
	svc.verifyFn = recordingVerify(&calls, "verified")
	ctx := context.Background()
	if _, err := svc.Store(ctx, StoreInput{Contract: c, Vectors: suite, Body: []byte("good"), Lang: "go"}); err != nil {
		t.Fatal(err)
	}
	svc.Embed = vecEmbedder{vec: unitVec(2)}
	svc.verifyFn = recordingVerify(&calls, "candidate")
	res, err := svc.Store(ctx, StoreInput{Contract: c, Vectors: suite, Body: []byte("bad"), Lang: "go"})
	if err != nil || res.Status != "candidate" || !res.Embedded {
		t.Fatalf("res %+v %v", res, err)
	}
}

func TestStoreReuseEmbedsFunctionWithoutEmbedding(t *testing.T) {
	st := newTestStore(t)
	c, suite := hmacFixture(t)
	svc := New(st, nil, nil, sandbox.Runner{})
	var calls atomic.Int32
	svc.verifyFn = recordingVerify(&calls, "verified")
	ctx := context.Background()
	if _, err := svc.Store(ctx, StoreInput{Contract: c, Vectors: suite, Body: []byte("body"), Lang: "go"}); err != nil {
		t.Fatal(err)
	}
	if need, _ := st.NeedsEmbedding(ctx, "fake-model"); len(need) != 1 {
		t.Fatalf("needs embedding = %v", need)
	}
	svc.Embed = vecEmbedder{vec: unitVec(2)}
	res, err := svc.Store(ctx, StoreInput{Contract: c, Vectors: suite, Body: []byte("body"), Lang: "go"})
	if err != nil || !res.Reused || !res.Embedded || calls.Load() != 1 {
		t.Fatalf("res %+v %v calls %d", res, err, calls.Load())
	}
	if need, _ := st.NeedsEmbedding(ctx, "fake-model"); len(need) != 0 {
		t.Fatalf("still needs embedding: %v", need)
	}
	// already embedded: the embedder is not called again
	svc.Embed = vecEmbedder{err: errors.New("must not be called")}
	res, err = svc.Store(ctx, StoreInput{Contract: c, Vectors: suite, Body: []byte("body"), Lang: "go"})
	if err != nil || !res.Reused || !res.Embedded || res.EmbedError != "" {
		t.Fatalf("res %+v %v", res, err)
	}
}

func TestStoreCandidateBodyNeverReused(t *testing.T) {
	st := newTestStore(t)
	c, suite := hmacFixture(t)
	svc := New(st, nil, nil, sandbox.Runner{})
	var calls atomic.Int32
	svc.verifyFn = recordingVerify(&calls, "candidate")
	ctx := context.Background()
	for i := 1; i <= 2; i++ {
		res, err := svc.Store(ctx, StoreInput{Contract: c, Vectors: suite, Body: []byte("bad"), Lang: "go"})
		if err != nil || res.Reused || res.Status != "candidate" || res.Version != i || int(calls.Load()) != i {
			t.Fatalf("store %d: %+v %v calls %d", i, res, err, calls.Load())
		}
	}
	// the same body, now passing, is verified rather than reused
	svc.verifyFn = recordingVerify(&calls, "verified")
	res, err := svc.Store(ctx, StoreInput{Contract: c, Vectors: suite, Body: []byte("bad"), Lang: "go"})
	if err != nil || res.Reused || res.Status != "verified" || res.Version != 3 || calls.Load() != 3 {
		t.Fatalf("res %+v %v calls %d", res, err, calls.Load())
	}
}

func TestStoreConcurrentIdenticalStores(t *testing.T) {
	st := newTestStore(t)
	c, suite := hmacFixture(t)
	svc := New(st, nil, nil, sandbox.Runner{})
	var calls atomic.Int32
	svc.verifyFn = recordingVerify(&calls, "verified")
	var wg sync.WaitGroup
	errs := make([]error, 3)
	res := make([]StoreResult, 3)
	for i := range errs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res[i], errs[i] = svc.Store(context.Background(), StoreInput{Contract: c, Vectors: suite, Body: []byte("body"), Lang: "go"})
		}()
	}
	wg.Wait()
	for i := range errs {
		if errs[i] != nil || res[i].Status != "verified" {
			t.Fatalf("store %d: %+v %v", i, res[i], errs[i])
		}
	}
	if _, err := svc.Store(context.Background(), StoreInput{Contract: c, Vectors: suite, Body: []byte("body"), Lang: "go"}); err != nil {
		t.Fatal(err)
	}
}

func TestResolveErrorMapping(t *testing.T) {
	err := mapResolveError(fmt.Errorf("resolve key: %w", catalog.ErrAmbiguousKey))
	if !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "ambiguous key") {
		t.Fatalf("ambiguous: %v", err)
	}
	if err := mapResolveError(errors.New("ambiguous key")); errors.Is(err, ErrInvalid) {
		t.Fatalf("a bare error with the same text must not map: %v", err)
	}
	nf := fmt.Errorf("resolve key: %w", catalog.ErrNotFound)
	if got := mapResolveError(nf); got != nf {
		t.Fatalf("other errors pass through: %v", got)
	}
}

func TestServiceVectors(t *testing.T) {
	st := newTestStore(t)
	c, suite := hmacFixture(t)
	ctx := context.Background()
	key, _, err := st.Put(ctx, c)
	if err != nil {
		t.Fatal(err)
	}
	svc := New(st, nil, nil, sandbox.Runner{})
	if _, _, err := svc.Vectors(ctx, key.String()); !errors.Is(err, catalog.ErrNotFound) {
		t.Fatalf("no suite stored: err = %v", err)
	}
	if err := st.PutVectors(ctx, key.Hash, suite); err != nil {
		t.Fatal(err)
	}
	for _, ref := range []string{key.String(), key.Hash} {
		k, got, err := svc.Vectors(ctx, ref)
		if err != nil || k != key.String() || len(got) != len(suite) || got[0].Name != suite[0].Name {
			t.Fatalf("%s: %q %d %v", ref, k, len(got), err)
		}
	}
	if _, _, err := svc.Vectors(ctx, "bad"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("bad ref: %v", err)
	}
	if _, _, err := svc.Vectors(ctx, "nope@aaaaaaaaaaaa"); !errors.Is(err, catalog.ErrNotFound) {
		t.Fatalf("unknown: %v", err)
	}
}

// fakeLang is a language registered only in tests, through the Service hooks.
type fakeLang struct{}

func (fakeLang) Name() string         { return "fake/x" }
func (fakeLang) BodyFile() string     { return "body.x" }
func (fakeLang) Lint([]byte) error    { return nil }
func (fakeLang) Spec() plugin.RunSpec { return plugin.RunSpec{} }
func (fakeLang) Conventions(contract.Contract) (string, error) {
	return "", nil
}
func (fakeLang) Generate(contract.Contract, []byte) (plugin.Project, error) {
	return plugin.Project{}, nil
}

// withFakeLang registers fake/x next to the real languages on svc.
func withFakeLang(svc *Service) {
	svc.langFn = func(name string) (plugin.Language, error) {
		if name == "fake/x" {
			return fakeLang{}, nil
		}
		return langs.Get(name)
	}
	svc.langNames = func() []string { return append(langs.Names(), "fake/x") }
}

// putVerifiedLang stores c with suite and a verified rendering in lang with behavior beh.
func putVerifiedLang(t *testing.T, st *catalog.Store, c contract.Contract, suite vector.Suite, lang, body, beh string) string {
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
	now := time.Now().UTC()
	if _, err := st.PutRendering(ctx, catalog.Rendering{IntentHash: key.Hash, Lang: lang, Body: body, BehaviorHash: beh, Status: "verified", VerifiedAt: &now, SuiteJSON: sj}); err != nil {
		t.Fatal(err)
	}
	return key.Hash
}

func TestLookupLangUnknown(t *testing.T) {
	svc := New(nil, nil, nil, sandbox.Runner{})
	c, _ := hmacFixture(t)
	_, err := svc.Lookup(context.Background(), c, "cobol")
	if !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), `unknown language "cobol"`) {
		t.Fatalf("got %v", err)
	}
	_, err = svc.Store(context.Background(), StoreInput{Contract: c, Vectors: nil, Body: []byte("x"), Lang: "cobol"})
	if !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), `unknown language "cobol"`) {
		t.Fatalf("store: %v", err)
	}
	_, _, _, err = svc.Get(context.Background(), strings.Repeat("a", 64), "cobol")
	if !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), `unknown language "cobol"`) {
		t.Fatalf("get: %v", err)
	}
}

func TestLookupAndGetFakeLang(t *testing.T) {
	st := newTestStore(t)
	c, suite := hmacFixture(t)
	hash := putVerifiedLang(t, st, c, suite, "go", "gobody", strings.Repeat("a", 64))
	svc := New(st, vecEmbedder{vec: unitVec(2)}, nil, sandbox.Runner{})
	withFakeLang(svc)
	res, err := svc.Lookup(context.Background(), c, "fake/x")
	if err != nil || res.Outcome != "exact" || res.Rendering != nil {
		t.Fatalf("no fake rendering: %+v %v", res, err)
	}
	now := time.Now().UTC()
	if _, err := st.PutRendering(context.Background(), catalog.Rendering{IntentHash: hash, Lang: "fake/x", Body: "xbody", BehaviorHash: strings.Repeat("a", 64), Status: "verified", VerifiedAt: &now, SuiteJSON: storedSuiteJSON(t, st, hash)}); err != nil {
		t.Fatal(err)
	}
	res, err = svc.Lookup(context.Background(), c, "fake/x")
	if err != nil || res.Rendering == nil || res.Rendering.Lang != "fake/x" || res.Rendering.Body != "xbody" {
		t.Fatalf("fake rendering: %+v %v", res, err)
	}
	res, err = svc.Lookup(context.Background(), c, "go")
	if err != nil || res.Rendering == nil || res.Rendering.Body != "gobody" {
		t.Fatalf("go rendering: %+v %v", res, err)
	}
	_, info, found, err := svc.Get(context.Background(), hash, "fake/x")
	if err != nil || !found || info.Body != "xbody" {
		t.Fatalf("get: %+v %v %v", info, found, err)
	}
}

func TestStoreNonGoNeedsReference(t *testing.T) {
	st := newTestStore(t)
	c, suite := hmacFixture(t)
	svc := New(st, nil, nil, sandbox.Runner{})
	withFakeLang(svc)
	var calls atomic.Int32
	svc.verifyFn = recordingVerify(&calls, "verified")
	_, err := svc.Store(context.Background(), StoreInput{Contract: c, Vectors: suite, Body: []byte("body"), Lang: "fake/x"})
	if !errors.Is(err, verify.ErrNoReference) {
		t.Fatalf("got %v, want ErrNoReference", err)
	}
	if calls.Load() != 0 {
		t.Fatal("verify ran without a reference")
	}
}

func TestStoreNonGoUsesReferenceBehavior(t *testing.T) {
	st := newTestStore(t)
	c, suite := hmacFixture(t)
	ref := strings.Repeat("a", 64)
	putVerifiedLang(t, st, c, suite, "go", "gobody", ref)
	svc := New(st, nil, nil, sandbox.Runner{})
	withFakeLang(svc)
	var gotLang, gotExpect string
	svc.verifyFn = func(_ context.Context, _ *catalog.Store, _ sandbox.Runner, lang plugin.Language, _ string, _ []byte, opt verify.Options) (verify.Outcome, error) {
		gotLang, gotExpect = lang.Name(), opt.ExpectBehavior
		return verify.Outcome{Version: 1, Status: "verified", BehaviorHash: ref}, nil
	}
	res, err := svc.Store(context.Background(), StoreInput{Contract: c, Vectors: suite, Body: []byte("xbody"), Lang: "fake/x"})
	if err != nil || res.Status != "verified" || res.Behavior != ref[:12] {
		t.Fatalf("%+v %v", res, err)
	}
	if gotLang != "fake/x" || gotExpect != ref {
		t.Fatalf("verify saw lang %q expect %q", gotLang, gotExpect)
	}
}

func TestStoreBehaviorMismatchIsCandidate(t *testing.T) {
	st := newTestStore(t)
	c, suite := hmacFixture(t)
	putVerifiedLang(t, st, c, suite, "go", "gobody", strings.Repeat("a", 64))
	svc := New(st, nil, nil, sandbox.Runner{})
	withFakeLang(svc)
	svc.verifyFn = stubVerify(verify.Outcome{Version: 1, Status: "candidate", BehaviorHash: strings.Repeat("b", 64)},
		fmt.Errorf("%w: got x, reference y", verify.ErrBehaviorMismatch))
	res, err := svc.Store(context.Background(), StoreInput{Contract: c, Vectors: suite, Body: []byte("xbody"), Lang: "fake/x"})
	if err != nil || res.Status != "candidate" || res.Version != 1 {
		t.Fatalf("%+v %v", res, err)
	}
	want := FailureInfo{Vector: "(behavior)", Expected: strings.Repeat("a", 12), Actual: strings.Repeat("b", 12)}
	if len(res.Failures) != 1 || res.Failures[0] != want {
		t.Fatalf("failures %+v, want %+v", res.Failures, want)
	}
}

func TestStoreNonGoReusesIdenticalBody(t *testing.T) {
	st := newTestStore(t)
	c, suite := hmacFixture(t)
	hash := putVerifiedLang(t, st, c, suite, "go", "gobody", strings.Repeat("a", 64))
	now := time.Now().UTC()
	if _, err := st.PutRendering(context.Background(), catalog.Rendering{IntentHash: hash, Lang: "fake/x", Body: "xbody", BehaviorHash: strings.Repeat("a", 64), Status: "verified", VerifiedAt: &now, SuiteJSON: storedSuiteJSON(t, st, hash)}); err != nil {
		t.Fatal(err)
	}
	svc := New(st, nil, nil, sandbox.Runner{})
	withFakeLang(svc)
	var calls atomic.Int32
	svc.verifyFn = recordingVerify(&calls, "verified")
	res, err := svc.Store(context.Background(), StoreInput{Contract: c, Vectors: suite, Body: []byte("xbody"), Lang: "fake/x"})
	if err != nil || !res.Reused || calls.Load() != 0 {
		t.Fatalf("%+v %v calls %d", res, err, calls.Load())
	}
}

// unconfirmModelSuite simulates the state a generate job leaves: it rewrites
// the stored suite of hash in place as an unconfirmed model suite. No job ran
// and no rendering was retired or re-verified, so tests use it only to
// observe the served gate, not to reproduce a real generate.
func unconfirmModelSuite(t *testing.T, pool *pgxpool.Pool, hash string) {
	t.Helper()
	_, err := pool.Exec(context.Background(),
		`update test_vectors set source = 'model', proposer = 'qwen/p1', confirmed_at = null, confirmed_by = null where intent_hash = $1`, hash)
	if err != nil {
		t.Fatal(err)
	}
}

func TestLookupExactUnconfirmedHasNoRendering(t *testing.T) {
	st, pool := newTestStorePool(t)
	c, _ := hmacFixture(t)
	hash := putVerified(t, st, c, "func Run() {}")
	unconfirmModelSuite(t, pool, hash)
	svc := New(st, nil, nil, sandbox.Runner{})
	res, err := svc.Lookup(context.Background(), c, "go")
	if err != nil || res.Outcome != "exact" || res.Rendering != nil || res.Contract == nil {
		t.Fatalf("got %+v %v", res, err)
	}
}

func TestGetUnconfirmed404(t *testing.T) {
	st, pool := newTestStorePool(t)
	c, _ := hmacFixture(t)
	hash := putVerified(t, st, c, "func Run() {}")
	svc := New(st, nil, nil, sandbox.Runner{})
	if _, _, found, err := svc.Get(context.Background(), hash, "go"); err != nil || !found {
		t.Fatalf("caller suite: found=%v err=%v", found, err)
	}
	unconfirmModelSuite(t, pool, hash)
	key, info, found, err := svc.Get(context.Background(), hash, "go")
	if err != nil || found || info.Body != "" || key == "" {
		t.Fatalf("unconfirmed: key=%q found=%v info=%+v err=%v", key, found, info, err)
	}
}

func TestStoreCandidateDoesNotEmbedUnconfirmed(t *testing.T) {
	st, pool := newTestStorePool(t)
	c, suite := hmacFixture(t)
	svc := New(st, nil, nil, sandbox.Runner{})
	var calls atomic.Int32
	svc.verifyFn = recordingVerify(&calls, "verified")
	ctx := context.Background()
	if _, err := svc.Store(ctx, StoreInput{Contract: c, Vectors: suite, Body: []byte("good"), Lang: "go"}); err != nil {
		t.Fatal(err)
	}
	k, _ := c.Key()
	svc.Embed = vecEmbedder{vec: unitVec(2)}
	// The suite turns into an unconfirmed model suite while the verifier runs.
	rec := recordingVerify(&calls, "candidate")
	svc.verifyFn = func(ctx context.Context, st *catalog.Store, r sandbox.Runner, l plugin.Language, h string, b []byte, o verify.Options) (verify.Outcome, error) {
		unconfirmModelSuite(t, pool, h)
		return rec(ctx, st, r, l, h, b, o)
	}
	res, err := svc.Store(ctx, StoreInput{Contract: c, Vectors: suite, Body: []byte("bad"), Lang: "go"})
	if err != nil || res.Status != "candidate" || res.Embedded {
		t.Fatalf("res %+v %v", res, err)
	}
	if has, _ := st.HasEmbedding(ctx, k.Hash, "fake-model"); has {
		t.Fatal("function with an unconfirmed suite was embedded")
	}
}
