package client_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"reflect"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/TeamGopher/burrow/catalog"
	"github.com/TeamGopher/burrow/client"
	"github.com/TeamGopher/burrow/contract"
	"github.com/TeamGopher/burrow/gate"
	"github.com/TeamGopher/burrow/server"
	"github.com/TeamGopher/burrow/vector"
)

const (
	itToken = "it-token-0123456789abcdef0123456789abcdef"
	itKey   = "hmac/signature/validate@bc103e9a75b9"
	itSHA   = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	itID    = "0123456789abcdef0123456789abcdef"
)

// fakeAPI implements server.API. A nil method func fails the test; every call is counted.
type fakeAPI struct {
	t      *testing.T
	calls  atomic.Int64 // every API call
	writes atomic.Int64 // Store, StartGenerate, ConfirmVectors, StartBuild

	lookup func(contract.Contract, string) (server.LookupResult, error)
	gate   func(context.Context, server.GateInput) (server.GateResult, error)
	store  func(contract.Contract, vector.Suite, []byte, string) (server.StoreResult, error)
	get    func(ref, lang string) (string, server.RenderingInfo, bool, error)
	vinfo  func(ref string) (string, vector.Suite, catalog.SuiteInfo, error)
	gen    func(server.GenerateInput) (server.GenerateStartInfo, error)
	conf   func(ref, digest, by string) (server.ConfirmInfo, error)
	start  func(ref, lang string) (server.BuildStart, error)
	status func(id string) (server.BuildInfo, error)
}

func (f *fakeAPI) LangNames() []string { return []string{"go", "python"} }

func (f *fakeAPI) LookupExact(_ context.Context, c contract.Contract, lang string) (server.LookupResult, error) {
	f.calls.Add(1)
	return f.lookup(c, lang)
}

func (f *fakeAPI) LookupGate(ctx context.Context, in server.GateInput) (server.GateResult, error) {
	f.calls.Add(1)
	return f.gate(ctx, in)
}

// Store echoes the request's provenance, as the Service does.
func (f *fakeAPI) Store(_ context.Context, in server.StoreInput) (server.StoreResult, error) {
	f.calls.Add(1)
	f.writes.Add(1)
	res, err := f.store(in.Contract, in.Vectors, in.Body, in.Lang)
	res.Provenance = in.Provenance
	return res, err
}

func (f *fakeAPI) Get(_ context.Context, ref, lang string) (string, server.RenderingInfo, bool, error) {
	f.calls.Add(1)
	return f.get(ref, lang)
}

func (f *fakeAPI) VectorsInfo(_ context.Context, ref string) (string, vector.Suite, catalog.SuiteInfo, error) {
	f.calls.Add(1)
	return f.vinfo(ref)
}

// StartGenerate rejects a correlation the way the real Service does, so the route's 400 for a space is reachable.
func (f *fakeAPI) StartGenerate(_ context.Context, in server.GenerateInput) (server.GenerateStartInfo, error) {
	f.calls.Add(1)
	if in.Correlation != "" && !catalog.CorrelationRE.MatchString(in.Correlation) {
		return server.GenerateStartInfo{}, fmt.Errorf("%w: correlation must be 1 to 128 printable ascii characters without spaces", server.ErrInvalid)
	}
	f.writes.Add(1)
	return f.gen(in)
}

func (f *fakeAPI) ConfirmVectors(_ context.Context, ref, digest, by string) (server.ConfirmInfo, error) {
	f.calls.Add(1)
	f.writes.Add(1)
	return f.conf(ref, digest, by)
}

func (f *fakeAPI) StartBuild(_ context.Context, ref, lang string) (server.BuildStart, error) {
	f.calls.Add(1)
	f.writes.Add(1)
	return f.start(ref, lang)
}

func (f *fakeAPI) BuildStatus(_ context.Context, id string) (server.BuildInfo, error) {
	f.calls.Add(1)
	return f.status(id)
}

type lockedBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuf) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuf) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

type rig struct {
	api *fakeAPI
	cl  *client.Client
	url string
	log *lockedBuf
}

func newRig(t *testing.T, api *fakeAPI) *rig {
	t.Helper()
	api.t = t
	buf := &lockedBuf{}
	srv := httptest.NewServer(server.NewHandler(api, itToken, log.New(buf, "", 0)))
	t.Cleanup(srv.Close)
	cl, err := client.New(srv.URL, itToken, client.WithBackoff(), client.WithPolling(time.Millisecond, time.Second))
	if err != nil {
		t.Fatal(err)
	}
	return &rig{api: api, cl: cl, url: srv.URL, log: buf}
}

var (
	itNow  = time.Date(2026, 10, 25, 12, 30, 45, 0, time.UTC)
	itHash = strings.Repeat("ab", 32)
)

func itRendering(lang string, version int) *server.RenderingInfo {
	return &server.RenderingInfo{Lang: lang, Version: version, Body: "func f() {}", BehaviorHash: itHash, ContentHash: strings.Repeat("cd", 32), VerifiedAt: itNow}
}

