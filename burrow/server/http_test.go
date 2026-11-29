package server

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
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/TeamGopher/burrow/catalog"
	"github.com/TeamGopher/burrow/contract"
	"github.com/TeamGopher/burrow/gate"
	"github.com/TeamGopher/burrow/sandbox"
	"github.com/TeamGopher/burrow/vector"
	"github.com/TeamGopher/burrow/verify"
)

const (
	testToken    = "0123456789abcdef0123456789abcdef0123456789"
	marker       = "SECRET-MARKER-9f3c"
	contractJSON = `{"verb":"validate","object":"Hmac.Signature","inputs":[{"name":"s","type":"string"}],"outputs":["bool"],"effects":[],"traits":[],"failures":[]}`
	vectorsJSON  = `[{"name":"a","category":"typical","input":["x"],"expect":{"output":[true]}}]`
)

type fakeAPI struct {
	lookup func(context.Context, contract.Contract, string) (LookupResult, error)
	gate   func(context.Context, GateInput) (GateResult, error)
	store  func(context.Context, contract.Contract, vector.Suite, []byte, string) (StoreResult, error)
	// storeIn, when set, replaces store and sees the whole input (provenance).
	storeIn func(context.Context, StoreInput) (StoreResult, error)
	get     func(context.Context, string, string) (string, RenderingInfo, bool, error)
	vecs    func(context.Context, string) (string, vector.Suite, error)
	start   func(context.Context, string, string) (BuildStart, error)
	status  func(context.Context, string) (BuildInfo, error)
	gen     func(context.Context, GenerateInput) (GenerateStartInfo, error)
	conf    func(context.Context, string, string, string) (ConfirmInfo, error)
	vinfo   func(context.Context, string) (string, vector.Suite, catalog.SuiteInfo, error)
}

func (f fakeAPI) StartGenerate(ctx context.Context, in GenerateInput) (GenerateStartInfo, error) {
	return f.gen(ctx, in)
}

func (f fakeAPI) ConfirmVectors(ctx context.Context, ref, digest, by string) (ConfirmInfo, error) {
	return f.conf(ctx, ref, digest, by)
}

// VectorsInfo uses vinfo when set, else vecs with a confirmed caller suite.
func (f fakeAPI) VectorsInfo(ctx context.Context, ref string) (string, vector.Suite, catalog.SuiteInfo, error) {
	if f.vinfo != nil {
		return f.vinfo(ctx, ref)
	}
	k, s, err := f.vecs(ctx, ref)
	return k, s, catalog.SuiteInfo{Source: "caller", Confirmed: true, Digest: strings.Repeat("a", 64)}, err
}

func (f fakeAPI) StartBuild(ctx context.Context, ref, lang string) (BuildStart, error) {
	return f.start(ctx, ref, lang)
}

func (f fakeAPI) BuildStatus(ctx context.Context, id string) (BuildInfo, error) {
	return f.status(ctx, id)
}

func (f fakeAPI) LookupExact(ctx context.Context, c contract.Contract, lang string) (LookupResult, error) {
	return f.lookup(ctx, c, lang)
}

// LookupGate uses gate; with none set it fails like an unexpected upstream.
func (f fakeAPI) LookupGate(ctx context.Context, in GateInput) (GateResult, error) {
	if f.gate == nil {
		return GateResult{}, errors.New("unexpected gate lookup")
	}
	return f.gate(ctx, in)
}

func (f fakeAPI) Store(ctx context.Context, in StoreInput) (StoreResult, error) {
	if f.storeIn != nil {
		return f.storeIn(ctx, in)
	}
	return f.store(ctx, in.Contract, in.Vectors, in.Body, in.Lang)
}

func (f fakeAPI) Get(ctx context.Context, ref, lang string) (string, RenderingInfo, bool, error) {
	return f.get(ctx, ref, lang)
}

type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuf) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func testHandler(api API) (http.Handler, *syncBuf) {
	buf := &syncBuf{}
	return NewHandler(api, testToken, log.New(buf, "", 0)), buf
}

func do(h http.Handler, method, path, body string, hdr map[string]string) *httptest.ResponseRecorder {
	var rd io.Reader
	if body != "" {
		rd = strings.NewReader(body)
	}
	req := httptest.NewRequest(method, path, rd)
	req.RemoteAddr = "127.0.0.1:5555"
	if method == http.MethodPost {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Authorization", "Bearer "+testToken)
	for k, v := range hdr {
		if v == "" {
			req.Header.Del(k)
		} else {
			req.Header.Set(k, v)
		}
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func wantError(t *testing.T, rec *httptest.ResponseRecorder, status int, code string) string {
	t.Helper()
	if rec.Code != status {
		t.Fatalf("status = %d, want %d, body %s", rec.Code, status, rec.Body)
	}
	var env struct {
		Error struct{ Code, Message string }
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatalf("error body is not json: %v: %s", err, rec.Body)
	}
	if env.Error.Code != code || env.Error.Message == "" {
		t.Fatalf("envelope = %s, want code %s", rec.Body, code)
	}
	return env.Error.Message
}

func checkHeaders(t *testing.T, rec *httptest.ResponseRecorder) {
	t.Helper()
	want := map[string]string{
		"Content-Type":           "application/json; charset=utf-8",
		"Cache-Control":          "no-store",
		"X-Content-Type-Options": "nosniff",
	}
	for k, v := range want {
		if got := rec.Header().Get(k); got != v {
			t.Errorf("%s = %q, want %q", k, got, v)
		}
	}
	if id := rec.Header().Get("X-Request-Id"); len(id) != 16 {
		t.Errorf("X-Request-Id = %q, want 16 hex chars", id)
	}
}

func okAPI() fakeAPI {
	return fakeAPI{
		lookup: func(context.Context, contract.Contract, string) (LookupResult, error) {
			return LookupResult{Outcome: "none", Considered: []string{}}, nil
		},
		store: func(context.Context, contract.Contract, vector.Suite, []byte, string) (StoreResult, error) {
			return StoreResult{Key: "hmac/signature/validate@bc103e9a75b9", Created: true, Status: "verified", Version: 1, Behavior: "0123456789ab", Embedded: true}, nil
		},
		vecs: func(context.Context, string) (string, vector.Suite, error) {
			return "", nil, catalog.ErrNotFound
		},
		get: func(context.Context, string, string) (string, RenderingInfo, bool, error) {
			return "", RenderingInfo{}, false, catalog.ErrNotFound
		},
	}
}

func storeBody(body string) string {
	b, _ := json.Marshal(body)
	return `{"contract":` + contractJSON + `,"vectors":` + vectorsJSON + `,"body":` + string(b) + `}`
}

func TestHealthzNoAuth(t *testing.T) {
	h, _ := testHandler(okAPI())
	rec := do(h, "GET", "/healthz", "", map[string]string{"Authorization": ""})
	if rec.Code != 200 || strings.TrimSpace(rec.Body.String()) != `{"status":"ok"}` {
		t.Fatalf("got %d %s", rec.Code, rec.Body)
	}
	checkHeaders(t, rec)
}

func TestAuth(t *testing.T) {
	h, _ := testHandler(okAPI())
	cases := []struct{ name, auth string }{
		{"missing", ""},
		{"wrong", "Bearer " + strings.Repeat("x", len(testToken))},
		{"short", "Bearer abc"},
		{"long", "Bearer " + testToken + "extra"},
		{"basic scheme", "Basic " + testToken},
		{"no scheme", testToken},
		{"double space", "Bearer  " + testToken},
		{"basic upper", "BASIC " + testToken},
		{"empty token", "Bearer "},
	}
	for _, tc := range cases {
		for _, p := range [][2]string{{"POST", "/v1/lookup"}, {"POST", "/v1/store"}, {"GET", "/v1/functions/x%40abc/go"}, {"GET", "/nope"}} {
			rec := do(h, p[0], p[1], `{}`, map[string]string{"Authorization": tc.auth})
			wantError(t, rec, 401, "unauthorized")
			if rec.Header().Get("WWW-Authenticate") != "Bearer" {
				t.Errorf("%s: WWW-Authenticate = %q", tc.name, rec.Header().Get("WWW-Authenticate"))
			}
			checkHeaders(t, rec)
			if strings.Contains(rec.Body.String(), testToken) {
				t.Fatal("token in response")
			}
		}
	}
	for _, a := range []string{"Bearer " + testToken, "bearer " + testToken, "BEARER " + testToken, "Bearer\t" + testToken} {
		rec := do(h, "POST", "/v1/lookup", `{"contract":`+contractJSON+`}`, map[string]string{"Authorization": a})
		if rec.Code != 200 {
			t.Fatalf("correct token %q: %d %s", a[:7], rec.Code, rec.Body)
		}
	}
}

type failReader struct{ t *testing.T }

func (f failReader) Read([]byte) (int, error) {
	f.t.Error("request body was read")
	return 0, io.EOF
}

func TestUnauthenticatedBodyNotRead(t *testing.T) {
	h, _ := testHandler(okAPI())
	req := httptest.NewRequest("POST", "/v1/store", failReader{t})
	req.ContentLength = 10 << 20
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	wantError(t, rec, 401, "unauthorized")
}

func TestChunkedOversizeBody(t *testing.T) {
	h, _ := testHandler(okAPI())
	req := httptest.NewRequest("POST", "/v1/store", io.LimitReader(zeroReader{}, 5<<20))
	req.ContentLength = -1
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+testToken)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	wantError(t, rec, 413, "invalid_request")
}

type zeroReader struct{}

func (zeroReader) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = 'a'
	}
	return len(p), nil
}

func TestAllowHeaderOn405(t *testing.T) {
	h, _ := testHandler(okAPI())
	for path, method := range map[string]string{"/v1/lookup": "POST", "/v1/store": "POST", "/healthz": "GET", "/v1/functions/a%40aaaaaaaaaaaa/go": "GET"} {
		verb := "PUT"
		rec := do(h, verb, path, "{}", nil)
		wantError(t, rec, 405, "invalid_request")
		if rec.Header().Get("Allow") != method {
			t.Errorf("%s: Allow = %q, want %q", path, rec.Header().Get("Allow"), method)
		}
	}
	rec := do(h, "PUT", "/v1/lookup", "{}", map[string]string{"Authorization": ""})
	wantError(t, rec, 401, "unauthorized")
	if rec.Header().Get("Allow") != "" {
		t.Error("Allow on 401")
	}
	if got := do(h, "GET", "/nope", "", nil).Header().Get("Allow"); got != "" {
		t.Errorf("Allow on 404 = %q", got)
	}
}