func wantRendering(t *testing.T, got *client.Rendering, lang string, version int) {
	t.Helper()
	if got == nil {
		t.Fatal("rendering is nil")
	}
	want := client.Rendering{Lang: lang, Version: version, Body: "func f() {}", BehaviorHash: itHash, ContentHash: strings.Repeat("cd", 32), VerifiedAt: itNow}
	if !reflect.DeepEqual(*got, want) {
		t.Fatalf("rendering = %+v, want %+v", *got, want)
	}
}

var asked = contract.Contract{
	Verb: "validate", Object: "Hmac.Signature",
	Inputs:  []contract.Param{{Name: "a", Type: "string"}, {Name: "b", Type: "string"}},
	Outputs: []string{"bool"},
}

var stored = contract.Contract{
	Verb: "validate", Object: "Hmac.Signature",
	Inputs:  []contract.Param{{Name: "b", Type: "string"}, {Name: "a", Type: "string"}},
	Outputs: []string{"bool"}, Effects: []string{}, Traits: []string{}, Failures: []string{},
}

func itSuite() vector.Suite {
	return vector.Suite{{Name: "a", Category: "typical", Input: []json.RawMessage{json.RawMessage(`"x"`), json.RawMessage(`"y"`)},
		Expect: vector.Expect{Output: []json.RawMessage{json.RawMessage(`true`)}}}}
}

func sp(s string) *string { return &s }
func ip(i int) *int       { return &i }

func TestRealHandlerEveryEndpoint(t *testing.T) {
	ctx := context.Background()
	finished := itNow.Add(3 * time.Minute)
	api := &fakeAPI{}
	r := newRig(t, api)

	t.Run("health", func(t *testing.T) {
		if err := r.cl.Health(ctx); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("lookup exact with rendering", func(t *testing.T) {
		api.lookup = func(c contract.Contract, lang string) (server.LookupResult, error) {
			if lang != "go" || c.Inputs[0].Name != "a" {
				t.Errorf("lang %q inputs %v", lang, c.Inputs)
			}
			ct := stored
			return server.LookupResult{Outcome: "exact", Key: itKey, Contract: &ct, Rendering: itRendering("go", 2)}, nil
		}
		res, err := r.cl.Lookup(ctx, asked, "")
		if err != nil {
			t.Fatal(err)
		}
		if res.Outcome != "exact" || res.Key == nil || *res.Key != itKey || !res.Eligible || res.AwaitingConfirmation || len(res.Considered) != 0 || res.Considered == nil {
			t.Fatalf("result = %+v", res)
		}
		if res.Contract == nil || res.Contract.Inputs[0].Name != "b" || res.Contract.Inputs[1].Name != "a" {
			t.Fatalf("contract inputs are not in stored order: %+v", res.Contract)
		}
		if res.Contract.Verb != "validate" || res.Contract.Object != "Hmac.Signature" || len(res.Contract.Outputs) != 1 || res.Contract.Outputs[0] != "bool" {
			t.Fatalf("contract = %+v", res.Contract)
		}
		wantRendering(t, res.Rendering, "go", 2)
		if o := res.Origin(); o != "reused" {
			t.Fatalf("origin = %q", o)
		}
	})

	t.Run("lookup exact python", func(t *testing.T) {
		api.lookup = func(c contract.Contract, lang string) (server.LookupResult, error) {
			if lang != "python" {
				t.Errorf("lang %q", lang)
			}
			ct := stored
			return server.LookupResult{Outcome: "exact", Key: itKey, Contract: &ct, Rendering: itRendering("python", 1)}, nil
		}
		res, err := r.cl.Lookup(ctx, asked, "python")
		if err != nil {
			t.Fatal(err)
		}
		if res.Gate != "legacy" || res.Outcome != "exact" || res.Key == nil || *res.Key != itKey || res.Contract == nil {
			t.Fatalf("result = %+v", res)
		}
		wantRendering(t, res.Rendering, "python", 1)
	})

	t.Run("lookup legacy never similar", func(t *testing.T) {
		api.lookup = func(contract.Contract, string) (server.LookupResult, error) {
			ct := stored
			return server.LookupResult{Outcome: "similar", Key: itKey, Contract: &ct, Rendering: itRendering("go", 1)}, nil
		}
		if _, err := r.cl.Lookup(ctx, asked, "go"); !errors.Is(err, client.ErrUpstream) {
			t.Fatalf("err = %v", err)
		}
	})

	t.Run("lookup none", func(t *testing.T) {
		api.lookup = func(contract.Contract, string) (server.LookupResult, error) {
			return server.LookupResult{Outcome: "none"}, nil
		}
		res, err := r.cl.Lookup(ctx, asked, "go")
		if err != nil {
			t.Fatal(err)
		}
		if res.Outcome != "none" || res.Key != nil || res.Contract != nil || res.Rendering != nil || res.Considered == nil || len(res.Considered) != 0 || !res.Eligible || res.AwaitingConfirmation {
			t.Fatalf("result = %+v", res)
		}
	})

	t.Run("lookup legacy considered is always empty", func(t *testing.T) {
		api.lookup = func(contract.Contract, string) (server.LookupResult, error) {
			return server.LookupResult{Outcome: "none", Considered: []string{itKey, "x/y@000000000000"}}, nil
		}
		res, err := r.cl.Lookup(ctx, asked, "go")
		if err != nil {
			t.Fatal(err)
		}
		if res.Considered == nil || len(res.Considered) != 0 {
			t.Fatalf("considered = %v", res.Considered)
		}
	})

	t.Run("lookup awaiting confirmation", func(t *testing.T) {
		api.lookup = func(contract.Contract, string) (server.LookupResult, error) {
			ct := stored
			ct.Effects = []string{"clock"}
			return server.LookupResult{Outcome: "exact", Key: itKey, Contract: &ct, AwaitingConfirmation: true}, nil
		}
		res, err := r.cl.Lookup(ctx, asked, "go")
		if err != nil {
			t.Fatal(err)
		}
		if res.Rendering != nil || !res.AwaitingConfirmation || res.Eligible {
			t.Fatalf("result = %+v", res)
		}
		if o := res.Origin(); o != "not_eligible" {
			t.Fatalf("origin = %q", o)
		}
	})

	t.Run("lookup asked effects are not eligible", func(t *testing.T) {
		api.lookup = func(contract.Contract, string) (server.LookupResult, error) {
			ct := stored
			return server.LookupResult{Outcome: "exact", Key: itKey, Contract: &ct, Rendering: itRendering("go", 1)}, nil
		}
		eff := asked
		eff.Effects = []string{"clock"}
		res, err := r.cl.Lookup(ctx, eff, "go")
		if err != nil {
			t.Fatal(err)
		}
		if res.Eligible || res.Rendering == nil {
			t.Fatalf("result = %+v", res)
		}
	})

	t.Run("store verified", func(t *testing.T) {
		api.store = func(c contract.Contract, s vector.Suite, b []byte, lang string) (server.StoreResult, error) {
			if string(b) != "func f() {}" || lang != "go" || len(s) != 1 || s[0].Name != "a" || c.Verb != "validate" {
				t.Errorf("store args: body %q lang %q suite %v", b, lang, s)
			}
			return server.StoreResult{Key: itKey, Created: true, Status: "verified", Version: 1, Behavior: "0123456789ab", Embedded: true, Served: true}, nil
		}
		res, err := r.cl.Store(ctx, client.StoreRequest{Contract: asked, Vectors: itSuite(), Body: "func f() {}"})
		if err != nil {
			t.Fatal(err)
		}
		want := client.StoreResult{Key: itKey, Created: true, Status: "verified", Version: 1, Behavior: "0123456789ab", Embedded: true, Served: true, Failures: []client.Failure{}}
		if fmt.Sprint(*res) != fmt.Sprint(want) || res.Failures == nil {
			t.Fatalf("result = %+v, want %+v", *res, want)
		}
	})

	t.Run("store candidate with failures", func(t *testing.T) {
		api.store = func(contract.Contract, vector.Suite, []byte, string) (server.StoreResult, error) {
			return server.StoreResult{Key: itKey, Status: "candidate", Version: 3, Behavior: "ba9876543210",
				Failures: []server.FailureInfo{{Vector: "a", Expected: "true", Actual: "false"}, {Vector: "b", Expected: "1", Actual: "2"}}}, nil
		}
		res, err := r.cl.Store(ctx, client.StoreRequest{Contract: asked, Vectors: itSuite(), Body: "x", Lang: "python"})
		if err != nil {
			t.Fatal(err)
		}
		if res.Status != "candidate" || res.Version != 3 || res.Created || res.Embedded || res.Reused || res.Served || res.Behavior != "ba9876543210" || res.Key != itKey {
			t.Fatalf("result = %+v", res)
		}
		if len(res.Failures) != 2 || res.Failures[0] != (client.Failure{Vector: "a", Expected: "true", Actual: "false"}) || res.Failures[1] != (client.Failure{Vector: "b", Expected: "1", Actual: "2"}) {
			t.Fatalf("failures = %+v", res.Failures)
		}
	})

	t.Run("store reused", func(t *testing.T) {
		api.store = func(contract.Contract, vector.Suite, []byte, string) (server.StoreResult, error) {
			return server.StoreResult{Key: itKey, Status: "verified", Version: 1, Behavior: "0123456789ab", Reused: true, Served: true, Embedded: true}, nil
		}
		res, err := r.cl.Store(ctx, client.StoreRequest{Contract: asked, Vectors: itSuite(), Body: "x"})
		if err != nil {
			t.Fatal(err)
		}
		if !res.Reused || res.Created || !res.Served || !res.Embedded || res.Status != "verified" {
			t.Fatalf("result = %+v", res)
		}
	})

	t.Run("get go and python", func(t *testing.T) {
		api.get = func(ref, lang string) (string, server.RenderingInfo, bool, error) {
			if ref != itKey {
				t.Errorf("ref = %q", ref)
			}
			return itKey, *itRendering(lang, 4), true, nil
		}
		for _, lang := range []string{"go", "python"} {
			res, err := r.cl.GetFunction(ctx, itKey, lang)
			if err != nil {
				t.Fatalf("%s: %v", lang, err)
			}
			if res.Key != itKey {
				t.Fatalf("key = %q", res.Key)
			}
			wantRendering(t, res.Rendering, lang, 4)
		}
	})

	t.Run("vectors caller confirmed and model unconfirmed", func(t *testing.T) {
		src, conf := "caller", true
		api.vinfo = func(ref string) (string, vector.Suite, catalog.SuiteInfo, error) {
			if ref != itKey {
				t.Errorf("ref = %q", ref)
			}
			return itKey, itSuite(), catalog.SuiteInfo{Source: src, Confirmed: conf, Digest: itSHA}, nil
		}
		res, err := r.cl.Vectors(ctx, itKey)
		if err != nil {
			t.Fatal(err)
		}
		if res.Key != itKey || res.Source != "caller" || !res.Confirmed || res.SuiteSHA256 != itSHA || len(res.Vectors) != 1 || res.Vectors[0].Name != "a" || len(res.Vectors[0].Input) != 2 || string(res.Vectors[0].Expect.Output[0]) != "true" {
			t.Fatalf("result = %+v", res)
		}
		src, conf = "model", false
		res, err = r.cl.Vectors(ctx, itKey)
		if err != nil {
			t.Fatal(err)
		}
		if res.Source != "model" || res.Confirmed || res.SuiteSHA256 != itSHA {
			t.Fatalf("result = %+v", res)
		}
	})

	t.Run("confirm vectors", func(t *testing.T) {
		api.conf = func(ref, digest, by string) (server.ConfirmInfo, error) {
			if ref != itKey || digest != itSHA || by != "http" {
				t.Errorf("confirm args %q %q %q", ref, digest, by)
			}
			return server.ConfirmInfo{Key: itKey, Source: "model", Confirmed: true, Served: true, Embedded: true}, nil
		}
		res, err := r.cl.ConfirmVectors(ctx, itKey, itSHA)
		if err != nil {
			t.Fatal(err)
		}
		if *res != (client.ConfirmResult{Key: itKey, Source: "model", Confirmed: true, Served: true, Embedded: true}) {
			t.Fatalf("result = %+v", res)
		}
	})

	t.Run("build 200 with rendering", func(t *testing.T) {
		api.start = func(ref, lang string) (server.BuildStart, error) {
			if ref != itKey || lang != "python" {
				t.Errorf("build args %q %q", ref, lang)
			}
			return server.BuildStart{Key: itKey, Lang: "python", Status: "verified", Rendering: itRendering("python", 1)}, nil
		}
		res, err := r.cl.Build(ctx, itKey, "python")
		if err != nil {
			t.Fatal(err)
		}
		if res.ID != nil || res.Key != itKey || res.Lang != "python" || res.Status != "verified" {
			t.Fatalf("result = %+v", res)
		}
		wantRendering(t, res.Rendering, "python", 1)
	})

	t.Run("build 202 queued", func(t *testing.T) {
		api.start = func(string, string) (server.BuildStart, error) {
			return server.BuildStart{ID: itID, Key: itKey, Lang: "python", Status: "queued"}, nil
		}
		res, err := r.cl.Build(ctx, itKey, "python")
		if err != nil {
			t.Fatal(err)
		}
		if res.ID == nil || *res.ID != itID || res.Key != itKey || res.Lang != "python" || res.Status != "queued" || res.Rendering != nil {
			t.Fatalf("result = %+v", res)
		}
	})

	t.Run("generate queued running verified unconfirmed", func(t *testing.T) {
		var in server.GenerateInput
		next := server.GenerateStartInfo{}
		api.gen = func(g server.GenerateInput) (server.GenerateStartInfo, error) {
			in = g
			return next, nil
		}
		req := client.GenerateRequest{Contract: asked, Correlation: "corr-1"}

		next = server.GenerateStartInfo{ID: itID, Key: itKey, Lang: "go", Status: "queued", Correlation: "corr-1"}
		res, err := r.cl.Generate(ctx, req)
		if err != nil {
			t.Fatal(err)
		}
		if in.Lang != "go" || in.Vectors != nil || in.Correlation != "corr-1" || in.Contract.Verb != "validate" {
			t.Fatalf("generate input = %+v", in)
		}
		if res.ID == nil || *res.ID != itID || res.Key != itKey || res.Lang != "go" || res.Kind != "generate" || res.Status != "queued" || res.VectorsSource != nil || res.Rendering != nil || res.Correlation == nil || *res.Correlation != "corr-1" {
			t.Fatalf("queued = %+v", res)
		}

		next = server.GenerateStartInfo{ID: itID, Key: itKey, Lang: "go", Status: "running", VectorsSource: "model", Correlation: "corr-1"}
		for i := 0; i < 2; i++ {
			res, err = r.cl.Generate(ctx, req)
			if err != nil {
				t.Fatal(err)
			}
			if res.ID == nil || *res.ID != itID || res.Status != "running" || res.VectorsSource == nil || *res.VectorsSource != "model" || res.Rendering != nil {
				t.Fatalf("running = %+v", res)
			}
		}

		next = server.GenerateStartInfo{Key: itKey, Lang: "go", Status: "verified", VectorsSource: "caller", Rendering: itRendering("go", 1)}
		req.Vectors, req.Correlation = itSuite(), ""
		res, err = r.cl.Generate(ctx, req)
		if err != nil {
			t.Fatal(err)
		}
		if len(in.Vectors) != 1 || in.Correlation != "" {
			t.Fatalf("generate input = %+v", in)
		}
		if res.ID != nil || res.Status != "verified" || res.VectorsSource == nil || *res.VectorsSource != "caller" || res.Correlation != nil {
			t.Fatalf("verified = %+v", res)
		}
		wantRendering(t, res.Rendering, "go", 1)

		next = server.GenerateStartInfo{ID: itID, Key: itKey, Lang: "go", Status: "unconfirmed", VectorsSource: "model"}
		res, err = r.cl.Generate(ctx, client.GenerateRequest{Contract: asked})
		if err != nil {
			t.Fatal(err)
		}
		if res.Status != "unconfirmed" || res.Rendering != nil || res.VectorsSource == nil || *res.VectorsSource != "model" || res.ID == nil || *res.ID != itID {
			t.Fatalf("unconfirmed = %+v", res)
		}
	})

	t.Run("build status translate running", func(t *testing.T) {
		api.status = func(id string) (server.BuildInfo, error) {
			if id != itID {
				t.Errorf("id = %q", id)
			}
			return server.BuildInfo{ID: itID, Key: itKey, Lang: "python", Status: "running", Kind: "translate", Attempts: 1, CreatedAt: itNow,
				History: []server.AttemptInfo{{Attempt: 1, Status: "running", Duration: 1500 * time.Millisecond}}}, nil
		}
		st, err := r.cl.BuildStatus(ctx, itID)
		if err != nil {
			t.Fatal(err)
		}
		if st.ID != itID || st.Key != itKey || st.Lang != "python" || st.Status != "running" || st.Kind != "translate" || st.Attempts != 1 ||
			st.Error != nil || st.Rendering != nil || !st.CreatedAt.Equal(itNow) || st.FinishedAt != nil ||
			st.VectorsSource != nil || st.VectorsProposed != nil || st.VectorsAccepted != nil || st.Correlation != nil {
			t.Fatalf("status = %+v", st)
		}
		if len(st.History) != 1 || st.History[0] != (client.Attempt{Attempt: 1, Status: "running", DurationMS: 1500}) {
			t.Fatalf("history = %+v", st.History)
		}
	})

	t.Run("build status translate failed", func(t *testing.T) {
		api.status = func(string) (server.BuildInfo, error) {
			return server.BuildInfo{ID: itID, Key: itKey, Lang: "python", Status: "failed", Kind: "translate", Attempts: 4, ErrorClass: "compile_error",
				CreatedAt: itNow, FinishedAt: &finished,
				History: []server.AttemptInfo{{Attempt: 1, Status: "failed", Duration: time.Second}, {Attempt: 2, Status: "failed", Duration: 2 * time.Second}}}, nil
		}
		st, err := r.cl.BuildStatus(ctx, itID)
		if err != nil {
			t.Fatal(err)
		}
		if st.Status != "failed" || st.Error == nil || st.Error.Class != "compile_error" || st.Attempts != 4 || st.FinishedAt == nil || !st.FinishedAt.Equal(finished) || st.Rendering != nil || len(st.History) != 2 || st.History[1].DurationMS != 2000 {
			t.Fatalf("status = %+v", st)
		}
	})

	t.Run("build status generate unconfirmed", func(t *testing.T) {
		api.status = func(string) (server.BuildInfo, error) {
			return server.BuildInfo{ID: itID, Key: itKey, Lang: "go", Status: "unconfirmed", Kind: "generate", Attempts: 2,
				VectorsSource: "model", Correlation: "corr-9", VectorsProposed: ip(12), VectorsAccepted: ip(9),
				CreatedAt: itNow, FinishedAt: &finished,
				History: []server.AttemptInfo{{Attempt: 1, Status: "failed", Duration: 10 * time.Millisecond}, {Attempt: 2, Status: "unconfirmed", Duration: 20 * time.Millisecond}}}, nil
		}
		st, err := r.cl.BuildStatus(ctx, itID)
		if err != nil {
			t.Fatal(err)
		}
		if st.Status != "unconfirmed" || st.Kind != "generate" || st.Attempts != 2 || st.Error != nil || st.Rendering != nil ||
			st.VectorsSource == nil || *st.VectorsSource != "model" || st.Correlation == nil || *st.Correlation != "corr-9" ||
			st.VectorsProposed == nil || *st.VectorsProposed != 12 || st.VectorsAccepted == nil || *st.VectorsAccepted != 9 ||
			st.FinishedAt == nil || !st.FinishedAt.Equal(finished) || !st.CreatedAt.Equal(itNow) {
			t.Fatalf("status = %+v", st)
		}
		if len(st.History) != 2 || st.History[0] != (client.Attempt{Attempt: 1, Status: "failed", DurationMS: 10}) || st.History[1] != (client.Attempt{Attempt: 2, Status: "unconfirmed", DurationMS: 20}) {
			t.Fatalf("history = %+v", st.History)
		}
	})
}

var hex16 = regexp.MustCompile(`^[0-9a-f]{16}$`)

func TestRealHandlerErrors(t *testing.T) {
	ctx := context.Background()
	var fail error
	api := &fakeAPI{
		store: func(contract.Contract, vector.Suite, []byte, string) (server.StoreResult, error) {
			return server.StoreResult{}, fail
		},
		lookup: func(contract.Contract, string) (server.LookupResult, error) { return server.LookupResult{}, fail },
		status: func(string) (server.BuildInfo, error) { return server.BuildInfo{}, fail },
	}
	r := newRig(t, api)
	storeReq := client.StoreRequest{Contract: asked, Vectors: itSuite(), Body: "x"}

	cases := []struct {
		name   string
		err    error
		status int
		code   string
		want   error
		call   func() error
	}{
		{"invalid", fmt.Errorf("%w: lang is unknown", server.ErrInvalid), 400, "invalid_request", client.ErrInvalidRequest,
			func() error { _, err := r.cl.Store(ctx, storeReq); return err }},
		{"conflict", catalog.ErrVectorsExist, 409, "conflict", client.ErrConflict,
			func() error { _, err := r.cl.Store(ctx, storeReq); return err }},
		{"busy", server.ErrBusy, 429, "busy", client.ErrBusy,
			func() error { _, err := r.cl.Store(ctx, storeReq); return err }},
		{"not found", catalog.ErrNotFound, 404, "not_found", client.ErrNotFound,
			func() error { _, err := r.cl.BuildStatus(ctx, itID); return err }},
		{"upstream", fmt.Errorf("%w: connection refused to model host", catalog.ErrEmbedder), 502, "upstream", client.ErrUpstream,
			func() error { _, err := r.cl.Lookup(ctx, asked, ""); return err }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fail = tc.err
			err := tc.call()
			var e *client.Error
			if !errors.As(err, &e) {
				t.Fatalf("error = %v (%T), want *client.Error", err, err)
			}
			if !errors.Is(err, tc.want) || e.StatusCode != tc.status || e.Code != tc.code || e.Message == "" {
				t.Fatalf("error = %+v", e)
			}
			if tc.status == 429 && e.RetryAfter != 30*time.Second {
				t.Fatalf("RetryAfter = %v", e.RetryAfter)
			}
			if tc.status != 429 && e.RetryAfter != 0 {
				t.Fatalf("RetryAfter = %v", e.RetryAfter)
			}
			if !hex16.MatchString(e.RequestID) || !strings.Contains(r.log.String(), "id="+e.RequestID) {
				t.Fatalf("request id %q not in the server log:\n%s", e.RequestID, r.log.String())
			}
			if strings.Contains(err.Error(), itToken) {
				t.Fatal("error text carries the token")
			}
		})
	}

	t.Run("wrong token", func(t *testing.T) {
		other, err := client.New(r.url, strings.Repeat("w", 40), client.WithBackoff())
		if err != nil {
			t.Fatal(err)
		}
		_, err = other.Lookup(ctx, asked, "")
		var e *client.Error
		if !errors.As(err, &e) || !errors.Is(err, client.ErrUnauthorized) || e.StatusCode != 401 || e.Code != "unauthorized" {
			t.Fatalf("error = %v", err)
		}
		if !hex16.MatchString(e.RequestID) || !strings.Contains(r.log.String(), "id="+e.RequestID) {
			t.Fatalf("request id %q not in the log", e.RequestID)
		}
	})

	if log := r.log.String(); strings.Contains(log, itToken) || strings.Contains(log, strings.Repeat("w", 40)) {
		t.Fatal("server log carries a token")
	}
}

func TestRealHandlerWait(t *testing.T) {
	var polls atomic.Int64
	api := &fakeAPI{
		status: func(id string) (server.BuildInfo, error) {
			n := polls.Add(1)
			bi := server.BuildInfo{ID: id, Key: itKey, Lang: "python", Kind: "translate", CreatedAt: itNow, Attempts: 1}
			switch {
			case n == 1:
				bi.Status = "queued"
				bi.Attempts = 0
			case n == 2:
				bi.Status = "running"
			default:
				fin := itNow.Add(time.Minute)
				bi.Status, bi.FinishedAt, bi.Rendering = "verified", &fin, itRendering("python", 1)
			}
			return bi, nil
		},
	}
	r := newRig(t, api)
	st, err := r.cl.Wait(context.Background(), itID)
	if err != nil {
		t.Fatal(err)
	}
	if st.Status != "verified" || polls.Load() != 3 || st.FinishedAt == nil {
		t.Fatalf("status = %+v after %d polls", st, polls.Load())
	}
	wantRendering(t, st.Rendering, "python", 1)
}

func TestRealHandlerHostileRequests(t *testing.T) {
	ctx := context.Background()
	api := &fakeAPI{}
	r := newRig(t, api)

	assertRejected := func(t *testing.T, err error, status int) {
		t.Helper()
		var e *client.Error
		if !errors.As(err, &e) || e.StatusCode != status {
			t.Fatalf("error = %v, want status %d", err, status)
		}
		if api.writes.Load() != 0 {
			t.Fatalf("a write method was called %d times", api.writes.Load())
		}
	}

	t.Run("empty verb", func(t *testing.T) {
		bad := asked
		bad.Verb = ""
		_, err := r.cl.Lookup(ctx, bad, "")
		assertRejected(t, err, 400)
		if api.calls.Load() != 0 {
			t.Fatalf("api called %d times", api.calls.Load())
		}
	})
	t.Run("generate python", func(t *testing.T) {
		_, err := r.cl.Generate(ctx, client.GenerateRequest{Contract: asked, Lang: "python"})
		assertRejected(t, err, 400)
	})
	t.Run("generate empty vectors", func(t *testing.T) {
		_, err := r.cl.Generate(ctx, client.GenerateRequest{Contract: asked, Vectors: vector.Suite{}})
		assertRejected(t, err, 400)
	})
	t.Run("correlation with a space", func(t *testing.T) {
		_, err := r.cl.Generate(ctx, client.GenerateRequest{Contract: asked, Correlation: "two words"})
		assertRejected(t, err, 400) // the service (here mirrored by the fake) rejects it; no write happens
	})

	raw := func(t *testing.T, method, path, ctype string, body io.Reader) *http.Response {
		t.Helper()
		req, err := http.NewRequest(method, r.url+path, body)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+itToken)
		if ctype != "" {
			req.Header.Set("Content-Type", ctype)
		}
		resp, err := http.DefaultTransport.RoundTrip(req)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { resp.Body.Close() })
		return resp
	}
	valid := `{"contract":{"verb":"validate","object":"Hmac.Signature","inputs":[],"outputs":[],"effects":[],"traits":[],"failures":[]}`

	t.Run("unknown field", func(t *testing.T) {
		resp := raw(t, "POST", "/v1/lookup", "application/json", strings.NewReader(valid+`,"extra":1}`))
		if resp.StatusCode != 400 {
			t.Fatalf("status = %d", resp.StatusCode)
		}
	})
	t.Run("wrong content type", func(t *testing.T) {
		resp := raw(t, "POST", "/v1/lookup", "text/plain", strings.NewReader(valid+`}`))
		if resp.StatusCode != 415 {
			t.Fatalf("status = %d", resp.StatusCode)
		}
	})
	t.Run("body over 4 MiB", func(t *testing.T) {
		body := valid + `,"lang":"` + strings.Repeat("a", server.MaxBodyBytes) + `"}`
		resp := raw(t, "POST", "/v1/lookup", "application/json", strings.NewReader(body))
		if resp.StatusCode != 413 {
			t.Fatalf("status = %d", resp.StatusCode)
		}
	})
	t.Run("GET lookup", func(t *testing.T) {
		resp := raw(t, "GET", "/v1/lookup", "", nil)
		if resp.StatusCode != 405 || resp.Header.Get("Allow") != "POST" {
			t.Fatalf("status = %d allow %q", resp.StatusCode, resp.Header.Get("Allow"))
		}
	})

	if n := api.writes.Load(); n != 0 {
		t.Fatalf("write methods called %d times", n)
	}
	// Only the correlation case reaches the fake (and is rejected there); nothing else may.
	if n := api.calls.Load(); n != 1 {
		t.Fatalf("api called %d times, want 1 (the correlation case)", n)
	}
}