func TestUnmatchedRouteLogsMethod(t *testing.T) {
	h, logs := testHandler(okAPI())
	do(h, "GET", "/unknown/"+marker, "", nil)
	do(h, "PUT", "/v1/lookup", "{}", nil)
	do(h, "BREW", "/x", "", map[string]string{"Authorization": ""})
	out := logs.String()
	for _, want := range []string{"GET - 404 ", "PUT - 405 ", "OTHER - 401 "} {
		if !strings.Contains(out, want) {
			t.Errorf("log missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, marker) || strings.Contains(out, "BREW") {
		t.Errorf("log leaks:\n%s", out)
	}
}

func TestGetKeyRejectsBadText(t *testing.T) {
	called := false
	api := okAPI()
	api.get = func(_ context.Context, ref string, _ string) (string, RenderingInfo, bool, error) {
		called = true
		return "", RenderingInfo{}, false, fmt.Errorf("resolve key: %w", catalog.ErrNotFound)
	}
	h, _ := testHandler(api)
	long := strings.Repeat("a", 513-len("@aaaaaaaaaaaa")) + "@aaaaaaaaaaaa"
	if len(long) != 513 {
		t.Fatal("fixture length")
	}
	for name, p := range map[string]string{
		"nul": "/v1/functions/a%00b%40aaaaaaaaaaaa/go", "invalid utf8": "/v1/functions/a%FFb%40aaaaaaaaaaaa/go",
		"newline": "/v1/functions/a%0Ab%40aaaaaaaaaaaa/go", "del": "/v1/functions/a%7Fb%40aaaaaaaaaaaa/go",
		"c1": "/v1/functions/a%C2%85b%40aaaaaaaaaaaa/go", "513 bytes": "/v1/functions/" + long + "/go",
	} {
		rec := do(h, "GET", p, "", nil)
		wantError(t, rec, 400, "invalid_request")
		if called {
			t.Fatalf("%s reached the service", name)
		}
	}
	ok := strings.Repeat("a", 512-len("@aaaaaaaaaaaa")) + "@aaaaaaaaaaaa"
	if rec := do(h, "GET", "/v1/functions/"+ok+"/go", "", nil); rec.Code != 404 || !called {
		t.Fatalf("512 byte key: %d %s", rec.Code, rec.Body)
	}
}

func TestClientCancelNotUpstream(t *testing.T) {
	api := okAPI()
	api.lookup = func(ctx context.Context, _ contract.Contract, _ string) (LookupResult, error) {
		return LookupResult{}, fmt.Errorf("lookup: %w", ctx.Err())
	}
	h, logs := testHandler(api)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	req := httptest.NewRequest("POST", "/v1/lookup", strings.NewReader(`{"contract":`+contractJSON+`}`)).WithContext(ctx)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+testToken)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Body.Len() != 0 {
		t.Fatalf("wrote a body: %s", rec.Body)
	}
	if out := logs.String(); !strings.Contains(out, "POST /v1/lookup 499 ") || !strings.Contains(out, "class=canceled") || strings.Contains(out, "502") {
		t.Fatalf("log %q", out)
	}
}

func TestDeadlineIsUpstreamTimeout(t *testing.T) {
	api := okAPI()
	api.lookup = func(context.Context, contract.Contract, string) (LookupResult, error) {
		return LookupResult{}, fmt.Errorf("x: %w", context.DeadlineExceeded)
	}
	h, logs := testHandler(api)
	wantError(t, do(h, "POST", "/v1/lookup", `{"contract":`+contractJSON+`}`, nil), 502, "upstream")
	if !strings.Contains(logs.String(), "class=upstream:timeout") {
		t.Fatalf("log %q", logs.String())
	}
}

func TestLookupSuccess(t *testing.T) {
	c := contract.Contract{Verb: "validate", Object: "Hmac.Signature", Inputs: []contract.Param{{Name: "s", Type: "string"}}, Outputs: []string{"bool"}}
	ver := time.Date(2026, 10, 24, 12, 30, 0, 0, time.FixedZone("x", 3600))
	api := okAPI()
	var got contract.Contract
	api.lookup = func(_ context.Context, in contract.Contract, _ string) (LookupResult, error) {
		got = in
		return LookupResult{
			Outcome: "exact", Key: "hmac/signature/validate@bc103e9a75b9", Contract: &c,
			Rendering: &RenderingInfo{Lang: "go", Version: 2, Body: "package main", BehaviorHash: "bh", ContentHash: "ch", VerifiedAt: ver},
		}, nil
	}
	h, _ := testHandler(api)
	rec := do(h, "POST", "/v1/lookup", `{"contract":`+contractJSON+`}`, nil)
	if rec.Code != 200 {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	checkHeaders(t, rec)
	if got.Verb != "validate" {
		t.Fatalf("service got %+v", got)
	}
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	r := out["rendering"].(map[string]any)
	want := map[string]any{"lang": "go", "version": float64(2), "body": "package main", "behavior_hash": "bh", "content_hash": "ch", "verified_at": "2026-10-24T11:30:00Z"}
	for k, v := range want {
		if r[k] != v {
			t.Errorf("rendering[%s] = %v, want %v", k, r[k], v)
		}
	}
	if out["outcome"] != "exact" || out["key"] != "hmac/signature/validate@bc103e9a75b9" || out["eligible"] != true {
		t.Fatalf("got %v", out)
	}
	if cons, ok := out["considered"].([]any); !ok || len(cons) != 0 {
		t.Fatalf("considered = %v, want []", out["considered"])
	}
	ct := out["contract"].(map[string]any)
	for _, k := range []string{"effects", "traits", "failures"} {
		if _, ok := ct[k].([]any); !ok {
			t.Errorf("contract[%s] = %v, want array", k, ct[k])
		}
	}
}

func TestLookupNoneAndNullRendering(t *testing.T) {
	api := okAPI()
	api.lookup = func(context.Context, contract.Contract, string) (LookupResult, error) {
		return LookupResult{Outcome: "none", Considered: []string{"a/b@aaaaaaaaaaaa"}}, nil
	}
	h, _ := testHandler(api)
	rec := do(h, "POST", "/v1/lookup", `{"contract":`+contractJSON+`}`, nil)
	var out map[string]any
	json.Unmarshal(rec.Body.Bytes(), &out)
	if out["outcome"] != "none" || out["rendering"] != nil || out["contract"] != nil || out["key"] != nil {
		t.Fatalf("got %s", rec.Body)
	}
	if _, ok := out["rendering"]; !ok {
		t.Fatal("rendering key missing, want null")
	}
	// the legacy mode never considers candidates: always []
	if c := out["considered"].([]any); len(c) != 0 {
		t.Fatalf("considered %v", c)
	}
	c := contract.Contract{Verb: "validate", Object: "Hmac.Signature", Inputs: []contract.Param{{Name: "s", Type: "string"}}, Outputs: []string{"bool"}}
	api.lookup = func(context.Context, contract.Contract, string) (LookupResult, error) {
		return LookupResult{Outcome: "exact", Key: "k@aaaaaaaaaaaa", Contract: &c}, nil
	}
	h, _ = testHandler(api)
	rec = do(h, "POST", "/v1/lookup", `{"contract":`+contractJSON+`}`, nil)
	out = nil
	json.Unmarshal(rec.Body.Bytes(), &out)
	if v, ok := out["rendering"]; !ok || v != nil || out["outcome"] != "exact" {
		t.Fatalf("got %s", rec.Body)
	}
}

func TestLookupEligibleFalseWithEffects(t *testing.T) {
	h, _ := testHandler(okAPI())
	withFx := strings.Replace(contractJSON, `"effects":[]`, `"effects":["network"]`, 1)
	rec := do(h, "POST", "/v1/lookup", `{"contract":`+withFx+`}`, nil)
	var out map[string]any
	json.Unmarshal(rec.Body.Bytes(), &out)
	if rec.Code != 200 || out["eligible"] != false {
		t.Fatalf("got %d %s", rec.Code, rec.Body)
	}
	c := contract.Contract{Verb: "validate", Object: "Hmac.Signature", Inputs: []contract.Param{{Name: "s", Type: "string"}}, Outputs: []string{"bool"}, Effects: []string{"fs"}}
	api := okAPI()
	api.lookup = func(context.Context, contract.Contract, string) (LookupResult, error) {
		return LookupResult{Outcome: "exact", Key: "k@aaaaaaaaaaaa", Contract: &c}, nil
	}
	h, _ = testHandler(api)
	rec = do(h, "POST", "/v1/lookup", `{"contract":`+contractJSON+`}`, nil)
	out = nil
	json.Unmarshal(rec.Body.Bytes(), &out)
	if out["eligible"] != false {
		t.Fatalf("stored effects: got %s", rec.Body)
	}
}

func TestStoreSuccessAndCandidate(t *testing.T) {
	api := okAPI()
	var gotBody string
	var gotVectors int
	api.store = func(_ context.Context, _ contract.Contract, s vector.Suite, b []byte, _ string) (StoreResult, error) {
		gotBody, gotVectors = string(b), len(s)
		return StoreResult{Key: "k@bc103e9a75b9", Created: true, Status: "verified", Version: 3, Behavior: "0123456789ab", Embedded: true, Served: true}, nil
	}
	h, _ := testHandler(api)
	rec := do(h, "POST", "/v1/store", storeBody("package main\nfunc Run() {}"), nil)
	if rec.Code != 200 {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	checkHeaders(t, rec)
	if gotBody != "package main\nfunc Run() {}" || gotVectors != 1 {
		t.Fatalf("service got body %q vectors %d", gotBody, gotVectors)
	}
	var out map[string]any
	json.Unmarshal(rec.Body.Bytes(), &out)
	want := map[string]any{"key": "k@bc103e9a75b9", "created": true, "status": "verified", "version": float64(3), "behavior": "0123456789ab", "embedded": true, "reused": false, "served": true}
	for k, v := range want {
		if out[k] != v {
			t.Errorf("%s = %v, want %v", k, out[k], v)
		}
	}
	if f, ok := out["failures"].([]any); !ok || len(f) != 0 {
		t.Fatalf("failures = %v, want []", out["failures"])
	}
	api.store = func(context.Context, contract.Contract, vector.Suite, []byte, string) (StoreResult, error) {
		return StoreResult{Key: "k@bc103e9a75b9", Status: "candidate", Version: 4, Failures: []FailureInfo{{Vector: "v1", Expected: "true", Actual: "false"}}}, nil
	}
	h, _ = testHandler(api)
	rec = do(h, "POST", "/v1/store", storeBody("x"), nil)
	out = nil
	json.Unmarshal(rec.Body.Bytes(), &out)
	fl := out["failures"].([]any)
	if rec.Code != 200 || out["status"] != "candidate" || len(fl) != 1 {
		t.Fatalf("got %d %s", rec.Code, rec.Body)
	}
	if out["served"] != false {
		t.Fatalf("served = %v, want false", out["served"])
	}
	f0 := fl[0].(map[string]any)
	if f0["vector"] != "v1" || f0["expected"] != "true" || f0["actual"] != "false" {
		t.Fatalf("failure %v", f0)
	}
}

func TestErrorMapping(t *testing.T) {
	long := "main.go:1: " + strings.Repeat("e", 3000)
	cases := []struct {
		name   string
		err    error
		status int
		code   string
		check  func(t *testing.T, rec *httptest.ResponseRecorder, msg string)
	}{
		{"invalid", fmt.Errorf("%w: contract: verb must not be empty", ErrInvalid), 400, "invalid_request", func(t *testing.T, _ *httptest.ResponseRecorder, msg string) {
			if msg != "contract: verb must not be empty" {
				t.Errorf("msg %q", msg)
			}
		}},
		{"vectors differ", fmt.Errorf("store vectors: %w", catalog.ErrVectorsExist), 409, "conflict", nil},
		{"suite changed", fmt.Errorf("verify: %w", catalog.ErrSuiteChanged), 409, "conflict", func(t *testing.T, _ *httptest.ResponseRecorder, msg string) {
			if msg != "stored vectors changed during verification; retry" {
				t.Errorf("msg %q", msg)
			}
		}},
		{"busy", ErrBusy, 429, "busy", func(t *testing.T, rec *httptest.ResponseRecorder, _ string) {
			if rec.Header().Get("Retry-After") != "30" {
				t.Errorf("Retry-After = %q", rec.Header().Get("Retry-After"))
			}
		}},
		{"not found", fmt.Errorf("x: %w", catalog.ErrNotFound), 404, "not_found", nil},
		{"matched function missing", fmt.Errorf("lookup candidate abc: %w", catalog.ErrMatchedMissing), 500, "internal", func(t *testing.T, _ *httptest.ResponseRecorder, msg string) {
			if msg != "internal error" {
				t.Errorf("msg %q", msg)
			}
		}},
		{"embedder", fmt.Errorf("x %s: %w", marker, catalog.ErrEmbedder), 502, "upstream", nil},
		{"timeout", fmt.Errorf("verify: run sandbox: %w", sandbox.ErrTimeout), 502, "upstream", nil},
		{"too large", fmt.Errorf("verify: %w", sandbox.ErrOutputTooLarge), 502, "upstream", nil},
		{"podman", errors.New("podman error: " + marker), 502, "upstream", nil},
		{"db", errors.New("select function: dial tcp " + marker), 502, "upstream", nil},
		{"deadline", context.DeadlineExceeded, 502, "upstream", nil},
		{"compile", fmt.Errorf("verify: run sandbox: %w: %s", sandbox.ErrCompile, "main.go:3:1: syntax\x1b[31m error\r\nsecond\tline\x00"), 400, "invalid_request", func(t *testing.T, _ *httptest.ResponseRecorder, msg string) {
			if msg != "body failed to compile: main.go:3:1: syntax[31m error\nsecond\tline" {
				t.Errorf("msg %q", msg)
			}
		}},
		{"compile capped", fmt.Errorf("%w: %s", sandbox.ErrCompile, long), 400, "invalid_request", func(t *testing.T, _ *httptest.ResponseRecorder, msg string) {
			prefix := "body failed to compile: "
			if !strings.HasPrefix(msg, prefix) || len(msg)-len(prefix) != 2048 {
				t.Errorf("message length %d", len(msg))
			}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			api := okAPI()
			api.store = func(context.Context, contract.Contract, vector.Suite, []byte, string) (StoreResult, error) {
				return StoreResult{}, tc.err
			}
			api.lookup = func(context.Context, contract.Contract, string) (LookupResult, error) {
				return LookupResult{}, tc.err
			}
			h, logs := testHandler(api)
			for _, p := range [][2]string{{"/v1/store", storeBody("x")}, {"/v1/lookup", `{"contract":` + contractJSON + `}`}} {
				rec := do(h, "POST", p[0], p[1], nil)
				msg := wantError(t, rec, tc.status, tc.code)
				checkHeaders(t, rec)
				if tc.status == 502 && msg != "upstream failure" {
					t.Errorf("message %q, want generic", msg)
				}
				if tc.check != nil {
					tc.check(t, rec, msg)
				}
				for _, bad := range []string{marker, testToken, "package main"} {
					if tc.status >= 500 && strings.Contains(rec.Body.String(), bad) {
						t.Errorf("response leaks %q", bad)
					}
					if strings.Contains(logs.String(), bad) {
						t.Errorf("log leaks %q", bad)
					}
				}
			}
		})
	}
}

func TestPanicRecovered(t *testing.T) {
	api := okAPI()
	api.lookup = func(context.Context, contract.Contract, string) (LookupResult, error) { panic(marker) }
	h, logs := testHandler(api)
	rec := do(h, "POST", "/v1/lookup", `{"contract":`+contractJSON+`}`, nil)
	msg := wantError(t, rec, 500, "internal")
	checkHeaders(t, rec)
	if strings.Contains(msg, marker) || strings.Contains(rec.Body.String(), "goroutine") {
		t.Fatalf("leak: %s", rec.Body)
	}
	if !strings.Contains(logs.String(), "500") || strings.Contains(logs.String(), marker) {
		t.Fatalf("log %q", logs.String())
	}
}

func TestPanicLogsStackWithoutRequestData(t *testing.T) {
	api := okAPI()
	api.lookup = func(context.Context, contract.Contract, string) (LookupResult, error) { panic("boom " + marker) }
	h, logs := testHandler(api)
	rec := do(h, "POST", "/v1/lookup", `{"contract":`+contractJSON+`}`, nil)
	wantError(t, rec, 500, "internal")
	id := rec.Header().Get("X-Request-Id")
	out := logs.String()
	for _, want := range []string{"panic id=" + id, "route=POST /v1/lookup", "goroutine", "TestPanicLogsStackWithoutRequestData"} {
		if !strings.Contains(out, want) {
			t.Errorf("log missing %q:\n%s", want, out)
		}
	}
	for _, bad := range []string{marker, "Hmac.Signature", testToken} {
		if strings.Contains(out, bad) {
			t.Errorf("log leaks %q", bad)
		}
	}
}

func TestGetVectors(t *testing.T) {
	api := okAPI()
	var refs []string
	suite := vector.Suite{{Name: "a", Category: "happy", Input: []json.RawMessage{json.RawMessage(`"x"`)}, Expect: vector.Expect{Output: []json.RawMessage{json.RawMessage(`true`)}}}}
	api.vecs = func(_ context.Context, ref string) (string, vector.Suite, error) {
		refs = append(refs, ref)
		switch ref {
		case "http/request/retry@2199fcd9ca20":
			return ref, suite, nil
		case "bad":
			return "", nil, fmt.Errorf("%w: key must be 64 hex characters or path@hash-prefix", ErrInvalid)
		}
		return "", nil, fmt.Errorf("vectors: %w", catalog.ErrNotFound)
	}
	h, logs := testHandler(api)
	rec := do(h, "GET", "/v1/functions/http%2Frequest%2Fretry%402199fcd9ca20/vectors", "", nil)
	if rec.Code != 200 {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	checkHeaders(t, rec)
	var out struct {
		Key     string
		Vectors vector.Suite
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || out.Key != "http/request/retry@2199fcd9ca20" || !reflect.DeepEqual(out.Vectors, suite) {
		t.Fatalf("body %s, %v", rec.Body, err)
	}
	if !strings.Contains(logs.String(), "GET /v1/functions/{key}/vectors 200") {
		t.Errorf("log %q", logs.String())
	}
	wantError(t, do(h, "GET", "/v1/functions/nope%402199fcd9ca20/vectors", "", nil), 404, "not_found")
	wantError(t, do(h, "GET", "/v1/functions/bad/vectors", "", nil), 400, "invalid_request")
	wantError(t, do(h, "GET", "/v1/functions/http%252Frequest%402199fcd9ca20/vectors", "", nil), 400, "invalid_request")
	wantError(t, do(h, "GET", "/v1/functions/a%00b%40aaaaaaaaaaaa/vectors", "", nil), 400, "invalid_request")
	rec = do(h, "GET", "/v1/functions/http%2Frequest%2Fretry%402199fcd9ca20/vectors", "", map[string]string{"Authorization": ""})
	wantError(t, rec, 401, "unauthorized")
	wantError(t, do(h, "POST", "/v1/functions/a%40aaaaaaaaaaaa/vectors", "{}", nil), 405, "invalid_request")
}

func TestRequestValidation(t *testing.T) {
	h, _ := testHandler(okAPI())
	cases := []struct {
		name, path, body string
		hdr              map[string]string
		status           int
	}{
		{"unknown top field", "/v1/lookup", `{"contract":` + contractJSON + `,"extra":1}`, nil, 400},
		{"unknown contract field", "/v1/lookup", `{"contract":{"verb":"v","bogus":1}}`, nil, 400},
		{"trailing data", "/v1/lookup", `{"contract":` + contractJSON + `} {}`, nil, 400},
		{"trailing garbage", "/v1/lookup", `{"contract":` + contractJSON + `}x`, nil, 400},
		{"missing contract", "/v1/lookup", `{}`, nil, 400},
		{"null contract", "/v1/lookup", `{"contract":null}`, nil, 400},
		{"invalid contract", "/v1/lookup", `{"contract":{"verb":"","object":"A"}}`, nil, 400},
		{"not json", "/v1/lookup", `nope`, nil, 400},
		{"empty body", "/v1/lookup", ``, nil, 400},
		{"store missing vectors", "/v1/store", `{"contract":` + contractJSON + `,"body":"x"}`, nil, 400},
		{"store missing body", "/v1/store", `{"contract":` + contractJSON + `,"vectors":` + vectorsJSON + `}`, nil, 400},
		{"store body not string", "/v1/store", `{"contract":` + contractJSON + `,"vectors":` + vectorsJSON + `,"body":5}`, nil, 400},
		{"store bad vectors", "/v1/store", `{"contract":` + contractJSON + `,"vectors":[{"name":"a","bogus":1}],"body":"x"}`, nil, 400},
		{"store missing contract", "/v1/store", `{"vectors":` + vectorsJSON + `,"body":"x"}`, nil, 400},
		{"wrong content type", "/v1/lookup", `{"contract":` + contractJSON + `}`, map[string]string{"Content-Type": "text/plain"}, 415},
		{"form content type", "/v1/store", storeBody("x"), map[string]string{"Content-Type": "application/x-www-form-urlencoded"}, 415},
		{"no content type", "/v1/lookup", `{"contract":` + contractJSON + `}`, map[string]string{"Content-Type": ""}, 415},
		{"json subtype", "/v1/lookup", `{"contract":` + contractJSON + `}`, map[string]string{"Content-Type": "application/jsonx"}, 415},
		{"charset utf-8", "/v1/lookup", `{"contract":` + contractJSON + `}`, map[string]string{"Content-Type": "application/json; charset=utf-8"}, 200},
		{"charset other", "/v1/lookup", `{"contract":` + contractJSON + `}`, map[string]string{"Content-Type": "application/json; charset=latin1"}, 415},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := do(h, "POST", tc.path, tc.body, tc.hdr)
			checkHeaders(t, rec)
			if tc.status == 200 {
				if rec.Code != 200 {
					t.Fatalf("%d %s", rec.Code, rec.Body)
				}
				return
			}
			wantError(t, rec, tc.status, "invalid_request")
		})
	}
}

func TestOversizeBody(t *testing.T) {
	h, _ := testHandler(okAPI())
	pad := strings.Repeat("a", MaxBodyBytes)
	rec := do(h, "POST", "/v1/store", storeBody(pad), nil)
	wantError(t, rec, 413, "invalid_request")
	checkHeaders(t, rec)
	exact := `{"contract":` + contractJSON + `,"vectors":` + vectorsJSON + `,"body":"`
	rest := MaxBodyBytes + 1 - len(exact) - 2
	rec = do(h, "POST", "/v1/store", exact+strings.Repeat("a", rest)+`"}`, nil)
	wantError(t, rec, 413, "invalid_request")
}

func TestGetKey(t *testing.T) {
	ver := time.Date(2026, 10, 24, 12, 0, 0, 0, time.UTC)
	api := okAPI()
	var refs []string
	api.get = func(_ context.Context, ref string, _ string) (string, RenderingInfo, bool, error) {
		refs = append(refs, ref)
		switch ref {
		case "http/request/retry@2199fcd9ca20", strings.Repeat("a", 64):
			return "http/request/retry@2199fcd9ca20", RenderingInfo{Lang: "go", Version: 1, Body: "b", BehaviorHash: "bh", ContentHash: "ch", VerifiedAt: ver}, true, nil
		case "norendering@2199fcd9ca20":
			return "norendering@2199fcd9ca20", RenderingInfo{}, false, nil
		case "amb@2199fcd9ca20":
			return "", RenderingInfo{}, false, fmt.Errorf("%w: ambiguous key", ErrInvalid)
		case "bad":
			return "", RenderingInfo{}, false, fmt.Errorf("%w: key must be 64 hex characters or path@hash-prefix", ErrInvalid)
		}
		return "", RenderingInfo{}, false, fmt.Errorf("resolve key: %w", catalog.ErrNotFound)
	}
	h, _ := testHandler(api)
	for _, p := range []string{
		"/v1/functions/http%2Frequest%2Fretry%402199fcd9ca20/go",
		"/v1/functions/http/request/retry@2199fcd9ca20/go",
		"/v1/functions/" + strings.Repeat("a", 64) + "/go",
	} {
		rec := do(h, "GET", p, "", nil)
		if rec.Code != 200 {
			t.Fatalf("%s: %d %s", p, rec.Code, rec.Body)
		}
		checkHeaders(t, rec)
		var out struct {
			Key       string
			Rendering map[string]any
		}
		json.Unmarshal(rec.Body.Bytes(), &out)
		if out.Key != "http/request/retry@2199fcd9ca20" || out.Rendering["verified_at"] != "2026-10-24T12:00:00Z" || out.Rendering["body"] != "b" {
			t.Fatalf("%s: %s", p, rec.Body)
		}
	}
	if refs[0] != "http/request/retry@2199fcd9ca20" {
		t.Fatalf("service saw ref %q", refs[0])
	}
	errs := []struct {
		path   string
		status int
		code   string
	}{
		{"/v1/functions/norendering%402199fcd9ca20/go", 404, "not_found"},
		{"/v1/functions/unknown%402199fcd9ca20/go", 404, "not_found"},
		{"/v1/functions/amb%402199fcd9ca20/go", 400, "invalid_request"},
		{"/v1/functions/bad/go", 400, "invalid_request"},
		{"/v1/functions/http%252Frequest%252Fretry%25402199fcd9ca20/go", 400, "invalid_request"},
		{"/v1/functions/http%2Frequest%2Fretry%402199fcd9ca20", 400, "invalid_request"},
		{"/v1/functions/http%2Frequest%2Fretry%402199fcd9ca20/cobol", 400, "invalid_request"},
		{"/v1/functions//go", 400, "invalid_request"},
		{"/v1/functions/", 400, "invalid_request"},
	}
	n := len(refs)
	for _, tc := range errs {
		rec := do(h, "GET", tc.path, "", nil)
		if rec.Code == 301 || rec.Code == 307 {
			continue
		}
		wantError(t, rec, tc.status, tc.code)
		checkHeaders(t, rec)
	}
	for _, r := range refs[n:] {
		if strings.Contains(r, "%") {
			t.Errorf("service called with %q", r)
		}
	}
	rec := do(h, "GET", "/v1/functions/http%252Frequest%402199fcd9ca20/go", "", nil)
	wantError(t, rec, 400, "invalid_request")
}

func TestUnknownRouteAndMethod(t *testing.T) {
	h, _ := testHandler(okAPI())
	checkHeaders(t, do(h, "GET", "/nope", "", nil))
	wantError(t, do(h, "GET", "/nope", "", nil), 404, "not_found")
	rec := do(h, "GET", "/v1/lookup", "", nil)
	wantError(t, rec, 405, "invalid_request")
	checkHeaders(t, rec)
	wantError(t, do(h, "POST", "/v1/functions/a%40aaaaaaaaaaaa/go", "{}", nil), 405, "invalid_request")
	wantError(t, do(h, "DELETE", "/healthz", "", nil), 405, "invalid_request")
}

func TestLogLines(t *testing.T) {
	api := okAPI()
	api.get = func(context.Context, string, string) (string, RenderingInfo, bool, error) {
		return "", RenderingInfo{}, false, fmt.Errorf("resolve key: %w", catalog.ErrNotFound)
	}
	h, logs := testHandler(api)
	do(h, "GET", "/healthz", "", nil)
	do(h, "POST", "/v1/lookup", `{"contract":`+contractJSON+`,"zzz":"`+marker+`"}`, nil)
	do(h, "POST", "/v1/store", storeBody(marker), nil)
	do(h, "GET", "/v1/functions/secretpath%40aaaaaaaaaaaa/go", "", nil)
	do(h, "GET", "/v1/functions/"+strings.Repeat("a", 64)+"/go", "", map[string]string{"Authorization": "Bearer " + marker})
	do(h, "GET", "/unknown/"+marker, "", nil)
	out := logs.String()
	for _, bad := range []string{marker, testToken, "secretpath", strings.Repeat("a", 64), "Hmac.Signature", "package main"} {
		if strings.Contains(out, bad) {
			t.Errorf("log contains %q:\n%s", bad, out)
		}
	}
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if len(lines) != 6 {
		t.Fatalf("got %d log lines:\n%s", len(lines), out)
	}
	for _, want := range []string{"GET /healthz 200 ", "POST /v1/lookup 400 ", "POST /v1/store 200 ", "GET /v1/functions/{key}/{lang} 404 ", "GET /v1/functions/{key}/{lang} 401 "} {
		if !strings.Contains(out, want) {
			t.Errorf("log missing %q:\n%s", want, out)
		}
	}
	if !strings.Contains(lines[0], "127.0.0.1:5555") {
		t.Errorf("remote missing: %s", lines[0])
	}
}

func TestReadToken(t *testing.T) {
	dir := t.TempDir()
	write := func(name, content string, mode os.FileMode) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(content), mode); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(p, mode); err != nil {
			t.Fatal(err)
		}
		return p
	}
	if tok, err := ReadToken(write("crlf", testToken+"\r\n", 0o600)); err != nil || tok != testToken {
		t.Fatalf("crlf: %q %v", tok, err)
	}
	good := write("good", testToken+"\n", 0o640)
	tok, err := ReadToken(good)
	if err != nil || tok != testToken {
		t.Fatalf("good: %q %v", tok, err)
	}
	if _, err := ReadToken(write("owner", testToken, 0o600)); err != nil {
		t.Fatalf("0600: %v", err)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(good, link); err != nil {
		t.Fatal(err)
	}
	bad := map[string]string{
		"missing":  filepath.Join(dir, "absent"),
		"empty":    write("empty", "", 0o600),
		"blank":    write("blank", " \n\t\n", 0o600),
		"short":    write("short", strings.Repeat("a", 31)+"\n", 0o600),
		"world":    write("world", testToken, 0o644),
		"world-w":  write("worldw", testToken, 0o602),
		"symlink":  link,
		"dir":      dir,
		"emptyarg": "",
	}
	for name, p := range bad {
		_, err := ReadToken(p)
		if err == nil {
			t.Errorf("%s: want error", name)
			continue
		}
		if strings.Contains(err.Error(), testToken) {
			t.Errorf("%s: error leaks token", name)
		}
	}
}

func TestCheckListenAddr(t *testing.T) {
	ok := []string{"127.0.0.1:8085", "127.1.2.3:80", "[::1]:8085"}
	for _, a := range ok {
		if err := CheckListenAddr(a, false); err != nil {
			t.Errorf("%s: %v", a, err)
		}
	}
	bad := []string{"", "0.0.0.0:8085", ":8085", "localhost:8085", "10.20.1.1:8085", "[::]:8085", "127.0.0.1", "127.0.0.1:", "127.0.0.1:abc", "127.0.0.1:0", "127.0.0.1:70000", "127.0.0.1:-1", "[::1%lo0]:80", "example.com:80"}
	for _, a := range bad {
		if err := CheckListenAddr(a, false); err == nil {
			t.Errorf("%q: want error", a)
		}
	}
	for _, a := range []string{"0.0.0.0:8085", "10.20.1.1:8085", "localhost:8085"} {
		if err := CheckListenAddr(a, true); err != nil {
			t.Errorf("%s allowed: %v", a, err)
		}
	}
	for _, a := range []string{"", "10.20.1.1", "10.20.1.1:abc"} {
		if err := CheckListenAddr(a, true); err == nil {
			t.Errorf("%q allowed: want error", a)
		}
	}
}

func TestServeGracefulShutdown(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	api := okAPI()
	api.lookup = func(context.Context, contract.Contract, string) (LookupResult, error) {
		close(started)
		<-release
		return LookupResult{Outcome: "none", Considered: []string{}}, nil
	}
	h, _ := testHandler(api)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- Serve(ctx, ln, h, log.New(io.Discard, "", 0)) }()

	type result struct {
		code int
		err  error
	}
	res := make(chan result, 1)
	go func() {
		req, _ := http.NewRequest("POST", "http://"+ln.Addr().String()+"/v1/lookup", strings.NewReader(`{"contract":`+contractJSON+`}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+testToken)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			res <- result{err: err}
			return
		}
		defer resp.Body.Close()
		io.Copy(io.Discard, resp.Body)
		res <- result{code: resp.StatusCode}
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("request never reached the handler")
	}
	cancel()
	select {
	case err := <-done:
		t.Fatalf("Serve returned before the request finished: %v", err)
	case <-time.After(200 * time.Millisecond):
	}
	close(release)
	select {
	case r := <-res:
		if r.err != nil || r.code != 200 {
			t.Fatalf("in-flight request: %d %v", r.code, r.err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("request did not complete")
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Serve: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Serve did not return")
	}
	if _, err := http.Get("http://" + ln.Addr().String() + "/healthz"); err == nil {
		t.Fatal("listener still accepting")
	}
}

func TestServerLimits(t *testing.T) {
	h, _ := testHandler(okAPI())
	srv := NewServer(h)
	if srv.ReadHeaderTimeout != 5*time.Second || srv.ReadTimeout != 30*time.Second ||
		srv.WriteTimeout != 7*time.Minute || handlerTimeout != 6*time.Minute ||
		srv.WriteTimeout <= handlerTimeout || srv.IdleTimeout != 60*time.Second {
		t.Fatalf("timeouts %v %v %v %v", srv.ReadHeaderTimeout, srv.ReadTimeout, srv.WriteTimeout, srv.IdleTimeout)
	}
}

func TestServiceGet(t *testing.T) {
	st := newTestStore(t)
	c, _ := hmacFixture(t)
	hash := putVerified(t, st, c, "func Run() {}")
	svc := New(st, nil, nil, sandbox.Runner{})
	key, _ := c.Key()
	for _, ref := range []string{key.String(), hash} {
		got, r, found, err := svc.Get(context.Background(), ref, "go")
		if err != nil || !found || got != key.String() || r.Body != "func Run() {}" || r.Lang != "go" {
			t.Fatalf("%s: %q %+v %v %v", ref, got, r, found, err)
		}
	}
	other := otherContract("slugify")
	if _, _, err := st.Put(context.Background(), other); err != nil {
		t.Fatal(err)
	}
	ok2, _ := other.Key()
	got, _, found, err := svc.Get(context.Background(), ok2.String(), "go")
	if err != nil || found || got != ok2.String() {
		t.Fatalf("no rendering: %q %v %v", got, found, err)
	}
	_, _, _, err = svc.Get(context.Background(), "nothing/here@000000000000", "go")
	if !errors.Is(err, catalog.ErrNotFound) {
		t.Fatalf("unknown: %v", err)
	}
	for _, ref := range []string{"bad", "a@zz", "", "a@00000000000g"} {
		if _, _, _, err := svc.Get(context.Background(), ref, "go"); !errors.Is(err, ErrInvalid) {
			t.Errorf("%q: %v, want ErrInvalid", ref, err)
		}
	}
}

func TestStoreReusedField(t *testing.T) {
	api := okAPI()
	api.store = func(context.Context, contract.Contract, vector.Suite, []byte, string) (StoreResult, error) {
		return StoreResult{Key: "k@bc103e9a75b9", Status: "verified", Version: 3, Behavior: "0123456789ab", Reused: true}, nil
	}
	h, _ := testHandler(api)
	rec := do(h, "POST", "/v1/store", storeBody("x"), nil)
	var out map[string]any
	json.Unmarshal(rec.Body.Bytes(), &out)
	if rec.Code != 200 || out["reused"] != true || out["created"] != false {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
}

func TestDeepContractTypeIs400(t *testing.T) {
	deep := strings.Repeat("list<", 33) + "string" + strings.Repeat(">", 33)
	c := fmt.Sprintf(`{"verb":"validate","object":"Hmac.Signature","inputs":[{"name":"s","type":%q}],"outputs":["bool"],"effects":[],"traits":[],"failures":[]}`, deep)
	h, _ := testHandler(okAPI())
	for _, path := range []string{"/v1/lookup", "/v1/store"} {
		body := `{"contract":` + c + `,"vectors":` + vectorsJSON + `,"body":"x"}`
		if path == "/v1/lookup" {
			body = `{"contract":` + c + `}`
		}
		msg := wantError(t, do(h, "POST", path, body, nil), 400, "invalid_request")
		if !strings.Contains(msg, "nesting deeper than 32") {
			t.Errorf("%s message = %q", path, msg)
		}
	}
}

// namedAPI is a fakeAPI that also reports its language names.
type namedAPI struct {
	fakeAPI
	names []string
}

func (n namedAPI) LangNames() []string { return n.names }

func TestGetRouteLangSuffix(t *testing.T) {
	api := okAPI()
	var gotKey, gotLang string
	api.get = func(_ context.Context, ref, lang string) (string, RenderingInfo, bool, error) {
		gotKey, gotLang = ref, lang
		if lang == "go" {
			return "k@2199fcd9ca20", RenderingInfo{Lang: "go", Version: 1, Body: "b", VerifiedAt: time.Unix(0, 0)}, true, nil
		}
		return "k@2199fcd9ca20", RenderingInfo{}, false, nil
	}
	h, _ := testHandler(namedAPI{api, []string{"fake/x", "go", "postgres", "sql/postgres"}})
	if rec := do(h, "GET", "/v1/functions/k%402199fcd9ca20/go", "", nil); rec.Code != 200 || gotLang != "go" || gotKey != "k@2199fcd9ca20" {
		t.Fatalf("/go: %d %s lang %q key %q", rec.Code, rec.Body, gotLang, gotKey)
	}
	msg := wantError(t, do(h, "GET", "/v1/functions/k%402199fcd9ca20/fake/x", "", nil), 404, "not_found")
	if msg != "no verified fake/x rendering" || gotLang != "fake/x" || gotKey != "k@2199fcd9ca20" {
		t.Fatalf("/fake/x: %q lang %q key %q", msg, gotLang, gotKey)
	}
	wantError(t, do(h, "GET", "/v1/functions/k%402199fcd9ca20/sql/postgres", "", nil), 404, "not_found")
	if gotLang != "sql/postgres" || gotKey != "k@2199fcd9ca20" {
		t.Fatalf("longest suffix first: lang %q key %q", gotLang, gotKey)
	}
	msg = wantError(t, do(h, "GET", "/v1/functions/k%402199fcd9ca20/cobol", "", nil), 400, "invalid_request")
	if msg != "key must be path@prefix or a full hash, URL-encoded once, followed by /<lang> or /vectors" {
		t.Fatalf("message %q", msg)
	}
}

func TestGetRouteVectorsStillWorks(t *testing.T) {
	api := okAPI()
	api.vecs = func(_ context.Context, ref string) (string, vector.Suite, error) {
		return "k@2199fcd9ca20", vector.Suite{}, nil
	}
	h, logs := testHandler(namedAPI{api, []string{"go", "vectors2"}})
	if rec := do(h, "GET", "/v1/functions/k%402199fcd9ca20/vectors", "", nil); rec.Code != 200 {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	if !strings.Contains(logs.String(), "GET /v1/functions/{key}/vectors 200") {
		t.Fatalf("log %q", logs.String())
	}
}

func TestLangParamPlumbing(t *testing.T) {
	api := okAPI()
	var langs []string
	api.lookup = func(_ context.Context, _ contract.Contract, lang string) (LookupResult, error) {
		langs = append(langs, lang)
		return LookupResult{Outcome: "none"}, nil
	}
	api.store = func(_ context.Context, _ contract.Contract, _ vector.Suite, _ []byte, lang string) (StoreResult, error) {
		langs = append(langs, lang)
		return StoreResult{Key: "k@bc103e9a75b9", Status: "verified", Version: 1}, nil
	}
	h, _ := testHandler(api)
	lookupReq := func(extra string) string { return `{"contract":` + contractJSON + extra + `}` }
	do(h, "POST", "/v1/lookup", lookupReq(""), nil)
	do(h, "POST", "/v1/lookup", lookupReq(`,"lang":"rust"`), nil)
	do(h, "POST", "/v1/store", storeBody("b"), nil)
	do(h, "POST", "/v1/store", strings.Replace(storeBody("b"), `{"contract"`, `{"lang":"rust","contract"`, 1), nil)
	if got := strings.Join(langs, ","); got != "go,rust,go,rust" {
		t.Fatalf("langs %s", got)
	}
}

func TestStoreLangEmptyIs400(t *testing.T) {
	h, _ := testHandler(okAPI())
	body := strings.Replace(storeBody("b"), `{"contract"`, `{"lang":"","contract"`, 1)
	wantError(t, do(h, "POST", "/v1/store", body, nil), 400, "invalid_request")
	wantError(t, do(h, "POST", "/v1/lookup", `{"lang":"","contract":`+contractJSON+`}`, nil), 400, "invalid_request")
}

func TestStoreNoReferenceIs409(t *testing.T) {
	api := okAPI()
	api.store = func(context.Context, contract.Contract, vector.Suite, []byte, string) (StoreResult, error) {
		return StoreResult{}, fmt.Errorf("store: %w", verify.ErrNoReference)
	}
	h, logs := testHandler(api)
	msg := wantError(t, do(h, "POST", "/v1/store", storeBody("b"), nil), 409, "conflict")
	if msg != "function has no verified go rendering; store the go body first" || !strings.Contains(logs.String(), "class=conflict") {
		t.Fatalf("message %q log %q", msg, logs.String())
	}
}

const buildID = "0123456789abcdef0123456789abcdef"

func buildAPI() fakeAPI {
	api := okAPI()
	api.start = func(_ context.Context, ref, lang string) (BuildStart, error) {
		return BuildStart{ID: buildID, Key: "hmac/signature/validate@bc103e9a75b9", Lang: lang, Status: "queued"}, nil
	}
	api.status = func(_ context.Context, id string) (BuildInfo, error) {
		return BuildInfo{}, catalog.ErrNotFound
	}
	return api
}

func TestBuildRoute(t *testing.T) {
	api := buildAPI()
	var gotRef, gotLang string
	inner := api.start
	api.start = func(ctx context.Context, ref, lang string) (BuildStart, error) {
		gotRef, gotLang = ref, lang
		return inner(ctx, ref, lang)
	}
	h, logs := testHandler(api)
	rec := do(h, "POST", "/v1/build", `{"key":"hmac/signature/validate@bc103e9a75b9","lang":"python"}`, nil)
	if rec.Code != 202 || rec.Header().Get("Location") != "/v1/builds/"+buildID || gotRef != "hmac/signature/validate@bc103e9a75b9" || gotLang != "python" {
		t.Fatalf("202: %d %s loc %q", rec.Code, rec.Body, rec.Header().Get("Location"))
	}
	checkHeaders(t, rec)
	var got map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got["id"] != buildID || got["key"] != "hmac/signature/validate@bc103e9a75b9" || got["lang"] != "python" || got["status"] != "queued" || got["rendering"] != nil || len(got) != 5 {
		t.Fatalf("body %s", rec.Body)
	}
	if !strings.Contains(logs.String(), "POST /v1/build 202") || strings.Contains(logs.String(), buildID) || strings.Contains(logs.String(), "bc103e9a75b9") {
		t.Fatalf("log %q", logs.String())
	}

	api.start = func(context.Context, string, string) (BuildStart, error) {
		return BuildStart{Key: "k@bc103e9a75b9", Lang: "python", Status: "verified",
			Rendering: &RenderingInfo{Lang: "python", Version: 2, Body: "b", BehaviorHash: "bh", ContentHash: "ch", VerifiedAt: time.Unix(0, 0)}}, nil
	}
	h, _ = testHandler(api)
	rec = do(h, "POST", "/v1/build", `{"key":"k@bc103e9a75b9","lang":"python"}`, nil)
	if rec.Code != 200 || rec.Header().Get("Location") != "" {
		t.Fatalf("200: %d %s", rec.Code, rec.Body)
	}
	got = nil
	_ = json.Unmarshal(rec.Body.Bytes(), &got)
	r, _ := got["rendering"].(map[string]any)
	if v, present := got["id"]; !present || v != nil || got["status"] != "verified" || r["version"] != float64(2) || r["body"] != "b" || r["verified_at"] != "1970-01-01T00:00:00Z" {
		t.Fatalf("body %s", rec.Body)
	}
}

func TestBuildRouteRejects(t *testing.T) {
	h, _ := testHandler(buildAPI())
	for _, body := range []string{
		``, `{}`, `{"key":"k@bc103e9a75b9"}`, `{"lang":"python"}`, `{"key":"","lang":"python"}`, `{"key":"k@bc103e9a75b9","lang":""}`,
		`{"key":"k@bc103e9a75b9","lang":"python","extra":1}`, `{"key":1,"lang":"python"}`, `[]`, `{"key":"a","lang":"python"} {}`,
	} {
		wantError(t, do(h, "POST", "/v1/build", body, nil), 400, "invalid_request")
	}
	wantError(t, do(h, "POST", "/v1/build", `{"key":"k","lang":"python"}`, map[string]string{"Content-Type": "text/plain"}), 415, "invalid_request")
	wantError(t, do(h, "POST", "/v1/build", strings.Repeat(" ", MaxBodyBytes+1), nil), 413, "invalid_request")
	wantError(t, do(h, "POST", "/v1/build", `{}`, map[string]string{"Authorization": ""}), 401, "unauthorized")
	wantError(t, do(h, "POST", "/v1/build", `{}`, map[string]string{"Authorization": "Bearer wrong"}), 401, "unauthorized")
	rec := do(h, "GET", "/v1/build", "", nil)
	wantError(t, rec, 405, "invalid_request")
	if rec.Header().Get("Allow") != "POST" {
		t.Fatalf("Allow %q", rec.Header().Get("Allow"))
	}
}

func TestBuildRouteErrors(t *testing.T) {
	for _, tc := range []struct {
		err    error
		status int
		code   string
		msg    string
	}{
		{fmt.Errorf("%w: unknown language \"x\"", ErrInvalid), 400, "invalid_request", `unknown language "x"`},
		{fmt.Errorf("%w: ambiguous key", ErrInvalid), 400, "invalid_request", "ambiguous key"},
		{fmt.Errorf("x: %w", catalog.ErrNotFound), 404, "not_found", "not found"},
		{fmt.Errorf("x: %w", verify.ErrNoReference), 409, "conflict", "function has no verified go rendering to translate from"},
		{errBuildsBusy, 429, "busy", "too many builds queued, retry later"},
		{errBuildRunning, 409, "conflict", errBuildRunning.Error()},
		{errBuildsNotConfigured, 502, "upstream", "upstream failure"},
		{errors.New("dial tcp " + marker), 502, "upstream", "upstream failure"},
	} {
		api := buildAPI()
		err := tc.err
		api.start = func(context.Context, string, string) (BuildStart, error) { return BuildStart{}, err }
		h, logs := testHandler(api)
		rec := do(h, "POST", "/v1/build", `{"key":"k@bc103e9a75b9","lang":"python"}`, nil)
		if msg := wantError(t, rec, tc.status, tc.code); msg != tc.msg {
			t.Errorf("%v: message %q, want %q", tc.err, msg, tc.msg)
		}
		if tc.status == 429 && rec.Header().Get("Retry-After") != "30" {
			t.Errorf("Retry-After %q", rec.Header().Get("Retry-After"))
		}
		if strings.Contains(rec.Body.String(), marker) || strings.Contains(logs.String(), marker) {
			t.Errorf("marker leaked: %s %s", rec.Body, logs.String())
		}
		if errors.Is(tc.err, errBuildsNotConfigured) && !strings.Contains(logs.String(), "class=upstream:builds_not_configured") {
			t.Errorf("class missing: %s", logs.String())
		}
	}
}

func TestBuildStatusRoute(t *testing.T) {
	created := time.Date(2026, 10, 25, 1, 2, 3, 0, time.UTC)
	fin := created.Add(time.Minute)
	infos := map[string]BuildInfo{
		"q": {ID: buildID, Key: "k@bc103e9a75b9", Lang: "python", Status: "queued", CreatedAt: created},
		"f": {ID: buildID, Key: "k@bc103e9a75b9", Lang: "python", Status: "failed", Attempts: 4, ErrorClass: "attempts_exhausted", CreatedAt: created, FinishedAt: &fin},
		"v": {ID: buildID, Key: "k@bc103e9a75b9", Lang: "python", Status: "verified", Attempts: 2, CreatedAt: created, FinishedAt: &fin,
			Rendering: &RenderingInfo{Lang: "python", Version: 3, Body: "b", BehaviorHash: "bh", ContentHash: "ch", VerifiedAt: fin}},
	}
	var which string
	api := buildAPI()
	api.status = func(_ context.Context, id string) (BuildInfo, error) {
		if id != buildID {
			t.Errorf("id %q", id)
		}
		return infos[which], nil
	}
	h, logs := testHandler(api)
	get := func(w string) map[string]any {
		which = w
		rec := do(h, "GET", "/v1/builds/"+buildID, "", nil)
		if rec.Code != 200 {
			t.Fatalf("%s: %d %s", w, rec.Code, rec.Body)
		}
		checkHeaders(t, rec)
		var m map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil {
			t.Fatal(err)
		}
		if len(m) != 16 {
			t.Fatalf("%s: fields %s", w, rec.Body)
		}
		return m
	}
	m := get("q")
	if m["status"] != "queued" || m["attempts"] != float64(0) || m["error"] != nil || m["rendering"] != nil || m["finished_at"] != nil || m["created_at"] != "2026-10-25T01:02:03Z" || m["id"] != buildID {
		t.Fatalf("queued %v", m)
	}
	m = get("f")
	e, _ := m["error"].(map[string]any)
	if m["status"] != "failed" || e["class"] != "attempts_exhausted" || len(e) != 1 || m["rendering"] != nil || m["finished_at"] != "2026-10-25T01:03:03Z" || m["attempts"] != float64(4) {
		t.Fatalf("failed %v", m)
	}
	m = get("v")
	r, _ := m["rendering"].(map[string]any)
	if m["status"] != "verified" || m["error"] != nil || r["version"] != float64(3) || r["body"] != "b" {
		t.Fatalf("verified %v", m)
	}
	if !strings.Contains(logs.String(), "GET /v1/builds/{id} 200") || strings.Contains(logs.String(), buildID) {
		t.Fatalf("log %q", logs.String())
	}
}

func TestBuildStatusBadID400(t *testing.T) {
	api := buildAPI()
	api.status = func(context.Context, string) (BuildInfo, error) {
		t.Error("service called for a bad id")
		return BuildInfo{}, nil
	}
	h, _ := testHandler(api)
	for _, id := range []string{"abc", strings.ToUpper(buildID), buildID + "0", buildID[:31], "zz" + buildID[2:], "..%2f" + buildID[5:]} {
		wantError(t, do(h, "GET", "/v1/builds/"+id, "", nil), 400, "invalid_request")
	}
	wantError(t, do(h, "GET", "/v1/builds/", "", nil), 404, "not_found")
	wantError(t, do(h, "GET", "/v1/builds/"+buildID, "", map[string]string{"Authorization": ""}), 401, "unauthorized")
	rec := do(h, "POST", "/v1/builds/"+buildID, `{}`, nil)
	wantError(t, rec, 405, "invalid_request")
	if rec.Header().Get("Allow") != "GET" {
		t.Fatalf("Allow %q", rec.Header().Get("Allow"))
	}
}

func TestBuildStatusUnknown404(t *testing.T) {
	h, _ := testHandler(buildAPI())
	wantError(t, do(h, "GET", "/v1/builds/"+buildID, "", nil), 404, "not_found")
	api := buildAPI()
	api.status = func(context.Context, string) (BuildInfo, error) { return BuildInfo{}, errors.New("db " + marker) }
	h, _ = testHandler(api)
	rec := do(h, "GET", "/v1/builds/"+buildID, "", nil)
	wantError(t, rec, 502, "upstream")
	if strings.Contains(rec.Body.String(), marker) {
		t.Fatal("leak")
	}
}

func TestGetRouteEncodedLangAndKeyEndingInLang(t *testing.T) {
	api := okAPI()
	var gotKey, gotLang string
	var gets int
	api.get = func(_ context.Context, ref, lang string) (string, RenderingInfo, bool, error) {
		gets++
		gotKey, gotLang = ref, lang
		return "k@2199fcd9ca20", RenderingInfo{}, false, nil
	}
	h, _ := testHandler(namedAPI{api, []string{"go", "python", "sql/postgres", "vectors", "x/vectors"}})
	for _, tc := range []struct{ path, key, lang string }{
		{"/v1/functions/k%402199fcd9ca20/sql%2Fpostgres", "k@2199fcd9ca20", "sql/postgres"},
		{"/v1/functions/k%402199fcd9ca20/sql/postgres", "k@2199fcd9ca20", "sql/postgres"},
		{"/v1/functions/util/python%402199fcd9ca20/python", "util/python@2199fcd9ca20", "python"},
		{"/v1/functions/util%2Fpython%402199fcd9ca20/python", "util/python@2199fcd9ca20", "python"},
		{"/v1/functions/util/go%402199fcd9ca20/go", "util/go@2199fcd9ca20", "go"},
	} {
		gotKey, gotLang = "", ""
		wantError(t, do(h, "GET", tc.path, "", nil), 404, "not_found")
		if gotKey != tc.key || gotLang != tc.lang {
			t.Errorf("%s: key %q lang %q", tc.path, gotKey, gotLang)
		}
	}
	// a key whose path ends in a language name but has no language suffix is rejected
	gets = 0
	wantError(t, do(h, "GET", "/v1/functions/util/python%402199fcd9ca20", "", nil), 400, "invalid_request")
	// a language named vectors (or ending in /vectors) is never a rendering language
	var vkey string
	api.vecs = func(_ context.Context, ref string) (string, vector.Suite, error) {
		vkey = ref
		return ref, vector.Suite{}, nil
	}
	h, _ = testHandler(namedAPI{api, []string{"go", "vectors", "x/vectors"}})
	if names := h.(*handler).langNames(); len(names) != 1 || names[0] != "go" {
		t.Fatalf("language names %v", names)
	}
	for _, p := range []string{"/v1/functions/k%402199fcd9ca20/vectors", "/v1/functions/k%402199fcd9ca20/x/vectors"} {
		if rec := do(h, "GET", p, "", nil); rec.Code != 200 {
			t.Fatalf("%s: %d %s", p, rec.Code, rec.Body)
		}
	}
	if gets != 0 || vkey != "k@2199fcd9ca20/x" {
		t.Fatalf("get called %d times, last vectors key %q", gets, vkey)
	}
}

const (
	genKey    = "string/slug/slugify@bc103e9a75b9"
	digestHex = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
)

func genBody(extra string) string {
	return `{"contract":` + contractJSON + `,"lang":"go"` + extra + `}`
}

func genAPI(info GenerateStartInfo) (fakeAPI, *[]GenerateInput) {
	api := okAPI()
	var got []GenerateInput
	api.gen = func(_ context.Context, in GenerateInput) (GenerateStartInfo, error) {
		got = append(got, in)
		return info, nil
	}
	return api, &got
}

func decodeMap(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil {
		t.Fatalf("body is not json: %v: %s", err, rec.Body)
	}
	return m
}

func TestGenerateRoute202Location(t *testing.T) {
	for _, st := range []string{"queued", "running"} {
		api, got := genAPI(GenerateStartInfo{ID: buildID, Key: genKey, Lang: "go", Status: st, VectorsSource: "caller", Correlation: "gm-42/leaf-7"})
		h, logs := testHandler(api)
		rec := do(h, "POST", "/v1/generate", genBody(`,"vectors":`+vectorsJSON+`,"correlation":"gm-42/leaf-7"`), nil)
		if rec.Code != 202 || rec.Header().Get("Location") != "/v1/builds/"+buildID {
			t.Fatalf("%s: %d %q %s", st, rec.Code, rec.Header().Get("Location"), rec.Body)
		}
		checkHeaders(t, rec)
		m := decodeMap(t, rec)
		want := map[string]any{"id": buildID, "key": genKey, "lang": "go", "kind": "generate", "status": st, "vectors_source": "caller", "rendering": nil, "correlation": "gm-42/leaf-7", "provenance": nil}
		if !reflect.DeepEqual(m, want) {
			t.Fatalf("%s: body %v", st, m)
		}
		if len(*got) != 1 || (*got)[0].Lang != "go" || (*got)[0].Correlation != "gm-42/leaf-7" || len((*got)[0].Vectors) != 1 || (*got)[0].Contract.Verb != "validate" {
			t.Fatalf("input %+v", *got)
		}
		if !strings.Contains(logs.String(), "POST /v1/generate 202") {
			t.Fatalf("log %q", logs.String())
		}
	}
	// Burrow proposes: vectors_source and correlation are null.
	api, _ := genAPI(GenerateStartInfo{ID: buildID, Key: genKey, Lang: "go", Status: "queued"})
	h, _ := testHandler(api)
	rec := do(h, "POST", "/v1/generate", genBody(``), nil)
	m := decodeMap(t, rec)
	if rec.Code != 202 || m["vectors_source"] != nil || m["correlation"] != nil {
		t.Fatalf("%d %v", rec.Code, m)
	}
}

func TestGenerateRoute200Served(t *testing.T) {
	ver := time.Date(2026, 10, 25, 1, 2, 3, 0, time.UTC)
	api, _ := genAPI(GenerateStartInfo{Key: genKey, Lang: "go", Status: "verified", VectorsSource: "caller",
		Rendering: &RenderingInfo{Lang: "go", Version: 2, Body: "b", BehaviorHash: "bh", ContentHash: "ch", VerifiedAt: ver}})
	h, _ := testHandler(api)
	rec := do(h, "POST", "/v1/generate", genBody(``), nil)
	m := decodeMap(t, rec)
	r, _ := m["rendering"].(map[string]any)
	if rec.Code != 200 || m["id"] != nil || m["status"] != "verified" || r["body"] != "b" || r["version"] != float64(2) || rec.Header().Get("Location") != "" || m["kind"] != "generate" {
		t.Fatalf("%d %q %s", rec.Code, rec.Header().Get("Location"), rec.Body)
	}
}

func TestGenerateRoute200Unconfirmed(t *testing.T) {
	api, _ := genAPI(GenerateStartInfo{ID: buildID, Key: genKey, Lang: "go", Status: "unconfirmed", VectorsSource: "model", Correlation: "c1"})
	h, _ := testHandler(api)
	rec := do(h, "POST", "/v1/generate", genBody(``), nil)
	m := decodeMap(t, rec)
	if rec.Code != 200 || m["id"] != buildID || m["status"] != "unconfirmed" || m["rendering"] != nil || m["vectors_source"] != "model" || rec.Header().Get("Location") != "" {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	api, _ = genAPI(GenerateStartInfo{Key: genKey, Lang: "go", Status: "unconfirmed", VectorsSource: "model"})
	h, _ = testHandler(api)
	m = decodeMap(t, do(h, "POST", "/v1/generate", genBody(``), nil))
	if m["id"] != nil || m["status"] != "unconfirmed" {
		t.Fatalf("%v", m)
	}
}

func TestGenerateRouteStrict(t *testing.T) {
	api, got := genAPI(GenerateStartInfo{ID: buildID, Key: genKey, Lang: "go", Status: "queued"})
	h, _ := testHandler(api)
	bad := map[string]string{
		"unknown field":  genBody(`,"extra":1`),
		"trailing data":  genBody(``) + ` {}`,
		"no contract":    `{"lang":"go"}`,
		"null contract":  `{"contract":null,"lang":"go"}`,
		"no lang":        `{"contract":` + contractJSON + `}`,
		"empty lang":     `{"contract":` + contractJSON + `,"lang":""}`,
		"python":         `{"contract":` + contractJSON + `,"lang":"python"}`,
		"empty vectors":  genBody(`,"vectors":[]`),
		"bad vectors":    genBody(`,"vectors":[{"nope":1}]`),
		"vectors object": genBody(`,"vectors":{}`),
		"empty corr":     genBody(`,"correlation":""`),
		"corr number":    genBody(`,"correlation":5`),
		"not json":       `nope`,
	}
	for name, body := range bad {
		if rec := do(h, "POST", "/v1/generate", body, nil); rec.Code != 400 {
			t.Errorf("%s: %d %s", name, rec.Code, rec.Body)
		}
	}
	if len(*got) != 0 {
		t.Fatalf("service called %d times for bad requests", len(*got))
	}
	wantError(t, do(h, "POST", "/v1/generate", genBody(``), map[string]string{"Content-Type": "text/plain"}), 415, "invalid_request")
	big := genBody(`,"correlation":"` + strings.Repeat("a", MaxBodyBytes) + `"`)
	wantError(t, do(h, "POST", "/v1/generate", big, nil), 413, "invalid_request")
	wantError(t, do(h, "POST", "/v1/generate", genBody(``), map[string]string{"Authorization": ""}), 401, "unauthorized")
	rec := do(h, "GET", "/v1/generate", "", nil)
	wantError(t, rec, 405, "invalid_request")
	if rec.Header().Get("Allow") != "POST" {
		t.Fatalf("Allow %q", rec.Header().Get("Allow"))
	}
	if len(*got) != 0 {
		t.Fatalf("service called %d times", len(*got))
	}
}

func TestGenerateVectorsNullIsNone(t *testing.T) {
	api, got := genAPI(GenerateStartInfo{ID: buildID, Key: genKey, Lang: "go", Status: "queued"})
	h, _ := testHandler(api)
	for _, extra := range []string{``, `,"vectors":null`} {
		if rec := do(h, "POST", "/v1/generate", genBody(extra), nil); rec.Code != 202 {
			t.Fatalf("%q: %d %s", extra, rec.Code, rec.Body)
		}
	}
	if len(*got) != 2 {
		t.Fatalf("calls %d", len(*got))
	}
	for i, in := range *got {
		if in.Vectors != nil {
			t.Errorf("call %d: vectors %v, want nil", i, in.Vectors)
		}
	}
}

func TestGenerateRouteErrors(t *testing.T) {
	cases := []struct {
		err    error
		status int
		code   string
	}{
		{fmt.Errorf("%w: contract has effects", ErrInvalid), 400, "invalid_request"},
		{catalog.ErrVectorsExist, 409, "conflict"},
		{fmt.Errorf("%w: %w", errGenerateRunning, catalog.ErrActiveBuild), 409, "conflict"},
		{errBuildsBusy, 429, "busy"},
		{errBuildsNotConfigured, 502, "upstream"},
		{errors.New("db " + marker), 502, "upstream"},
	}
	for _, tc := range cases {
		api := okAPI()
		api.gen = func(context.Context, GenerateInput) (GenerateStartInfo, error) { return GenerateStartInfo{}, tc.err }
		h, logs := testHandler(api)
		rec := do(h, "POST", "/v1/generate", genBody(`,"correlation":"c-1"`), nil)
		wantError(t, rec, tc.status, tc.code)
		if strings.Contains(rec.Body.String(), marker) || strings.Contains(logs.String(), marker) {
			t.Fatalf("%v leaks", tc.err)
		}
		if tc.status == 429 && rec.Header().Get("Retry-After") == "" {
			t.Error("429 without Retry-After")
		}
	}
	api := okAPI()
	api.gen = func(context.Context, GenerateInput) (GenerateStartInfo, error) {
		return GenerateStartInfo{}, fmt.Errorf("%w: %w", errGenerateRunning, catalog.ErrActiveBuild)
	}
	h, _ := testHandler(api)
	if msg := wantError(t, do(h, "POST", "/v1/generate", genBody(``), nil), 409, "conflict"); msg != errGenerateRunning.Error() {
		t.Fatalf("message %q", msg)
	}
}

func confirmAPI() (fakeAPI, *[][3]string) {
	api := okAPI()
	var calls [][3]string
	api.conf = func(_ context.Context, ref, digest, by string) (ConfirmInfo, error) {
		calls = append(calls, [3]string{ref, digest, by})
		switch ref {
		case "unknown@bc103e9a75b9":
			return ConfirmInfo{}, fmt.Errorf("confirm: %w", catalog.ErrNotFound)
		case "stale@bc103e9a75b9":
			return ConfirmInfo{}, errSuiteDigest
		}
		return ConfirmInfo{Key: genKey, Source: "model", Confirmed: true, Served: true, Embedded: true}, nil
	}
	return api, &calls
}

func TestConfirmRoute(t *testing.T) {
	api, calls := confirmAPI()
	h, logs := testHandler(api)
	body := `{"suite_sha256":"` + digestHex + `"}`
	rec := do(h, "POST", "/v1/functions/string%2Fslug%2Fslugify%40bc103e9a75b9/vectors/confirm", body, nil)
	if rec.Code != 200 {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	checkHeaders(t, rec)
	want := map[string]any{"key": genKey, "source": "model", "confirmed": true, "served": true, "embedded": true}
	if m := decodeMap(t, rec); !reflect.DeepEqual(m, want) {
		t.Fatalf("body %v", m)
	}
	if len(*calls) != 1 || (*calls)[0] != [3]string{genKey, digestHex, "http"} {
		t.Fatalf("calls %v", *calls)
	}
	if !strings.Contains(logs.String(), "POST /v1/functions/{key}/vectors/confirm 200") || strings.Contains(logs.String(), "slugify") {
		t.Fatalf("log %q", logs.String())
	}
	n := len(*calls)
	for name, b := range map[string]string{
		"no digest":    `{}`,
		"null digest":  `{"suite_sha256":null}`,
		"short":        `{"suite_sha256":"abc"}`,
		"upper":        `{"suite_sha256":"` + strings.ToUpper(digestHex) + `"}`,
		"unknown":      `{"suite_sha256":"` + digestHex + `","x":1}`,
		"trailing":     body + ` 1`,
		"empty body":   ``,
		"not an obj":   `[]`,
		"digest 65":    `{"suite_sha256":"` + digestHex + `0"}`,
		"digest empty": `{"suite_sha256":""}`,
	} {
		rec := do(h, "POST", "/v1/functions/k%40bc103e9a75b9/vectors/confirm", b, nil)
		if rec.Code != 400 {
			t.Errorf("%s: %d %s", name, rec.Code, rec.Body)
		}
	}
	if len(*calls) != n {
		t.Fatalf("service called for bad bodies: %v", *calls)
	}
	for _, p := range []string{
		"/v1/functions/http%252Frequest%40bc103e9a75b9/vectors/confirm",
		"/v1/functions/a%00b%40bc103e9a75b9/vectors/confirm",
	} {
		wantError(t, do(h, "POST", p, body, nil), 400, "invalid_request")
	}
	wantError(t, do(h, "POST", "/v1/functions/unknown%40bc103e9a75b9/vectors/confirm", body, nil), 404, "not_found")
	wantError(t, do(h, "POST", "/v1/functions/stale%40bc103e9a75b9/vectors/confirm", body, nil), 409, "conflict")
	wantError(t, do(h, "POST", "/v1/functions/k%40bc103e9a75b9/vectors/confirm", body, map[string]string{"Authorization": ""}), 401, "unauthorized")
	wantError(t, do(h, "POST", "/v1/functions/k%40bc103e9a75b9/vectors/confirm", body, map[string]string{"Content-Type": "text/plain"}), 415, "invalid_request")
	wantError(t, do(h, "POST", "/v1/functions/k%40bc103e9a75b9/vectors/confirm", `{"suite_sha256":"`+digestHex+`","pad":"`+strings.Repeat("a", MaxBodyBytes)+`"}`, nil), 413, "invalid_request")
	for _, p := range []string{
		"/v1/functions/k%40bc103e9a75b9/go",
		"/v1/functions/k%40bc103e9a75b9/vectors",
		"/v1/functions/k%40bc103e9a75b9/confirm",
		"/v1/functions/k%40bc103e9a75b9/vectors/confirm/x",
		"/v1/functions/k%40bc103e9a75b9",
		"/v1/functions/",
	} {
		rec := do(h, "POST", p, body, nil)
		wantError(t, rec, 405, "invalid_request")
		if rec.Header().Get("Allow") != "GET" {
			t.Errorf("%s: Allow %q", p, rec.Header().Get("Allow"))
		}
	}
	if len(*calls) != n+2 {
		t.Fatalf("service calls %d, want %d", len(*calls), n+2)
	}
}

// A key whose path ends in a language-like or route-like word still routes by
// the longest suffix, and a language named confirm stays a GET rendering.
func TestRoutesConfirmSuffixAndLangNamedConfirm(t *testing.T) {
	api, calls := confirmAPI()
	var gotKey, gotLang string
	api.get = func(_ context.Context, ref, lang string) (string, RenderingInfo, bool, error) {
		gotKey, gotLang = ref, lang
		return ref, RenderingInfo{}, false, nil
	}
	h, _ := testHandler(namedAPI{api, []string{"go", "confirm", "vectors"}})
	body := `{"suite_sha256":"` + digestHex + `"}`
	// key path ends in /vectors: the key is everything before /vectors/confirm.
	if rec := do(h, "POST", "/v1/functions/util/vectors%40bc103e9a75b9/vectors/confirm", body, nil); rec.Code != 200 {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	if (*calls)[0][0] != "util/vectors@bc103e9a75b9" {
		t.Fatalf("key %q", (*calls)[0][0])
	}
	if rec := do(h, "POST", "/v1/functions/util/confirm%40bc103e9a75b9/vectors/confirm", body, nil); rec.Code != 200 || (*calls)[1][0] != "util/confirm@bc103e9a75b9" {
		t.Fatalf("%d %s %v", rec.Code, rec.Body, *calls)
	}
	// GET with language confirm is a rendering lookup
	wantError(t, do(h, "GET", "/v1/functions/k%40bc103e9a75b9/confirm", "", nil), 404, "not_found")
	if gotKey != "k@bc103e9a75b9" || gotLang != "confirm" {
		t.Fatalf("key %q lang %q", gotKey, gotLang)
	}
	// POST with .../confirm (a language named confirm) is not the confirm route
	rec := do(h, "POST", "/v1/functions/k%40bc103e9a75b9/confirm", body, nil)
	wantError(t, rec, 405, "invalid_request")
	if len(*calls) != 2 {
		t.Fatalf("calls %v", *calls)
	}
	// a GET of .../vectors/confirm is never a confirm: language confirm, key "k@.../vectors"
	wantError(t, do(h, "GET", "/v1/functions/k%40bc103e9a75b9/vectors/confirm", "", nil), 404, "not_found")
	if gotKey != "k@bc103e9a75b9/vectors" || gotLang != "confirm" {
		t.Fatalf("key %q lang %q", gotKey, gotLang)
	}
	if len(*calls) != 2 {
		t.Fatalf("calls %v", *calls)
	}
}

func TestVectorsRouteTrustFields(t *testing.T) {
	suite := vector.Suite{{Name: "a", Category: "happy", Input: []json.RawMessage{json.RawMessage(`"x"`)}, Expect: vector.Expect{Output: []json.RawMessage{json.RawMessage(`true`)}}}}
	api := okAPI()
	var info catalog.SuiteInfo
	api.vinfo = func(_ context.Context, ref string) (string, vector.Suite, catalog.SuiteInfo, error) {
		return genKey, suite, info, nil
	}
	h, _ := testHandler(api)
	for _, info = range []catalog.SuiteInfo{
		{Source: "model", Confirmed: false, Digest: digestHex},
		{Source: "caller", Confirmed: true, Digest: strings.Repeat("b", 64)},
	} {
		rec := do(h, "GET", "/v1/functions/string%2Fslug%2Fslugify%40bc103e9a75b9/vectors", "", nil)
		if rec.Code != 200 {
			t.Fatalf("%d %s", rec.Code, rec.Body)
		}
		m := decodeMap(t, rec)
		if len(m) != 5 || m["key"] != genKey || m["source"] != info.Source || m["confirmed"] != info.Confirmed || m["suite_sha256"] != info.Digest {
			t.Fatalf("body %v", m)
		}
		var out struct{ Vectors vector.Suite }
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || !reflect.DeepEqual(out.Vectors, suite) {
			t.Fatalf("vectors %s %v", rec.Body, err)
		}
	}
}

func TestBuildStatusRouteGenerateFields(t *testing.T) {
	created := time.Date(2026, 10, 25, 1, 2, 3, 0, time.UTC)
	fin := created.Add(time.Minute)
	prop, acc := 7, 6
	info := BuildInfo{ID: buildID, Key: genKey, Lang: "go", Status: "unconfirmed", Kind: "generate", VectorsSource: "model", Correlation: "gm-42/leaf-7",
		Attempts: 2, VectorsProposed: &prop, VectorsAccepted: &acc, CreatedAt: created, FinishedAt: &fin,
		History: []AttemptInfo{{Attempt: 1, Status: "candidate", Duration: 81234 * time.Millisecond}, {Attempt: 2, Status: "verified", Duration: 5 * time.Second}}}
	api := buildAPI()
	api.status = func(context.Context, string) (BuildInfo, error) { return info, nil }
	h, _ := testHandler(api)
	m := decodeMap(t, do(h, "GET", "/v1/builds/"+buildID, "", nil))
	if m["kind"] != "generate" || m["status"] != "unconfirmed" || m["vectors_source"] != "model" || m["vectors_proposed"] != float64(7) || m["vectors_accepted"] != float64(6) ||
		m["correlation"] != "gm-42/leaf-7" || m["error"] != nil || m["rendering"] != nil {
		t.Fatalf("%v", m)
	}
	hist, _ := m["history"].([]any)
	if len(hist) != 2 {
		t.Fatalf("history %v", m["history"])
	}
	h0, _ := hist[0].(map[string]any)
	if len(h0) != 3 || h0["attempt"] != float64(1) || h0["status"] != "candidate" || h0["duration_ms"] != float64(81234) {
		t.Fatalf("history[0] %v", h0)
	}
	// no proposer ran: nulls
	info.VectorsProposed, info.VectorsAccepted, info.Correlation, info.Status = nil, nil, "", "queued"
	m = decodeMap(t, do(h, "GET", "/v1/builds/"+buildID, "", nil))
	if m["vectors_proposed"] != nil || m["vectors_accepted"] != nil || m["correlation"] != nil {
		t.Fatalf("%v", m)
	}
}

func TestBuildStatusRouteTranslateHistory(t *testing.T) {
	created := time.Date(2026, 10, 25, 1, 2, 3, 0, time.UTC)
	info := BuildInfo{ID: buildID, Key: "k@bc103e9a75b9", Lang: "python", Status: "failed", Kind: "translate", Attempts: 1, ErrorClass: "attempts_exhausted", CreatedAt: created,
		History: []AttemptInfo{{Attempt: 1, Status: "candidate", Duration: 1500 * time.Millisecond}}}
	api := buildAPI()
	api.status = func(context.Context, string) (BuildInfo, error) { return info, nil }
	h, _ := testHandler(api)
	m := decodeMap(t, do(h, "GET", "/v1/builds/"+buildID, "", nil))
	if m["kind"] != "translate" || m["vectors_source"] != nil || m["vectors_proposed"] != nil || m["vectors_accepted"] != nil || m["correlation"] != nil {
		t.Fatalf("%v", m)
	}
	e, _ := m["error"].(map[string]any)
	hist, _ := m["history"].([]any)
	if e["class"] != "attempts_exhausted" || len(hist) != 1 {
		t.Fatalf("%v", m)
	}
	// no attempts: an empty array, never null
	info.History = nil
	if m = decodeMap(t, do(h, "GET", "/v1/builds/"+buildID, "", nil)); m["history"] == nil {
		t.Fatalf("history null: %v", m)
	}
	if hist, _ := m["history"].([]any); len(hist) != 0 {
		t.Fatalf("%v", m["history"])
	}
}

func TestLookupRouteAwaitingConfirmation(t *testing.T) {
	for _, want := range []bool{false, true} {
		api := okAPI()
		api.lookup = func(context.Context, contract.Contract, string) (LookupResult, error) {
			return LookupResult{Outcome: "none", Considered: []string{}, AwaitingConfirmation: want}, nil
		}
		h, _ := testHandler(api)
		m := decodeMap(t, do(h, "POST", "/v1/lookup", `{"contract":`+contractJSON+`}`, nil))
		if v, ok := m["awaiting_confirmation"]; !ok || v != want {
			t.Fatalf("want %v: %v", want, m)
		}
	}
}

func TestRouteLabelsNoSecrets(t *testing.T) {
	api, _ := genAPI(GenerateStartInfo{ID: buildID, Key: genKey, Lang: "go", Status: "queued", Correlation: "corr-" + marker})
	api.conf = func(context.Context, string, string, string) (ConfirmInfo, error) {
		return ConfirmInfo{Key: genKey}, nil
	}
	h, logs := testHandler(api)
	hostile := `{"verb":"validate","object":"Hmac.Signature","inputs":[{"name":"s","type":"string"}],"outputs":["bool"],"effects":[],"traits":["` + marker + `"],"failures":[]}`
	do(h, "POST", "/v1/generate", `{"contract":`+hostile+`,"lang":"go","correlation":"corr-`+marker+`"}`, nil)
	do(h, "POST", "/v1/functions/"+marker+"%40bc103e9a75b9/vectors/confirm", `{"suite_sha256":"`+digestHex+`"}`, nil)
	do(h, "POST", "/v1/functions/"+marker+"%40bc103e9a75b9/go", `{}`, nil)
	out := logs.String()
	if strings.Contains(out, marker) || strings.Contains(out, "corr-") || strings.Contains(out, "validate") {
		t.Fatalf("log leaks:\n%s", out)
	}
	for _, want := range []string{"POST /v1/generate 202 ", "POST /v1/functions/{key}/vectors/confirm 200 ", "POST - 405 "} {
		if !strings.Contains(out, want) {
			t.Errorf("log missing %q:\n%s", want, out)
		}
	}
}

func TestGenerateRouteInconsistentStatesAre502(t *testing.T) {
	for _, info := range map[string]GenerateStartInfo{
		"failed":                {ID: buildID, Key: genKey, Lang: "go", Status: "failed"},
		"queued without id":     {Key: genKey, Lang: "go", Status: "queued"},
		"verified no rendering": {Key: genKey, Lang: "go", Status: "verified"},
		"unknown":               {ID: buildID, Key: genKey, Lang: "go", Status: "bogus"},
	} {
		api, _ := genAPI(info)
		h, _ := testHandler(api)
		wantError(t, do(h, "POST", "/v1/generate", genBody(``), nil), 502, "upstream")
	}
	// a rendering is never sent with status unconfirmed or queued
	api, _ := genAPI(GenerateStartInfo{ID: buildID, Key: genKey, Lang: "go", Status: "unconfirmed",
		Rendering: &RenderingInfo{Lang: "go", Version: 1, Body: "SECRETBODY"}})
	h, _ := testHandler(api)
	rec := do(h, "POST", "/v1/generate", genBody(``), nil)
	if rec.Code != 200 || strings.Contains(rec.Body.String(), "SECRETBODY") {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
}

func TestConfirmPathAllowHeader(t *testing.T) {
	api, _ := confirmAPI()
	h, _ := testHandler(api)
	rec := do(h, "PUT", "/v1/functions/k%40bc103e9a75b9/vectors/confirm", "{}", nil)
	wantError(t, rec, 405, "invalid_request")
	if got := rec.Header().Get("Allow"); got != "GET, POST" {
		t.Fatalf("Allow = %q", got)
	}
	rec = do(h, "PUT", "/v1/functions/k%40bc103e9a75b9/go", "{}", nil)
	if got := rec.Header().Get("Allow"); got != "GET" {
		t.Fatalf("Allow = %q", got)
	}
}

func TestGetVectorsNilInputServedAsArray(t *testing.T) {
	api := okAPI()
	suite := vector.Suite{{Name: "z", Category: "happy", Expect: vector.Expect{Output: []json.RawMessage{json.RawMessage(`1`)}}}}
	api.vecs = func(context.Context, string) (string, vector.Suite, error) {
		return "http/request/retry@2199fcd9ca20", suite, nil
	}
	h, _ := testHandler(api)
	rec := do(h, "GET", "/v1/functions/http%2Frequest%2Fretry%402199fcd9ca20/vectors", "", nil)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"input":[]`) || strings.Contains(rec.Body.String(), `"input":null`) {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	if suite[0].Input != nil {
		t.Error("handler mutated the stored suite")
	}
}

// Phase 4g: the lookup modes, provenance fields and errors.

const (
	// gateContractJSON has every input kind the vector checks look at and one failure.
	gateContractJSON = `{"verb":"Pad","object":"Text.Left","inputs":[{"name":"s","type":"string"},{"name":"n","type":"int64"},` +
		`{"name":"b","type":"bytes"},{"name":"f","type":"float64"},{"name":"l","type":"list<int64>"}],"outputs":["string"],` +
		`"effects":[],"traits":[],"failures":["too_long"]}`
	gateHappy   = `{"input":["x",1,"AA==",1.5,[1]],"expect":{"output":["x"]}}`
	gateFailure = `{"input":["xx",0,"AA==",0,[]],"expect":{"failure":"too_long"}}`
	pinID       = "hmac/signature/verify@" + "ab12cd34ef56ab12cd34ef56ab12cd34ef56ab12cd34ef56ab12cd34ef56ab12"
	pinVersion  = "bv1-" + "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
)

func gateBody(vectors string, extra string) string {
	return `{"contract":` + gateContractJSON + `,"vectors":` + vectors + extra + `}`
}

func gateVectors(items ...string) string { return "[" + strings.Join(items, ",") + "]" }

// gateAPI is a fake whose gate lookup records its inputs and answers miss no_candidate; LookupExact fails the test.
func gateAPI(t *testing.T) (fakeAPI, *[]GateInput) {
	api := okAPI()
	var got []GateInput
	api.lookup = func(context.Context, contract.Contract, string) (LookupResult, error) {
		t.Error("legacy lookup called in gate mode")
		return LookupResult{}, errors.New("legacy lookup called")
	}
	api.gate = func(ctx context.Context, in GateInput) (GateResult, error) {
		got = append(got, in)
		return missResult(t, in.Contract, "no_candidate", RequestID(ctx)), nil
	}
	return api, &got
}

// missResult is a gate miss for want with the given reason and an empty candidate list.
func missResult(t *testing.T, want contract.Contract, reason, requestID string) GateResult {
	t.Helper()
	k, err := want.Key()
	if err != nil {
		t.Fatal(err)
	}
	r := reason
	return GateResult{TrailID: 7, Outcome: gate.Outcome{Result: "miss", Reason: reason, Trail: gate.Trail{
		RequestID: requestID, Key: k.String(), KeyHash: k.Hash, Embedding: "used",
		Verdict: gate.Verdict{Result: "miss", Reason: &r}}}}
}

// noGate fails the test when a gate lookup is made.
func noGate(t *testing.T) func(context.Context, GateInput) (GateResult, error) {
	return func(context.Context, GateInput) (GateResult, error) {
		t.Error("gate lookup called")
		return GateResult{}, errors.New("gate called")
	}
}

func TestLookupLegacyShape(t *testing.T) {
	c := contract.Contract{Verb: "validate", Object: "Hmac.Signature", Inputs: []contract.Param{{Name: "s", Type: "string"}}, Outputs: []string{"bool"}}
	api := okAPI()
	api.gate = noGate(t)
	api.lookup = func(context.Context, contract.Contract, string) (LookupResult, error) {
		return LookupResult{Outcome: "exact", Key: "hmac/signature/validate@bc103e9a75b9", Contract: &c,
			Rendering: &RenderingInfo{Lang: "go", Version: 1, Body: "package main", BehaviorHash: "bh", ContentHash: "ch"}}, nil
	}
	h, _ := testHandler(api)
	m := decodeMap(t, do(h, "POST", "/v1/lookup", `{"contract":`+contractJSON+`}`, nil))
	if m["gate"] != "legacy" || m["outcome"] != "exact" || m["rendering"] == nil {
		t.Fatalf("%v", m)
	}
	for _, k := range []string{"result", "reason", "bundle", "trail"} {
		if v, ok := m[k]; !ok || v != nil {
			t.Errorf("%s = %v (present %v), want null", k, v, ok)
		}
	}
	want := []string{"awaiting_confirmation", "bundle", "considered", "contract", "eligible", "gate", "key", "outcome", "reason",
		"rendering", "result", "trail"}
	var keys []string
	for k := range m {
		keys = append(keys, k)
	}
	sortStrings(keys)
	if !reflect.DeepEqual(keys, want) {
		t.Fatalf("fields %v, want %v", keys, want)
	}
	// considered is always [] and the outcome is never similar in the legacy mode
	api.lookup = func(context.Context, contract.Contract, string) (LookupResult, error) {
		return LookupResult{Outcome: "none", Considered: []string{"a/b@aaaaaaaaaaaa"}}, nil
	}
	h, _ = testHandler(api)
	m = decodeMap(t, do(h, "POST", "/v1/lookup", `{"contract":`+contractJSON+`}`, nil))
	if cons, ok := m["considered"].([]any); !ok || len(cons) != 0 || m["outcome"] != "none" {
		t.Fatalf("%v", m)
	}
	api.lookup = func(context.Context, contract.Contract, string) (LookupResult, error) {
		return LookupResult{Outcome: "similar", Key: "k@aaaaaaaaaaaa", Contract: &c}, nil
	}
	h, logs := testHandler(api)
	rec := do(h, "POST", "/v1/lookup", `{"contract":`+contractJSON+`}`, nil)
	wantError(t, rec, 502, "upstream")
	if strings.Contains(rec.Body.String(), "similar") || !strings.Contains(logs.String(), "class=upstream:inconsistent_state") {
		t.Fatalf("similar in legacy: %s %s", rec.Body, logs)
	}
}

func sortStrings(s []string) {
	for i := 1; i < len(s); i++ {
		for j := i; j > 0 && s[j] < s[j-1]; j-- {
			s[j], s[j-1] = s[j-1], s[j]
		}
	}
}

func TestLookupLegacyNullVectors(t *testing.T) {
	api := okAPI()
	api.gate = noGate(t)
	called := 0
	api.lookup = func(context.Context, contract.Contract, string) (LookupResult, error) {
		called++
		return LookupResult{Outcome: "none", Considered: []string{}}, nil
	}
	h, _ := testHandler(api)
	for _, body := range []string{`{"contract":` + contractJSON + `,"vectors":null}`, `{"contract":` + contractJSON + `,"vectors":null,"burrow":null,"pin":null}`} {
		m := decodeMap(t, do(h, "POST", "/v1/lookup", body, nil))
		if m["gate"] != "legacy" || m["trail"] != nil {
			t.Fatalf("%v", m)
		}
	}
	if called != 2 {
		t.Fatalf("legacy calls %d", called)
	}
}

func TestLookupEmptyVectors400(t *testing.T) {
	api, got := gateAPI(t)
	h, _ := testHandler(api)
	msg := wantError(t, do(h, "POST", "/v1/lookup", gateBody(`[]`, ""), nil), 400, "invalid_request")
	if msg != "vectors must have at least one vector" || len(*got) != 0 {
		t.Fatalf("msg %q calls %d", msg, len(*got))
	}
}

func TestLookupVectorsWrongLang400(t *testing.T) {
	api, got := gateAPI(t)
	h, _ := testHandler(api)
	vecs := gateVectors(gateHappy, gateFailure)
	for _, lang := range []string{`"python"`, `""`, `"Go"`} {
		msg := wantError(t, do(h, "POST", "/v1/lookup", gateBody(vecs, `,"lang":`+lang), nil), 400, "invalid_request")
		if msg != `vectors require lang "go"` {
			t.Errorf("%s: msg %q", lang, msg)
		}
	}
	if len(*got) != 0 {
		t.Fatalf("gate called %d times", len(*got))
	}
	for _, extra := range []string{`,"lang":"go"`, ``, `,"lang":null`} {
		if rec := do(h, "POST", "/v1/lookup", gateBody(vecs, extra), nil); rec.Code != 200 {
			t.Fatalf("%q: %d %s", extra, rec.Code, rec.Body)
		}
	}
	if len(*got) != 3 {
		t.Fatalf("gate calls %d, want 3", len(*got))
	}
}

func TestLookupVectorsInvalid400(t *testing.T) {
	nulName := strings.Replace(gateContractJSON, `"name":"s"`, `"name":"s\u0000"`, 1)
	deep := `{"input":["x",1,"AA==",1.5,[[1]]],"expect":{"output":["x"]}}`
	cases := []struct {
		name, body, want string
	}{
		{"arity", gateBody(gateVectors(`{"input":["x"],"expect":{"output":["x"]}}`, gateFailure), ""),
			"vectors[0] input count 1 does not match contract inputs 5"},
		{"int64 as string", gateBody(gateVectors(`{"input":["x","1","AA==",1.5,[1]],"expect":{"output":["x"]}}`, gateFailure), ""), "vectors[0] "},
		{"float overflow", gateBody(gateVectors(`{"input":["x",1,"AA==",1e400,[1]],"expect":{"output":["x"]}}`, gateFailure), ""), "vectors[0]"},
		{"int64 overflow", gateBody(gateVectors(`{"input":["x",1e400,"AA==",1,[1]],"expect":{"output":["x"]}}`, gateFailure), ""), "vectors[0]"},
		{"negative zero", gateBody(gateVectors(`{"input":["x",-0,"AA==",1,[1]],"expect":{"output":["x"]}}`, gateFailure), ""), "negative zero"},
		{"base64", gateBody(gateVectors(`{"input":["x",1,"AB==",1,[1]],"expect":{"output":["x"]}}`, gateFailure), ""), "canonical"},
		{"unknown failure", gateBody(gateVectors(gateHappy, `{"input":["x",1,"AA==",1,[1]],"expect":{"failure":"nope"}}`), ""), "is not one of the contract failures"},
		{"no failure vector", gateBody(gateVectors(gateHappy), ""), "at least one failure vector"},
		{"deep nesting", gateBody(gateVectors(deep, gateFailure), ""), "vectors[0] "},
		{"bad category", gateBody(gateVectors(`{"category":"typical","input":["x",1,"AA==",1,[1]],"expect":{"output":["x"]}}`, gateFailure), ""), "category"},
		{"duplicate name", gateBody(gateVectors(`{"name":"a","input":["x",1,"AA==",1,[1]],"expect":{"output":["x"]}}`, `{"name":"a","input":["xx",0,"AA==",0,[]],"expect":{"failure":"too_long"}}`), ""), "duplicated"},
		{"unknown vector field", gateBody(gateVectors(`{"input":["x",1,"AA==",1,[1]],"expect":{"output":["x"]},"extra":1}`, gateFailure), ""), "vectors[0]"},
		{"both expects", gateBody(gateVectors(`{"input":["x",1,"AA==",1,[1]],"expect":{"output":["x"],"failure":"too_long"}}`, gateFailure), ""), "exactly one"},
		{"nul in vectors", gateBody(gateVectors(`{"input":["x\u0000",1,"AA==",1,[1]],"expect":{"output":["x"]}}`, gateFailure), ""), "NUL"},
		{"nul in contract", `{"contract":` + nulName + `,"vectors":` + gateVectors(gateHappy, gateFailure) + `}`, "NUL"},
		{"not an array", gateBody(`{"input":[]}`, ""), "json array"},
		{"string", gateBody(`"x"`, ""), "json array"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			api, got := gateAPI(t)
			h, logs := testHandler(api)
			msg := wantError(t, do(h, "POST", "/v1/lookup", tc.body, nil), 400, "invalid_request")
			if !strings.Contains(msg, tc.want) || strings.HasPrefix(msg, "invalid gate request") {
				t.Errorf("msg %q, want it to contain %q", msg, tc.want)
			}
			if len(*got) != 0 {
				t.Errorf("gate called")
			}
			if !strings.Contains(logs.String(), "POST /v1/lookup 400 ") || !strings.Contains(logs.String(), "class=invalid_request") {
				t.Errorf("log %q", logs.String())
			}
		})
	}
	// only the first problem is described: a later vector's values never reach the message
	api, _ := gateAPI(t)
	h, _ := testHandler(api)
	bad := `{"input":["x"],"expect":{"output":["x"]}}`
	later := `{"input":["` + marker + `",1,"AB==",1,[1]],"expect":{"output":["` + marker + `"]}}`
	msg := wantError(t, do(h, "POST", "/v1/lookup", gateBody(gateVectors(bad, later, gateFailure), ""), nil), 400, "invalid_request")
	if strings.Contains(msg, marker) || !strings.HasPrefix(msg, "vectors[0]") {
		t.Fatalf("msg %q", msg)
	}
	// an engine-side gate.ErrInvalid maps to 400 with its message
	api.gate = func(context.Context, GateInput) (GateResult, error) {
		return GateResult{}, fmt.Errorf("%w: contract: verb must not be empty", gate.ErrInvalid)
	}
	h, _ = testHandler(api)
	if msg := wantError(t, do(h, "POST", "/v1/lookup", gateBody(gateVectors(gateHappy, gateFailure), ""), nil), 400, "invalid_request"); msg != "contract: verb must not be empty" {
		t.Fatalf("msg %q", msg)
	}
}

func TestLookupVectorsCaps400(t *testing.T) {
	api, got := gateAPI(t)
	h, _ := testHandler(api)
	many := make([]string, 0, 65)
	for i := 0; i < 64; i++ {
		many = append(many, gateHappy)
	}
	many = append(many, gateFailure)
	big := `{"input":["` + strings.Repeat("a", 17<<10) + `",1,"AA==",1,[1]],"expect":{"output":["x"]}}`
	chunk := `{"input":["` + strings.Repeat("a", 15<<10) + `",1,"AA==",1,[1]],"expect":{"output":["x"]}}`
	total := []string{gateFailure}
	for len(strings.Join(total, ",")) <= 257<<10 {
		total = append(total, chunk)
	}
	for name, tc := range map[string]struct{ vecs, want string }{
		"65 vectors":  {gateVectors(many...), "65 vectors, the limit is 64"},
		"17 KiB":      {gateVectors(big, gateFailure), "vectors[0] is "},
		"257 KiB":     {gateVectors(total...), "the limit is 262144 bytes"},
		"64 accepted": {gateVectors(many[1:]...), ""},
	} {
		rec := do(h, "POST", "/v1/lookup", gateBody(tc.vecs, ""), nil)
		if tc.want == "" {
			if rec.Code != 200 {
				t.Errorf("%s: %d %s", name, rec.Code, rec.Body)
			}
			continue
		}
		if msg := wantError(t, rec, 400, "invalid_request"); !strings.Contains(msg, tc.want) {
			t.Errorf("%s: msg %q", name, msg)
		}
	}
	if len(*got) != 1 {
		t.Fatalf("gate calls %d, want 1", len(*got))
	}
	huge := gateBody(gateVectors(gateHappy, `{"input":["`+strings.Repeat("a", MaxBodyBytes)+`",1,"AA==",1,[1]],"expect":{"output":["x"]}}`), "")
	wantError(t, do(h, "POST", "/v1/lookup", huge, nil), 413, "invalid_request")
}

func TestLookupPinWithoutVectors400(t *testing.T) {
	api := okAPI()
	api.gate = noGate(t)
	api.lookup = func(context.Context, contract.Contract, string) (LookupResult, error) {
		t.Error("legacy lookup called")
		return LookupResult{}, nil
	}
	h, _ := testHandler(api)
	for _, extra := range []string{
		`,"burrow":"` + pinID + `","pin":"` + pinVersion + `"`,
		`,"burrow":"` + pinID + `"`,
		`,"pin":"` + pinVersion + `"`,
		`,"vectors":null,"burrow":"` + pinID + `","pin":"` + pinVersion + `"`,
	} {
		msg := wantError(t, do(h, "POST", "/v1/lookup", `{"contract":`+contractJSON+extra+`}`, nil), 400, "invalid_request")
		if msg != "burrow and pin require vectors" {
			t.Errorf("%s: msg %q", extra, msg)
		}
	}
}

func TestLookupPinHalf400(t *testing.T) {
	api, got := gateAPI(t)
	h, _ := testHandler(api)
	vecs := gateVectors(gateHappy, gateFailure)
	for _, extra := range []string{`,"burrow":"` + pinID + `"`, `,"pin":"` + pinVersion + `"`, `,"burrow":"` + pinID + `","pin":null`} {
		msg := wantError(t, do(h, "POST", "/v1/lookup", gateBody(vecs, extra), nil), 400, "invalid_request")
		if msg != "burrow and pin must be given together" {
			t.Errorf("%s: msg %q", extra, msg)
		}
	}
	if len(*got) != 0 {
		t.Fatal("gate called")
	}
}

func TestLookupPinMalformed400(t *testing.T) {
	api, got := gateAPI(t)
	h, _ := testHandler(api)
	vecs := gateVectors(gateHappy, gateFailure)
	pin := func(id, v string) string {
		b, _ := json.Marshal(map[string]string{"burrow": id, "pin": v})
		return "," + strings.TrimSuffix(strings.TrimPrefix(string(b), "{"), "}")
	}
	hex64 := strings.Repeat("ab", 32)
	for name, extra := range map[string]string{
		"12 hex id":       pin("hmac/signature/verify@ab12cd34ef56", pinVersion),
		"bv2 version":     pin(pinID, "bv2-"+hex64),
		"uppercase id":    pin("hmac/signature/verify@"+strings.ToUpper(hex64), pinVersion),
		"uppercase pin":   pin(pinID, "bv1-"+strings.ToUpper(hex64)),
		"traversal":       pin("../../etc/passwd@"+hex64, pinVersion),
		"trailing nl":     pin(pinID+"\n", pinVersion),
		"empty":           pin("", ""),
		"short version":   pin(pinID, "bv1-abc"),
		"no path segment": pin("hmac@"+hex64, pinVersion),
	} {
		msg := wantError(t, do(h, "POST", "/v1/lookup", gateBody(vecs, extra), nil), 400, "invalid_request")
		if !strings.HasPrefix(msg, "pin ") {
			t.Errorf("%s: msg %q", name, msg)
		}
	}
	if len(*got) != 0 {
		t.Fatal("gate called")
	}
	if rec := do(h, "POST", "/v1/lookup", gateBody(vecs, pin(pinID, pinVersion)), nil); rec.Code != 200 {
		t.Fatalf("valid pin: %d %s", rec.Code, rec.Body)
	}
	if len(*got) != 1 || (*got)[0].Pin == nil || *(*got)[0].Pin != (gate.Pin{ID: pinID, Version: pinVersion}) {
		t.Fatalf("pin handed over: %+v", *got)
	}
	if len((*got)[0].Vectors) != 2 || (*got)[0].Vectors[0].Name != "v0" || (*got)[0].Vectors[1].Category != "failure" {
		t.Fatalf("vectors not prepared: %+v", (*got)[0].Vectors)
	}
}

// hmacHit is a gate hit on the hmac example whose requester asked with the inputs in the order signature, key,
// message (so the input map is not the identity).
func hmacHit(t *testing.T) (GateResult, contract.Contract) {
	t.Helper()
	c, _ := hmacFixture(t)
	k, err := c.Key()
	if err != nil {
		t.Fatal(err)
	}
	body := hmacBody(t)
	sum := sha256.Sum256([]byte(body))
	content := hex.EncodeToString(sum[:])
	bv, err := gate.BundleVersion(content)
	if err != nil {
		t.Fatal(err)
	}
	n := len(body)
	chosen, rule := k.String(), "only_pass"
	ver := time.Date(2026, 10, 25, 18, 30, 0, 0, time.FixedZone("x", -7*3600))
	o := gate.Outcome{
		Result: "hit", Winner: &gate.Candidate{Key: k, Contract: c, FoundBy: "exact"},
		Rendering:     &gate.Served{Version: 2, Body: body, ContentHash: content, BehaviorHash: strings.Repeat("b", 64), VerifiedAt: ver},
		Mapping:       gate.Mapping{Input: []int{1, 2, 0}, Output: []int{0}},
		BundleVersion: bv,
		Trail: gate.Trail{RequestID: "0123456789abcdef", Key: k.String(), KeyHash: k.Hash, Embedding: "used",
			Candidates: []gate.TrailCandidate{{Key: k.String(), FoundBy: "exact", Served: true, TypeGate: "pass",
				Prefilter: "skipped", VectorGate: gate.VectorGate{Status: "pass", Passed: 4, Total: 4, MS: 3},
				BundleVersion: &bv, BodyBytes: &n}},
			Verdict: gate.Verdict{Result: "hit", Chosen: &chosen, Rule: &rule}, MS: 9},
	}
	return GateResult{Outcome: o, TrailID: 4711, Stored: &c, Key: k.String()}, c
}

var (
	bundleIDRE      = regexp.MustCompile(`^[a-z][a-z0-9_]*(/[a-z][a-z0-9_]*)+@[0-9a-f]{64}$`)
	bundleVersionRE = regexp.MustCompile(`^bv1-[0-9a-f]{64}$`)
)

// checkHit checks every field of a hit response against the stored contract c, the served body and the maps.
func checkHit(t *testing.T, m map[string]any, c contract.Contract, body string, version float64, inputMap []any) {
	t.Helper()
	k, _ := c.Key()
	if m["gate"] != "vectors" || m["result"] != "hit" || m["reason"] != nil || m["outcome"] != "exact" || m["key"] != k.String() ||
		m["eligible"] != true || m["awaiting_confirmation"] != false {
		t.Fatalf("top fields %v", m)
	}
	b, ok := m["bundle"].(map[string]any)
	if !ok {
		t.Fatalf("bundle %v", m["bundle"])
	}
	if len(b) != 8 {
		t.Errorf("bundle has %d fields: %v", len(b), b)
	}
	sum := sha256.Sum256([]byte(body))
	content := hex.EncodeToString(sum[:])
	wantVersion, _ := gate.BundleVersion(content)
	id, _ := b["id"].(string)
	if id != k.Path+"@"+k.Hash || !bundleIDRE.MatchString(id) || b["version"] != wantVersion || !bundleVersionRE.MatchString(wantVersion) {
		t.Errorf("bundle id %v version %v", b["id"], b["version"])
	}
	root, _ := b["root"].(map[string]any)
	if len(root) != 6 || root["key"] != k.String() || root["lang"] != "go" || root["rendering_version"] != version ||
		root["content_hash"] != content || !behaviorHashRE.MatchString(fmt.Sprint(root["behavior_hash"])) {
		t.Errorf("root %v", root)
	}
	if !reflect.DeepEqual(root["contract"], m["contract"]) {
		t.Errorf("root contract %v, top contract %v", root["contract"], m["contract"])
	}
	ct, _ := m["contract"].(map[string]any)
	for _, f := range []string{"inputs", "outputs", "effects", "traits", "failures"} {
		if _, ok := ct[f].([]any); !ok {
			t.Errorf("contract.%s = %v, want array", f, ct[f])
		}
	}
	files, _ := b["files"].([]any)
	if len(files) != 2 {
		t.Fatalf("files %v", b["files"])
	}
	f0, _ := files[0].(map[string]any)
	f1, _ := files[1].(map[string]any)
	if len(f0) != 3 || f0["path"] != "body.go" || f0["role"] != "root" || f0["content"] != body {
		t.Errorf("files[0] %v", f0)
	}
	if f1["path"] != "types.go" || f1["role"] != "glue" || !strings.Contains(fmt.Sprint(f1["content"]), "type In struct") {
		t.Errorf("files[1] %v", f1)
	}
	if h, ok := b["helpers"].([]any); !ok || len(h) != 0 {
		t.Errorf("helpers %v", b["helpers"])
	}
	var order []any
	for _, in := range c.Inputs {
		order = append(order, in.Name)
	}
	if !reflect.DeepEqual(b["param_order"], order) || !reflect.DeepEqual(b["input_map"], inputMap) ||
		!reflect.DeepEqual(b["output_map"], []any{float64(0)}) {
		t.Errorf("param_order %v input_map %v output_map %v", b["param_order"], b["input_map"], b["output_map"])
	}
	r, _ := m["rendering"].(map[string]any)
	if r["body"] != body || r["lang"] != "go" || r["version"] != version || r["content_hash"] != content {
		t.Errorf("rendering %v", r)
	}
	tr, _ := m["trail"].(map[string]any)
	if id, _ := tr["id"].(float64); id <= 0 {
		t.Errorf("trail.id %v", tr["id"])
	}
	cands, _ := tr["candidates"].([]any)
	var keys []any
	for _, cd := range cands {
		keys = append(keys, cd.(map[string]any)["key"])
	}
	if !reflect.DeepEqual(m["considered"], keys) || len(keys) == 0 {
		t.Errorf("considered %v, trail keys %v", m["considered"], keys)
	}
}

func TestLookupHitShape(t *testing.T) {
	res, c := hmacHit(t)
	api := okAPI()
	var in GateInput
	api.gate = func(_ context.Context, g GateInput) (GateResult, error) {
		in = g
		return res, nil
	}
	h, _ := testHandler(api)
	// the requester's contract lists the inputs as signature, key, message
	req := `{"contract":{"verb":"Verify","object":"HMAC.Signature","inputs":[{"name":"signature","type":"bytes"},` +
		`{"name":"key","type":"bytes"},{"name":"message","type":"bytes"}],"outputs":["bool"],"effects":[],` +
		`"traits":["constant time","sha256"],"failures":["invalid_input"]},"vectors":[{"input":["AA==","AA==","AA=="],` +
		`"expect":{"output":[false]}},{"input":["AA==","","AA=="],"expect":{"failure":"invalid_input"}}]}`
	rec := do(h, "POST", "/v1/lookup", req, nil)
	if rec.Code != 200 {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	checkHeaders(t, rec)
	m := decodeMap(t, rec)
	checkHit(t, m, c, hmacBody(t), 2, []any{float64(1), float64(2), float64(0)})
	if r := m["rendering"].(map[string]any); r["verified_at"] != "2026-10-26T01:30:00Z" {
		t.Errorf("verified_at %v", r["verified_at"])
	}
	if tr := m["trail"].(map[string]any); tr["id"] != float64(4711) {
		t.Errorf("trail id %v", tr["id"])
	}
	if in.Contract.Inputs[0].Name != "signature" || len(in.Vectors) != 2 || in.Pin != nil {
		t.Fatalf("gate input %+v", in)
	}
	// a pinned candidate with the requester's key is exact; any other winner is similar
	res.Outcome.Winner.FoundBy = "pinned"
	m = decodeMap(t, do(h, "POST", "/v1/lookup", req, nil))
	if m["outcome"] != "exact" {
		t.Fatalf("pinned own key: %v", m["outcome"])
	}
	res.Outcome.Trail.KeyHash = strings.Repeat("0", 64)
	if m = decodeMap(t, do(h, "POST", "/v1/lookup", req, nil)); m["outcome"] != "similar" {
		t.Fatalf("pinned other key: %v", m["outcome"])
	}
	res.Outcome.Winner.FoundBy = "embedding"
	if m = decodeMap(t, do(h, "POST", "/v1/lookup", req, nil)); m["outcome"] != "similar" {
		t.Fatalf("embedding: %v", m["outcome"])
	}
	// a body that cannot be rendered into a bundle is never answered
	res.Outcome.Rendering.Body = "package main\nfunc Run( {"
	rec = do(h, "POST", "/v1/lookup", req, nil)
	wantError(t, rec, 500, "internal")
	if strings.Contains(rec.Body.String(), "package main") {
		t.Fatalf("body in error: %s", rec.Body)
	}
}

// requestSuite is the hmac suite without the vectors over the per-vector cap of a lookup request.
func requestSuite(t *testing.T, s vector.Suite) string {
	t.Helper()
	var out vector.Suite
	for _, v := range s {
		if b, _ := json.Marshal(v); len(b) <= gate.MaxVectorBytes {
			out = append(out, v)
		}
	}
	b, err := json.Marshal(out)
	if err != nil || len(out) < 2 {
		t.Fatalf("suite %d %v", len(out), err)
	}
	return string(b)
}

// The real service: the gate runs the stored hmac body with the local Go runner, the trail is stored, and the
// response carries the stored trail's id and the HTTP request id.
func TestLookupHitShapeReal(t *testing.T) {
	needLocalGo(t)
	st, pool := newTestStorePool(t)
	c, suite := hmacFixture(t)
	putCandidateV1(t, st, c, suite)
	putVerifiedLang(t, st, c, suite, "go", hmacBody(t), refBehavior)
	svc := localGateService(t, st, nil)
	h, logs := testHandler(svc)
	cj, _ := json.Marshal(c)
	rec := do(h, "POST", "/v1/lookup", `{"contract":`+string(cj)+`,"vectors":`+requestSuite(t, suite)+`}`, nil)
	if rec.Code != 200 {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	m := decodeMap(t, rec)
	checkHit(t, m, c, hmacBody(t), 2, []any{float64(0), float64(1), float64(2)})
	tr := m["trail"].(map[string]any)
	if tr["request_id"] != rec.Header().Get("X-Request-Id") {
		t.Fatalf("trail.request_id %v, X-Request-Id %q", tr["request_id"], rec.Header().Get("X-Request-Id"))
	}
	row := loadTrail(t, pool, int64(tr["id"].(float64)))
	if row.result != "hit" {
		t.Fatalf("row %+v", row)
	}
	if strings.Contains(logs.String(), "HMAC") || strings.Contains(logs.String(), "hmac") {
		t.Fatalf("log leaks:\n%s", logs)
	}
	// the legacy mode over the same service: exact, no gate
	rec = do(h, "POST", "/v1/lookup", `{"contract":`+string(cj)+`}`, nil)
	m = decodeMap(t, rec)
	if m["gate"] != "legacy" || m["outcome"] != "exact" || m["trail"] != nil {
		t.Fatalf("legacy %v", m)
	}
}

// A gate hit carries the service's awaiting_confirmation, and a cross check with no candidate list serves [].
func TestLookupHitAwaitingAndCrossCheck(t *testing.T) {
	res, c := hmacHit(t)
	res.AwaitingConfirmation = true
	res.Outcome.Trail.CrossCheck = &gate.CrossCheck{Generator: "gen/v1", Seed: strings.Repeat("0", 16), Inputs: 200, Status: "error"}
	api := okAPI()
	api.gate = func(context.Context, GateInput) (GateResult, error) { return res, nil }
	h, _ := testHandler(api)
	cj, _ := json.Marshal(c)
	rec := do(h, "POST", "/v1/lookup", `{"contract":`+string(cj)+`,"vectors":[{"input":["AA==","AA==","AA=="],"expect":{"output":[false]}},`+
		`{"input":["AA==","","AA=="],"expect":{"failure":"invalid_input"}}]}`, nil)
	m := decodeMap(t, rec)
	if rec.Code != 200 || m["result"] != "hit" || m["awaiting_confirmation"] != true {
		t.Fatalf("%d awaiting_confirmation %v: %s", rec.Code, m["awaiting_confirmation"], rec.Body)
	}
	cc, _ := m["trail"].(map[string]any)["cross_check"].(map[string]any)
	if cands, ok := cc["candidates"].([]any); !ok || len(cands) != 0 {
		t.Fatalf("cross_check.candidates %#v", cc["candidates"])
	}
	if res.Outcome.Trail.CrossCheck.Candidates != nil {
		t.Fatal("the service's trail was changed")
	}
}

// A real hit whose stored function has three outputs of distinct types: the requester lists both the inputs
// and the outputs in another order, so output_map is neither the identity, nor the input map, nor its own inverse.
// The key is the same (the canonical form does not depend on the order), so the stored function is the exact
// candidate. The requester's vectors only pass when the engine applies the map as documented, and the response must carry it.
func TestLookupHitOutputMapReal(t *testing.T) {
	needLocalGo(t)
	st, _ := newTestStorePool(t)
	stored := contract.Contract{Verb: "Describe", Object: "Text.Repeat",
		Inputs:  []contract.Param{{Name: "s", Type: "string"}, {Name: "n", Type: "int64"}},
		Outputs: []string{"int64", "string", "bool"}}
	suite, err := vector.Load(strings.NewReader(`[{"name":"v0","category":"happy","input":["ab",2],"expect":{"output":[4,"ab!",true]}}]`))
	if err != nil {
		t.Fatal(err)
	}
	body := "package main\n\nfunc Run(in In) (Out, error) {\n\treturn Out{R0: in.N + int64(len(in.S)), R1: in.S + \"!\", R2: in.N > 0}, nil\n}\n"
	putCandidateV1(t, st, stored, suite)
	putVerifiedLang(t, st, stored, suite, "go", body, refBehavior)
	h, _ := testHandler(localGateService(t, st, nil))
	req := `{"contract":{"verb":"Describe","object":"Text.Repeat","inputs":[{"name":"n","type":"int64"},` +
		`{"name":"s","type":"string"}],"outputs":["bool","int64","string"],"effects":[],"traits":[],"failures":[]},` +
		`"vectors":[{"input":[2,"ab"],"expect":{"output":[true,4,"ab!"]}},{"input":[0,""],"expect":{"output":[false,0,"!"]}}]}`
	rec := do(h, "POST", "/v1/lookup", req, nil)
	m := decodeMap(t, rec)
	if rec.Code != 200 || m["result"] != "hit" || m["outcome"] != "exact" {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	b := m["bundle"].(map[string]any)
	// stored output i is requester output output_map[i]: int64 -> 1, string -> 2, bool -> 0
	if !reflect.DeepEqual(b["output_map"], []any{float64(1), float64(2), float64(0)}) ||
		!reflect.DeepEqual(b["input_map"], []any{float64(1), float64(0)}) ||
		!reflect.DeepEqual(b["param_order"], []any{"s", "n"}) {
		t.Fatalf("param_order %v input_map %v output_map %v", b["param_order"], b["input_map"], b["output_map"])
	}
}

// A real hit whose requester lists the three inputs (distinct types) rotated: input_map is a 3-cycle, which differs
// from its own inverse (a swap does not), so the response must carry the engine's map and not its inverse. The
// requester's vectors only pass when the engine feeds stored input i from requester input input_map[i].
func TestLookupHitInputMapThreeCycleReal(t *testing.T) {
	needLocalGo(t)
	st, _ := newTestStorePool(t)
	stored := contract.Contract{Verb: "Score", Object: "Text.Weighted",
		Inputs:  []contract.Param{{Name: "s", Type: "string"}, {Name: "n", Type: "int64"}, {Name: "b", Type: "bool"}},
		Outputs: []string{"int64"}}
	suite, err := vector.Load(strings.NewReader(`[{"name":"v0","category":"happy","input":["ab",3,true],"expect":{"output":[108]}}]`))
	if err != nil {
		t.Fatal(err)
	}
	body := "package main\n\nfunc Run(in In) (Out, error) {\n\tr := 2*in.N + int64(len(in.S))\n\tif in.B {\n\t\tr += 100\n\t}\n" +
		"\treturn Out{R0: r}, nil\n}\n"
	putCandidateV1(t, st, stored, suite)
	putVerifiedLang(t, st, stored, suite, "go", body, refBehavior)
	h, _ := testHandler(localGateService(t, st, nil))
	req := `{"contract":{"verb":"Score","object":"Text.Weighted","inputs":[{"name":"n","type":"int64"},` +
		`{"name":"b","type":"bool"},{"name":"s","type":"string"}],"outputs":["int64"],"effects":[],"traits":[],"failures":[]},` +
		`"vectors":[{"input":[3,true,"ab"],"expect":{"output":[108]}},{"input":[5,false,""],"expect":{"output":[10]}},` +
		`{"input":[0,false,"abcd"],"expect":{"output":[4]}}]}`
	rec := do(h, "POST", "/v1/lookup", req, nil)
	m := decodeMap(t, rec)
	if rec.Code != 200 || m["result"] != "hit" || m["outcome"] != "exact" {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	b := m["bundle"].(map[string]any)
	// stored input i is requester input input_map[i]: s -> 2, n -> 0, b -> 1 (the inverse would be [1, 2, 0])
	if !reflect.DeepEqual(b["input_map"], []any{float64(2), float64(0), float64(1)}) ||
		!reflect.DeepEqual(b["param_order"], []any{"s", "n", "b"}) || !reflect.DeepEqual(b["output_map"], []any{float64(0)}) {
		t.Fatalf("param_order %v input_map %v output_map %v", b["param_order"], b["input_map"], b["output_map"])
	}
}

func TestLookupMissShapes(t *testing.T) {
	c, _ := hmacFixture(t)
	k, _ := c.Key()
	for _, reason := range []string{"not_eligible", "no_candidate", "all_failed", "ambiguous"} {
		for _, awaiting := range []bool{false, true} {
			api := okAPI()
			res := missResult(t, c, reason, "0123456789abcdef")
			res.AwaitingConfirmation = awaiting
			if reason == "all_failed" || reason == "ambiguous" {
				ff := 1
				res.Outcome.Trail.Candidates = []gate.TrailCandidate{
					{Key: k.String(), FoundBy: "exact", Served: true, TypeGate: "pass", Prefilter: "skipped",
						VectorGate: gate.VectorGate{Status: "fail", Passed: 1, Total: 2, FirstFailed: &ff}},
					{Key: "string/whitespace/trim@58ab01cd9e22", FoundBy: "embedding", Rank: 1, Served: true, TypeGate: "signature",
						Prefilter: "skipped", VectorGate: gate.VectorGate{Status: "skipped"}}}
			}
			api.gate = func(context.Context, GateInput) (GateResult, error) { return res, nil }
			h, _ := testHandler(api)
			cj, _ := json.Marshal(c)
			body := `{"contract":` + string(cj) + `,"vectors":[{"input":["AA==","AA==","AA=="],"expect":{"output":[false]}},` +
				`{"input":["","AA==","AA=="],"expect":{"failure":"invalid_input"}}]}`
			m := decodeMap(t, do(h, "POST", "/v1/lookup", body, nil))
			if m["gate"] != "vectors" || m["result"] != "miss" || m["reason"] != reason || m["outcome"] != "none" ||
				m["awaiting_confirmation"] != awaiting || m["eligible"] != (reason != "not_eligible") {
				t.Fatalf("%s: %v", reason, m)
			}
			for _, f := range []string{"bundle", "key", "contract", "rendering"} {
				if v, ok := m[f]; !ok || v != nil {
					t.Errorf("%s: %s = %v present %v, want null", reason, f, v, ok)
				}
			}
			cons, ok := m["considered"].([]any)
			if !ok || len(cons) != len(res.Outcome.Trail.Candidates) {
				t.Fatalf("%s: considered %v", reason, m["considered"])
			}
			for i, cd := range res.Outcome.Trail.Candidates {
				if cons[i] != cd.Key {
					t.Errorf("%s: considered[%d] %v", reason, i, cons[i])
				}
			}
			tr, _ := m["trail"].(map[string]any)
			if tr["id"] != float64(7) {
				t.Errorf("%s: trail.id %v", reason, tr["id"])
			}
			if cands, ok := tr["candidates"].([]any); !ok || len(cands) != len(cons) {
				t.Errorf("%s: trail.candidates %v", reason, tr["candidates"])
			}
			if v := tr["verdict"].(map[string]any); v["reason"] != reason || v["chosen"] != nil || v["rule"] != nil {
				t.Errorf("%s: verdict %v", reason, v)
			}
		}
	}
}

func TestLookupGateBusy429(t *testing.T) {
	// the real service: two gate lookups hold the slots, the third is 429 at once
	svc := New(nil, nil, nil, sandbox.Runner{})
	hold, entered := make(chan struct{}), make(chan struct{}, 2)
	svc.gateFn = func(ctx context.Context, _ *gate.Engine, _ gate.Request) (gate.Outcome, error) {
		entered <- struct{}{}
		<-hold
		return gate.Outcome{}, errScripted
	}
	h, logs := testHandler(svc)
	body := gateBody(gateVectors(gateHappy, gateFailure), "")
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			do(h, "POST", "/v1/lookup", body, nil)
		}()
	}
	<-entered
	<-entered
	rec := do(h, "POST", "/v1/lookup", body, nil)
	close(hold)
	wg.Wait()
	msg := wantError(t, rec, 429, "busy")
	if rec.Header().Get("Retry-After") != "30" || msg != "too many gate lookups in flight, retry later" {
		t.Fatalf("Retry-After %q msg %q", rec.Header().Get("Retry-After"), msg)
	}
	if !strings.Contains(logs.String(), "POST /v1/lookup 429 ") || !strings.Contains(logs.String(), "class=busy") {
		t.Fatalf("log %s", logs)
	}
}

func TestLookupGateEmbedder502(t *testing.T) {
	for name, tc := range map[string]struct {
		err   error
		class string
	}{
		"embedder": {fmt.Errorf("gate nearest: embed %s: %w", marker, catalog.ErrEmbedder), "upstream:embedder"},
		"timeout":  {fmt.Errorf("gate nearest: %w", catalog.ErrEmbedderTimeout), "upstream:embedder_timeout"},
	} {
		api := okAPI()
		api.gate = func(context.Context, GateInput) (GateResult, error) { return GateResult{}, tc.err }
		h, logs := testHandler(api)
		rec := do(h, "POST", "/v1/lookup", gateBody(gateVectors(gateHappy, gateFailure), ""), nil)
		if msg := wantError(t, rec, 502, "upstream"); msg != "upstream failure" || strings.Contains(rec.Body.String(), marker) {
			t.Errorf("%s: %s", name, rec.Body)
		}
		if !strings.Contains(logs.String(), "class="+tc.class) || strings.Contains(logs.String(), marker) {
			t.Errorf("%s: log %s", name, logs)
		}
	}
}

func TestLookupTrailFailure500(t *testing.T) {
	api := okAPI()
	api.gate = func(context.Context, GateInput) (GateResult, error) {
		return GateResult{}, ErrGateTrail
	}
	h, logs := testHandler(api)
	rec := do(h, "POST", "/v1/lookup", gateBody(gateVectors(gateHappy, gateFailure), ""), nil)
	if msg := wantError(t, rec, 500, "internal"); msg != "the lookup trail could not be stored" {
		t.Fatalf("msg %q", msg)
	}
	if !strings.Contains(logs.String(), "POST /v1/lookup 500 ") || !strings.HasSuffix(strings.TrimSpace(logs.String()), "class=gate_trail_failed") {
		t.Fatalf("log %s", logs)
	}
}

// The real service: a hit on a function that is not stored makes the database refuse the trail row; the answer is
// a 500 and nothing of the request or the database error reaches the response or the log.
func TestLookupTrailFailure500Real(t *testing.T) {
	st, _ := newTestStorePool(t)
	c, suite := hmacFixture(t)
	c.Verb = "SecretVerbText"
	svc := New(st, nil, nil, sandbox.Runner{})
	svc.gateFn = scripted(hitOutcome(t, c), nil)
	h, logs := testHandler(svc)
	cj, _ := json.Marshal(c)
	rec := do(h, "POST", "/v1/lookup", `{"contract":`+string(cj)+`,"vectors":`+requestSuite(t, suite)+`}`, nil)
	if msg := wantError(t, rec, 500, "internal"); msg != "the lookup trail could not be stored" {
		t.Fatalf("msg %q", msg)
	}
	for _, bad := range []string{"SecretVerbText", "secretverbtext", "Failing row", "hit_hash", "body"} {
		if strings.Contains(rec.Body.String()+logs.String(), bad) {
			t.Fatalf("leaks %q: %s %s", bad, rec.Body, logs)
		}
	}
	if !strings.Contains(logs.String(), "class=gate_trail_failed") {
		t.Fatalf("log %s", logs)
	}
}

func TestLookupRequestIDInTrail(t *testing.T) {
	api, got := gateAPI(t)
	h, _ := testHandler(api)
	for i := 0; i < 3; i++ {
		rec := do(h, "POST", "/v1/lookup", gateBody(gateVectors(gateHappy, gateFailure), ""), map[string]string{"X-Request-Id": "ffffffffffffffff"})
		m := decodeMap(t, rec)
		tr, _ := m["trail"].(map[string]any)
		id := rec.Header().Get("X-Request-Id")
		if !requestIDRE.MatchString(id) || tr["request_id"] != id || id == "ffffffffffffffff" {
			t.Fatalf("X-Request-Id %q trail.request_id %v", id, tr["request_id"])
		}
	}
	if len(*got) != 3 {
		t.Fatalf("calls %d", len(*got))
	}
}

func provBody(prov string) string {
	return strings.TrimSuffix(storeBody("b"), "}") + `,"provenance":` + prov + `}`
}

// invalidProvenance lists provenance objects that are a 400, each with the message.
var invalidProvenance = map[string][2]string{
	"at in run id":     {`{"project":"news-site","run_id":"a@b","leaf_id":"l12"}`, "provenance.run_id is invalid"},
	"space in project": {`{"project":"news site","run_id":"r1","leaf_id":"l12"}`, "provenance.project is invalid"},
	"65 chars leaf":    {`{"project":"p","run_id":"r1","leaf_id":"` + strings.Repeat("l", 65) + `"}`, "provenance.leaf_id is invalid"},
	"missing leaf":     {`{"project":"p","run_id":"r1"}`, "provenance.leaf_id is invalid"},
	"empty project":    {`{"project":"","run_id":"r1","leaf_id":"l"}`, "provenance.project is invalid"},
	"null run id":      {`{"project":"p","run_id":null,"leaf_id":"l"}`, "provenance.run_id is invalid"},
	"number leaf":      {`{"project":"p","run_id":"r1","leaf_id":12}`, "provenance.leaf_id is invalid"},
	"unknown key":      {`{"project":"p","run_id":"r1","leaf_id":"l","source":"x"}`, "provenance has an unknown field"},
	"case variant":     {`{"Project":"p","run_id":"r1","leaf_id":"l"}`, "provenance has an unknown field"},
	"not an object":    {`"p@r1"`, "provenance must be an object with project, run_id and leaf_id"},
	"array":            {`[]`, "provenance must be an object with project, run_id and leaf_id"},
	"empty object":     {`{}`, "provenance.project is invalid"},
}

func TestStoreProvenanceField(t *testing.T) {
	api := okAPI()
	var got []StoreInput
	api.storeIn = func(_ context.Context, in StoreInput) (StoreResult, error) {
		got = append(got, in)
		return StoreResult{Key: "k@bc103e9a75b9", Status: "verified", Version: 1, Provenance: in.Provenance}, nil
	}
	h, _ := testHandler(api)
	m := decodeMap(t, do(h, "POST", "/v1/store", provBody(`{"project":"news-site","run_id":"20261025T1830Z-7","leaf_id":"l12"}`), nil))
	want := map[string]any{"project": "news-site", "run_id": "20261025T1830Z-7", "leaf_id": "l12"}
	if !reflect.DeepEqual(m["provenance"], want) {
		t.Fatalf("echo %v", m["provenance"])
	}
	if len(got) != 1 || got[0].Provenance == nil || *got[0].Provenance != (catalog.Provenance{Project: "news-site", RunID: "20261025T1830Z-7", LeafID: "l12"}) {
		t.Fatalf("service got %+v", got)
	}
	for _, body := range []string{storeBody("b"), provBody(`null`)} {
		m = decodeMap(t, do(h, "POST", "/v1/store", body, nil))
		if v, ok := m["provenance"]; !ok || v != nil {
			t.Fatalf("absent: %v", m)
		}
	}
	if len(got) != 3 || got[1].Provenance != nil || got[2].Provenance != nil {
		t.Fatalf("absent provenance handed over: %+v", got[1:])
	}
	for name, tc := range invalidProvenance {
		msg := wantError(t, do(h, "POST", "/v1/store", provBody(tc[0]), nil), 400, "invalid_request")
		if msg != tc[1] {
			t.Errorf("%s: msg %q, want %q", name, msg, tc[1])
		}
	}
	if len(got) != 3 {
		t.Fatalf("invalid provenance reached the service: %d calls", len(got))
	}
}

func TestGenerateProvenanceField(t *testing.T) {
	api, got := genAPI(GenerateStartInfo{ID: buildID, Key: genKey, Lang: "go", Status: "queued", VectorsSource: "model"})
	h, _ := testHandler(api)
	m := decodeMap(t, do(h, "POST", "/v1/generate", genBody(`,"provenance":{"project":"news-site","run_id":"r:1","leaf_id":"l12"}`), nil))
	if !reflect.DeepEqual(m["provenance"], map[string]any{"project": "news-site", "run_id": "r:1", "leaf_id": "l12"}) {
		t.Fatalf("echo %v", m)
	}
	if len(*got) != 1 || (*got)[0].Provenance == nil || (*got)[0].Provenance.RunID != "r:1" {
		t.Fatalf("service got %+v", *got)
	}
	m = decodeMap(t, do(h, "POST", "/v1/generate", genBody(``), nil))
	if v, ok := m["provenance"]; !ok || v != nil || (*got)[1].Provenance != nil {
		t.Fatalf("absent: %v", m)
	}
	for name, tc := range invalidProvenance {
		msg := wantError(t, do(h, "POST", "/v1/generate", genBody(`,"provenance":`+tc[0]), nil), 400, "invalid_request")
		if msg != tc[1] {
			t.Errorf("%s: msg %q, want %q", name, msg, tc[1])
		}
	}
	if len(*got) != 2 {
		t.Fatalf("invalid provenance reached the service: %d calls", len(*got))
	}
	// the served answer echoes it too
	api, _ = genAPI(GenerateStartInfo{Key: genKey, Lang: "go", Status: "verified", Rendering: &RenderingInfo{Lang: "go", Version: 1, Body: "b"}})
	h, _ = testHandler(api)
	m = decodeMap(t, do(h, "POST", "/v1/generate", genBody(`,"provenance":{"project":"p","run_id":"r","leaf_id":"l"}`), nil))
	if m["provenance"] == nil || m["status"] != "verified" {
		t.Fatalf("served: %v", m)
	}
}

// A duplicate top-level key or one that differs from a field only by case never decides the mode or a field:
// encoding/json would take the last duplicate and match keys case-insensitively.
func TestTopLevelKeysExact400(t *testing.T) {
	api, gates := gateAPI(t)
	var stores []StoreInput
	api.storeIn = func(_ context.Context, in StoreInput) (StoreResult, error) {
		stores = append(stores, in)
		return StoreResult{Key: "k@bc103e9a75b9", Status: "verified", Version: 1}, nil
	}
	var gens []GenerateInput
	api.gen = func(_ context.Context, in GenerateInput) (GenerateStartInfo, error) {
		gens = append(gens, in)
		return GenerateStartInfo{ID: buildID, Key: genKey, Lang: "go", Status: "queued", VectorsSource: "model"}, nil
	}
	h, _ := testHandler(api)
	vecs := gateVectors(gateHappy, gateFailure)
	prov := `{"project":"p","run_id":"r","leaf_id":"l"}`
	cut := func(body string) string { return strings.TrimSuffix(body, "}") }
	for name, tc := range map[string][2]string{
		"lookup duplicate vectors":  {"/v1/lookup", gateBody(vecs, `,"vectors":null`)},
		"lookup case vectors":       {"/v1/lookup", gateBody(vecs, `,"VECTORS":null`)},
		"lookup duplicate contract": {"/v1/lookup", gateBody(vecs, `,"contract":null`)},
		"lookup case pin":           {"/v1/lookup", gateBody(vecs, `,"Pin":null`)},
		"store duplicate prov":      {"/v1/store", cut(provBody(prov)) + `,"provenance":null}`},
		"store case prov":           {"/v1/store", cut(provBody(prov)) + `,"Provenance":null}`},
		"store case body":           {"/v1/store", cut(storeBody("b")) + `,"Body":"c"}`},
		"generate duplicate prov":   {"/v1/generate", genBody(`,"provenance":` + prov + `,"provenance":null`)},
		"generate case prov":        {"/v1/generate", genBody(`,"provenance":` + prov + `,"Provenance":null`)},
		"generate case vectors":     {"/v1/generate", genBody(`,"Vectors":null`)},
	} {
		msg := wantError(t, do(h, "POST", tc[0], tc[1], nil), 400, "invalid_request")
		if !strings.Contains(msg, "duplicate key") && !strings.Contains(msg, "lowercase and exact") {
			t.Errorf("%s: msg %q", name, msg)
		}
	}
	if len(*gates) != 0 || len(stores) != 0 || len(gens) != 0 {
		t.Fatalf("an ambiguous request reached the service: %d %d %d", len(*gates), len(stores), len(gens))
	}
	// the normal requests are unchanged
	if rec := do(h, "POST", "/v1/lookup", gateBody(vecs, ""), nil); rec.Code != 200 || len(*gates) != 1 {
		t.Fatalf("gate lookup: %d %s", rec.Code, rec.Body)
	}
	if rec := do(h, "POST", "/v1/store", provBody(prov), nil); rec.Code != 200 || len(stores) != 1 || stores[0].Provenance == nil {
		t.Fatalf("store: %d %s", rec.Code, rec.Body)
	}
	if rec := do(h, "POST", "/v1/generate", genBody(`,"provenance":`+prov), nil); rec.Code != 202 || len(gens) != 1 {
		t.Fatalf("generate: %d %s", rec.Code, rec.Body)
	}
	legacy := okAPI()
	legacy.gate = noGate(t)
	lh, _ := testHandler(legacy)
	if rec := do(lh, "POST", "/v1/lookup", `{"contract":`+gateContractJSON+`,"vectors":null}`, nil); rec.Code != 200 {
		t.Fatalf("legacy lookup: %d %s", rec.Code, rec.Body)
	}
	wantError(t, do(lh, "POST", "/v1/lookup", `{"contract":`+gateContractJSON+`,"vectors":null,"vectors":null}`, nil), 400, "invalid_request")
}

func TestGetProvenanceArray(t *testing.T) {
	at := time.Date(2026, 10, 25, 18, 30, 0, 0, time.FixedZone("x", 3600))
	for _, recs := range [][]catalog.ProvenanceRecord{nil, {
		{Provenance: catalog.Provenance{Project: "p", RunID: "r", LeafID: "l"}, Source: "store", RecordedAt: at},
		{Provenance: catalog.Provenance{Project: "q", RunID: "s", LeafID: "m"}, Source: "generate", RecordedAt: at.Add(-time.Hour)},
	}} {
		api := okAPI()
		api.get = func(context.Context, string, string) (string, RenderingInfo, bool, error) {
			return "k@bc103e9a75b9", RenderingInfo{Lang: "go", Version: 1, Body: "b", Provenance: recs}, true, nil
		}
		h, _ := testHandler(api)
		m := decodeMap(t, do(h, "GET", "/v1/functions/k%40bc103e9a75b9/go", "", nil))
		p, ok := m["provenance"].([]any)
		if !ok || len(p) != len(recs) || len(m) != 3 {
			t.Fatalf("provenance %v", m)
		}
		if len(recs) > 0 {
			want := map[string]any{"project": "p", "run_id": "r", "leaf_id": "l", "recorded_at": "2026-10-25T17:30:00Z"}
			if !reflect.DeepEqual(p[0], want) {
				t.Fatalf("provenance[0] %v", p[0])
			}
		}
	}
}

func TestBuildStatusProvenance(t *testing.T) {
	created := time.Date(2026, 10, 25, 1, 2, 3, 0, time.UTC)
	info := BuildInfo{ID: buildID, Key: genKey, Lang: "go", Status: "queued", Kind: "generate", CreatedAt: created,
		Provenance: &catalog.Provenance{Project: "news-site", RunID: "r1", LeafID: "l12"}}
	api := buildAPI()
	api.status = func(context.Context, string) (BuildInfo, error) { return info, nil }
	h, _ := testHandler(api)
	m := decodeMap(t, do(h, "GET", "/v1/builds/"+buildID, "", nil))
	if !reflect.DeepEqual(m["provenance"], map[string]any{"project": "news-site", "run_id": "r1", "leaf_id": "l12"}) {
		t.Fatalf("%v", m["provenance"])
	}
	info.Provenance = nil
	m = decodeMap(t, do(h, "GET", "/v1/builds/"+buildID, "", nil))
	if v, ok := m["provenance"]; !ok || v != nil {
		t.Fatalf("%v", m)
	}
}

func TestLookupLogNoBody(t *testing.T) {
	api, _ := gateAPI(t)
	h, logs := testHandler(api)
	hostile := strings.Replace(gateContractJSON, `"traits":[]`, `"traits":["`+marker+`"]`, 1)
	vecs := gateVectors(`{"name":"`+marker+`","input":["`+marker+`",1,"AA==",1.5,[1]],"expect":{"output":["`+marker+`"]}}`, gateFailure)
	do(h, "POST", "/v1/lookup", `{"contract":`+hostile+`,"vectors":`+vecs+`}`, nil)
	do(h, "POST", "/v1/lookup", `{"contract":`+hostile+`,"vectors":`+vecs+`,"burrow":"`+pinID+`","pin":"`+pinVersion+`"}`, nil)
	do(h, "POST", "/v1/lookup", `{"contract":`+hostile+`,"vectors":[{"input":["`+marker+`"],"expect":{"output":["x"]}}]}`, nil)
	api.gate = func(context.Context, GateInput) (GateResult, error) { return GateResult{}, ErrGateTrail }
	h2, logs2 := testHandler(api)
	do(h2, "POST", "/v1/lookup", `{"contract":`+hostile+`,"vectors":`+vecs+`}`, nil)
	out := logs.String() + logs2.String()
	for _, bad := range []string{marker, "Text.Left", "text/left/pad", "hmac/signature", pinVersion, "AA==", "too_long", "input"} {
		if strings.Contains(out, bad) {
			t.Errorf("log contains %q:\n%s", bad, out)
		}
	}
	lineRE := regexp.MustCompile(`^POST /v1/lookup (200|400|500) \d+(\.\d+)?(ns|µs|ms|s) 127\.0\.0\.1:5555 id=[0-9a-f]{16}( class=[a-z_]+)?$`)
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if len(lines) != 4 {
		t.Fatalf("lines %q", lines)
	}
	for _, l := range lines {
		if !lineRE.MatchString(l) {
			t.Errorf("line %q", l)
		}
	}
}

// wireExample decodes one testdata/gate_wire example strictly into v, then requires that encoding v gives back exactly
// the example: every field of the example is known, nothing is dropped, and the server emits no field (or null for
// an array) the example does not have.
func wireExample(t *testing.T, name string, v any) {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", "gate_wire", name))
	if err != nil {
		t.Fatal(err)
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	out, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	var want, got any
	if err := json.Unmarshal(b, &want); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(want, got) {
		t.Fatalf("%s does not round-trip:\nwant %v\ngot  %v", name, want, got)
	}
}

// exampleKey derives the intent key of a wire example's contract.
func exampleKey(t *testing.T, name string, c json.RawMessage) contract.IntentKey {
	t.Helper()
	ct, err := contract.Load(bytes.NewReader(c))
	if err != nil {
		t.Fatalf("%s: contract: %v", name, err)
	}
	k, err := ct.Key()
	if err != nil {
		t.Fatalf("%s: key: %v", name, err)
	}
	return k
}

// checkExampleTrail checks that a wire example trail names the example contract's key.
func checkExampleTrail(t *testing.T, name string, tr *gate.Trail, k contract.IntentKey) {
	t.Helper()
	if tr.Key != k.String() || tr.KeyHash != k.Hash {
		t.Errorf("%s: trail key %s %s, derived %s %s", name, tr.Key, tr.KeyHash, k.String(), k.Hash)
	}
	if tr.Pinned != nil && tr.Pinned.ID != gate.BundleID(k) {
		t.Errorf("%s: trail.pinned.id %s, derived %s", name, tr.Pinned.ID, gate.BundleID(k))
	}
}

func TestWireExamplesDecode(t *testing.T) {
	var req lookupRequest
	wireExample(t, "lookup_request.json", &req)
	// every example is about the request's contract; its derived key is the one the examples quote
	k := exampleKey(t, "lookup_request.json", req.Contract)
	if req.Burrow == nil || *req.Burrow != gate.BundleID(k) {
		t.Errorf("lookup_request.json: burrow is not %s", gate.BundleID(k))
	}
	for _, name := range []string{"lookup_hit.json", "lookup_miss.json", "lookup_legacy.json"} {
		var r lookupResponse
		wireExample(t, name, &r)
		if r.Contract != nil {
			cj, _ := json.Marshal(r.Contract)
			if ck := exampleKey(t, name, cj); ck != k {
				t.Errorf("%s: contract key %v, request contract key %v", name, ck, k)
			}
		}
		if r.Key != nil && *r.Key != k.String() {
			t.Errorf("%s: key %s, derived %s", name, *r.Key, k.String())
		}
		if r.Trail != nil {
			checkExampleTrail(t, name, r.Trail, k)
			var keys []string
			for _, c := range r.Trail.Candidates {
				keys = append(keys, c.Key)
			}
			if !reflect.DeepEqual(keys, r.Considered) {
				t.Errorf("%s: considered %v, trail keys %v", name, r.Considered, keys)
			}
		}
		if r.Bundle != nil {
			bv, err := gate.BundleVersion(r.Bundle.Root.ContentHash)
			sum := sha256.Sum256([]byte(r.Bundle.Files[0].Content))
			if err != nil || bv != r.Bundle.Version || hex.EncodeToString(sum[:]) != r.Bundle.Root.ContentHash ||
				!bundleIDRE.MatchString(r.Bundle.ID) || !strings.HasPrefix(r.Bundle.ID, *r.Key) {
				t.Errorf("%s: bundle identity %s %s", name, r.Bundle.ID, r.Bundle.Version)
			}
			cj, _ := json.Marshal(r.Bundle.Root.Contract)
			if exampleKey(t, name, cj) != k || r.Bundle.ID != gate.BundleID(k) || r.Bundle.Root.Key != k.String() {
				t.Errorf("%s: bundle id %s root key %s, derived %s", name, r.Bundle.ID, r.Bundle.Root.Key, gate.BundleID(k))
			}
		}
	}
	for _, name := range []string{"trail.json", "trail_cross_check.json", "trail_pinned.json"} {
		var tr gate.Trail
		wireExample(t, name, &tr)
		checkExampleTrail(t, name, &tr, k)
	}
	var p provenanceJSON
	wireExample(t, "provenance.json", &p)
	if err := (catalog.Provenance{Project: p.Project, RunID: p.RunID, LeafID: p.LeafID}).Validate(); err != nil {
		t.Fatal(err)
	}
	// the request example is accepted as it stands
	b, err := os.ReadFile(filepath.Join("testdata", "gate_wire", "lookup_request.json"))
	if err != nil {
		t.Fatal(err)
	}
	api, got := gateAPI(t)
	h, _ := testHandler(api)
	if rec := do(h, "POST", "/v1/lookup", string(b), nil); rec.Code != 200 || len(*got) != 1 || (*got)[0].Pin == nil {
		t.Fatalf("request example: %d %s", rec.Code, rec.Body)
	}
}