// TestRealHandlerGateAndProvenance runs LookupWithVectors and the provenance fields through the real handler, so the
// client decodes exactly what the server writes.
func TestRealHandlerGateAndProvenance(t *testing.T) {
	ctx := context.Background()
	api := &fakeAPI{}
	r := newRig(t, api)
	key, err := stored.Key()
	if err != nil {
		t.Fatal(err)
	}
	body := "package main\n\nfunc Run(in In) (Out, error) { return Out{R0: in.A == in.B}, nil }\n"
	sum := sha256.Sum256([]byte(body))
	content := hex.EncodeToString(sum[:])
	version, err := gate.BundleVersion(content)
	if err != nil {
		t.Fatal(err)
	}
	var gotIn server.GateInput
	var reqID string
	api.gate = func(ctx context.Context, in server.GateInput) (server.GateResult, error) {
		gotIn, reqID = in, server.RequestID(ctx)
		n := len(body)
		tr := gate.Trail{RequestID: reqID, Key: key.String(), KeyHash: key.Hash, Embedding: "used",
			Candidates: []gate.TrailCandidate{{Key: key.String(), FoundBy: "exact", Served: true, TypeGate: "pass", Prefilter: "skipped",
				VectorGate: gate.VectorGate{Status: "pass", Passed: 1, Total: 1, MS: 3}, BundleVersion: &version, BodyBytes: &n}},
			Verdict: gate.Verdict{Result: "hit", Chosen: sp(key.String()), Rule: sp("only_pass")}}
		out := gate.Outcome{Result: "hit", Winner: &gate.Candidate{Key: key, Contract: stored, FoundBy: "exact"},
			Rendering: &gate.Served{Version: 2, Body: body, ContentHash: content, BehaviorHash: itHash, VerifiedAt: itNow},
			Mapping:   gate.Mapping{Input: []int{1, 0}, Output: []int{0}}, BundleVersion: version, Trail: tr}
		if in.Pin != nil {
			out = gate.Outcome{Result: "miss", Reason: "no_candidate", Trail: gate.Trail{RequestID: reqID, Key: key.String(),
				KeyHash: key.Hash, Embedding: "skipped", Pinned: &gate.TrailPin{ID: in.Pin.ID, Version: in.Pin.Version},
				Verdict: gate.Verdict{Result: "miss", Reason: sp("no_candidate")}}}
		}
		return server.GateResult{Outcome: out, TrailID: 42}, nil
	}

	t.Run("hit", func(t *testing.T) {
		vecs := vector.Suite{{Input: []json.RawMessage{json.RawMessage(`"x"`), json.RawMessage(`"x"`)}, Expect: vector.Expect{Output: []json.RawMessage{json.RawMessage(`true`)}}}}
		res, err := r.cl.LookupWithVectors(ctx, client.LookupRequest{Contract: asked, Vectors: vecs})
		if err != nil {
			t.Fatal(err)
		}
		if res.Gate != "vectors" || *res.Result != "hit" || res.Reason != nil || res.Trail.ID != 42 || res.Trail.RequestID != reqID ||
			res.Outcome != "exact" || res.Origin() != client.OriginReused {
			t.Fatalf("result %+v", res)
		}
		b := res.Bundle
		if b.ID != gate.BundleID(key) || b.Version != version || fmt.Sprint(b.ParamOrder, b.InputMap, b.OutputMap) != "[b a] [1 0] [0]" ||
			b.Files[0].Content != body || b.Root.Contract.Inputs[0].Name != "b" || len(b.Helpers) != 0 {
			t.Fatalf("bundle %+v", b)
		}
		// The prepared vectors reached the service with the server's defaults.
		if len(gotIn.Vectors) != 1 || gotIn.Vectors[0].Name != "v0" || gotIn.Vectors[0].Category != "happy" || gotIn.Pin != nil {
			t.Fatalf("gate input %+v", gotIn)
		}
	})

	t.Run("pinned miss", func(t *testing.T) {
		vecs := vector.Suite{{Input: []json.RawMessage{json.RawMessage(`"x"`), json.RawMessage(`"y"`)}, Expect: vector.Expect{Output: []json.RawMessage{json.RawMessage(`false`)}}}}
		res, err := r.cl.LookupWithVectors(ctx, client.LookupRequest{Contract: asked, Vectors: vecs, Lang: "go", Burrow: gate.BundleID(key), Pin: version})
		if err != nil {
			t.Fatal(err)
		}
		if *res.Result != "miss" || *res.Reason != "no_candidate" || res.Bundle != nil || res.Trail.Pinned == nil || res.Trail.Pinned.Resolved ||
			gotIn.Pin == nil || gotIn.Pin.Version != version || res.Origin() != client.OriginLookupMissed {
			t.Fatalf("result %+v pin %+v", res, gotIn.Pin)
		}
	})

	t.Run("busy", func(t *testing.T) {
		old := api.gate
		defer func() { api.gate = old }()
		api.gate = func(context.Context, server.GateInput) (server.GateResult, error) {
			return server.GateResult{}, server.ErrBusy
		}
		vecs := vector.Suite{{Input: []json.RawMessage{json.RawMessage(`"x"`), json.RawMessage(`"y"`)}, Expect: vector.Expect{Output: []json.RawMessage{json.RawMessage(`false`)}}}}
		_, err := r.cl.LookupWithVectors(ctx, client.LookupRequest{Contract: asked, Vectors: vecs})
		var e *client.Error
		if !errors.As(err, &e) || !errors.Is(err, client.ErrBusy) || e.RetryAfter != 30*time.Second {
			t.Fatalf("err = %v", err)
		}
	})

	t.Run("provenance", func(t *testing.T) {
		prov := &client.Provenance{Project: "news-site", RunID: "20261025T1830Z-7", LeafID: "l12"}
		api.store = func(contract.Contract, vector.Suite, []byte, string) (server.StoreResult, error) {
			return server.StoreResult{Key: itKey, Status: "verified", Version: 1, Behavior: "0123456789ab", Served: true}, nil
		}
		res, err := r.cl.Store(ctx, client.StoreRequest{Contract: asked, Vectors: itSuite(), Body: "b", Provenance: prov})
		if err != nil || res.Provenance == nil || *res.Provenance != *prov {
			t.Fatalf("store %+v %v", res, err)
		}
		if res, err := r.cl.Store(ctx, client.StoreRequest{Contract: asked, Vectors: itSuite(), Body: "b"}); err != nil || res.Provenance != nil {
			t.Fatalf("store without provenance %+v %v", res, err)
		}
		// The client refuses a provenance the server would refuse, before sending.
		var ae *client.ArgumentError
		if _, err := r.cl.Store(ctx, client.StoreRequest{Contract: asked, Vectors: itSuite(), Body: "b",
			Provenance: &client.Provenance{Project: "news site", RunID: "r", LeafID: "l"}}); !errors.As(err, &ae) || ae.Name != "provenance" {
			t.Fatalf("bad provenance: %v", err)
		}
		api.get = func(string, string) (string, server.RenderingInfo, bool, error) {
			ri := *itRendering("go", 1)
			ri.Provenance = []catalog.ProvenanceRecord{{Provenance: catalog.Provenance{Project: "news-site", RunID: "r:1", LeafID: "l12"},
				Source: "store", RecordedAt: itNow}}
			return itKey, ri, true, nil
		}
		fr, err := r.cl.GetFunction(ctx, itKey, "go")
		if err != nil || len(fr.Provenance) != 1 || fr.Provenance[0].RunID != "r:1" || !fr.Provenance[0].RecordedAt.Equal(itNow) {
			t.Fatalf("get %+v %v", fr, err)
		}
	})
}
