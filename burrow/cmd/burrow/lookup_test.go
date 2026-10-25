package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/TeamGopher/burrow/catalog"
	"github.com/TeamGopher/burrow/contract"
	"github.com/TeamGopher/burrow/gate"
	"github.com/TeamGopher/burrow/server"
)

const (
	wordsContract  = `{"verb":"Count","object":"Text.Words","inputs":[{"name":"text","type":"string"}],"outputs":["int64"],"effects":[],"traits":[],"failures":[]}`
	tokensContract = `{"verb":"Count","object":"Text.Tokens","inputs":[{"name":"text","type":"string"}],"outputs":["int64"],"effects":[],"traits":[],"failures":[]}`
	wordsVectors   = `[{"input":["two words"],"expect":{"output":[2]}},{"input":[""],"expect":{"output":[0]}}]`
	lookupToken    = "0123456789abcdef0123456789abcdef0123456789abcdef"
)

// lookupFiles writes the contract and vectors files and returns their paths.
func lookupFiles(t *testing.T, c, v string) (string, string) {
	t.Helper()
	dir := t.TempDir()
	cp, vp := filepath.Join(dir, "contract.json"), filepath.Join(dir, "vectors.json")
	if err := os.WriteFile(cp, []byte(c), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(vp, []byte(v), 0o600); err != nil {
		t.Fatal(err)
	}
	return cp, vp
}

func mustContract(t *testing.T, text string) contract.Contract {
	t.Helper()
	c, err := contract.Load(strings.NewReader(text))
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// cliFakeLookup is a scripted lookup service that records what it was asked.
type cliFakeLookup struct {
	exact      server.LookupResult
	gate       server.GateResult
	err        error
	exactCalls int
	gateCalls  int
	gateIn     server.GateInput
	requestID  string
}

func (f *cliFakeLookup) LookupExact(_ context.Context, _ contract.Contract, lang string) (server.LookupResult, error) {
	f.exactCalls++
	if lang != "go" {
		return server.LookupResult{}, errors.New("lang " + lang)
	}
	return f.exact, f.err
}

func (f *cliFakeLookup) LookupGate(ctx context.Context, in server.GateInput) (server.GateResult, error) {
	f.gateCalls++
	f.gateIn, f.requestID = in, server.RequestID(ctx)
	return f.gate, f.err
}

// httpFake serves the HTTP handler from the same fake; the other API methods are never called.
type httpFake struct {
	server.API
	f *cliFakeLookup
}

func (h httpFake) LookupExact(ctx context.Context, c contract.Contract, lang string) (server.LookupResult, error) {
	return h.f.LookupExact(ctx, c, lang)
}

func (h httpFake) LookupGate(ctx context.Context, in server.GateInput) (server.GateResult, error) {
	return h.f.LookupGate(ctx, in)
}

// fakeLookupDeps hands out f and records the prefilter flag; with f nil the service must not be opened.
func fakeLookupDeps(t *testing.T, f *cliFakeLookup, prefilter *bool) lookupDeps {
	return lookupDeps{service: func(_ context.Context, pf bool, _ *atomic.Int64, _ func(string)) (lookupAPI, func(), error) {
		if f == nil {
			t.Error("service opened")
			return nil, nil, errors.New("no service")
		}
		if prefilter != nil {
			*prefilter = pf
		}
		return f, func() {}, nil
	}}
}

func runLookupArgs(t *testing.T, deps lookupDeps, args ...string) (int, string, string) {
	t.Helper()
	o, ok := parseLookupArgs(args)
	if !ok {
		t.Fatalf("%v: usage error", args)
	}
	var out, errb bytes.Buffer
	code := runLookup(context.Background(), o, deps, &out, &errb)
	return code, out.String(), errb.String()
}

// gateHit is a scripted hit with an exact and an embedding candidate that both passed and agreed.
func gateHit(t *testing.T) server.GateResult {
	t.Helper()
	c := mustContract(t, wordsContract)
	k, err := c.Key()
	if err != nil {
		t.Fatal(err)
	}
	content := strings.Repeat("c", 64)
	bv, err := gate.BundleVersion(content)
	if err != nil {
		t.Fatal(err)
	}
	n, m := 41, 52
	other := "text/tokens/count@0123456789ab"
	chosen, rule := k.String(), "exact_preferred"
	res := server.GateResult{TrailID: 4711, Key: k.String(), Stored: &c, Outcome: gate.Outcome{
		Result: "hit", Winner: &gate.Candidate{Key: k, Contract: c, FoundBy: "exact"},
		Rendering: &gate.Served{Version: 2, Body: "package main\n\nfunc Run(in In) (Out, error) { return Out{}, nil }\n", ContentHash: content, BehaviorHash: strings.Repeat("b", 64),
			VerifiedAt: time.Date(2026, 10, 25, 18, 30, 0, 0, time.UTC)},
		Mapping: gate.Mapping{Input: []int{0}, Output: []int{0}}, BundleVersion: bv,
		Trail: gate.Trail{ID: 4711, RequestID: "0123456789abcdef", Key: k.String(), KeyHash: k.Hash, Embedding: "used",
			Candidates: []gate.TrailCandidate{
				{Key: k.String(), FoundBy: "exact", Served: true, TypeGate: "pass", Prefilter: "skipped",
					VectorGate: gate.VectorGate{Status: "pass", Passed: 2, Total: 2, MS: 300}, BundleVersion: &bv, BodyBytes: &n},
				{Key: other, FoundBy: "embedding", Rank: 1, Served: true, TypeGate: "pass", Prefilter: "pass",
					VectorGate: gate.VectorGate{Status: "pass", Passed: 2, Total: 2, MS: 280}, BundleVersion: &bv, BodyBytes: &m},
			},
			CrossCheck: &gate.CrossCheck{Generator: "gen/v1", Seed: "00112233445566ff", Inputs: 200,
				Candidates: []string{k.String(), other}, Status: "agree"},
			Verdict: gate.Verdict{Result: "hit", Chosen: &chosen, Rule: &rule}, MS: 900},
	}}
	return res
}

// gateMiss is a scripted all_failed miss.
func gateMiss(t *testing.T) server.GateResult {
	t.Helper()
	c := mustContract(t, wordsContract)
	k, err := c.Key()
	if err != nil {
		t.Fatal(err)
	}
	first, reason := 1, "all_failed"
	return server.GateResult{TrailID: 4712, Outcome: gate.Outcome{Result: "miss", Reason: reason,
		Trail: gate.Trail{ID: 4712, RequestID: "0123456789abcdef", Key: k.String(), KeyHash: k.Hash, Embedding: "used",
			Candidates: []gate.TrailCandidate{
				{Key: k.String(), FoundBy: "exact", Served: true, TypeGate: "pass", Prefilter: "skipped",
					VectorGate: gate.VectorGate{Status: "fail", Passed: 1, Total: 2, FirstFailed: &first}},
				{Key: "string/whitespace/trim@58ab01cd9e22", FoundBy: "embedding", Rank: 1, Served: true,
					TypeGate: "signature", Prefilter: "skipped", VectorGate: gate.VectorGate{Status: "skipped"}},
			},
			Verdict: gate.Verdict{Result: "miss", Reason: &reason}, MS: 400}}}
}

func TestLookupUsage(t *testing.T) {
	t.Setenv("BURROW_DSN", "")
	for _, args := range [][]string{
		{"lookup"},
		{"lookup", "--json"},
		{"lookup", "--vectors", "v.json"},
		{"lookup", "c.json", "--vectors", "v.json", "--burrow", "a/b@" + strings.Repeat("0", 64)},
		{"lookup", "c.json", "--vectors", "v.json", "--pin", "bv1-" + strings.Repeat("0", 64)},
		{"lookup", "c.json", "--pin", "bv1-" + strings.Repeat("0", 64)},
		{"lookup", "c.json", "--burrow", "a/b@" + strings.Repeat("0", 64), "--pin", "bv1-" + strings.Repeat("0", 64)},
		{"lookup", "c.json", "--prefilter"},
		{"lookup", "c.json", "--vectors"},
		{"lookup", "c.json", "--vectors", ""},
		{"lookup", "c.json", "--vectors", "v.json", "--vectors", "w.json"},
		{"lookup", "c.json", "--json", "--json"},
		{"lookup", "c.json", "d.json"},
		{"lookup", "c.json", "--bogus"},
		{"lookup", "c.json", "--stats"},
		{"lookup", "c.json", "--days", "7"},
		{"lookup", "--stats", "--days"},
		{"lookup", "--stats", "--days", "0"},
		{"lookup", "--stats", "--days", "x"},
		{"lookup", "--stats", "--days", "+7"},
		{"lookup", "--stats", "--days", "7", "--days", "8"},
		{"lookup", "--stats", "--json"},
		{"lookup", "--stats", "--stats"},
	} {
		var out, errb bytes.Buffer
		if code := run(args, &out, &errb); code != 2 || out.Len() != 0 || !strings.HasPrefix(errb.String(), "usage: burrow <command>") {
			t.Errorf("%v: code %d out %q err %q", args, code, out.String(), errb.String())
		}
	}
	for _, line := range []string{
		"\n  lookup <contract.json> [--vectors <file>] [--burrow <id> --pin <version>] [--prefilter] [--json]   (exit 4: miss)\n",
		"\n  lookup --stats [--days N]\n",
		"\n  prune --trails --older-than <days>   (minimum 30)\n",
	} {
		if !strings.Contains(usage, line) {
			t.Errorf("usage lacks %q", line)
		}
	}
	for _, c := range []struct {
		args []string
		want lookupOpts
	}{
		{[]string{"c.json"}, lookupOpts{contract: "c.json"}},
		{[]string{"--json", "c.json"}, lookupOpts{contract: "c.json", json: true}},
		{[]string{"c.json", "--vectors", "v.json", "--prefilter", "--burrow", "a@b", "--pin", "p"},
			lookupOpts{contract: "c.json", vectors: "v.json", prefilter: true, burrow: "a@b", pin: "p"}},
		{[]string{"--stats"}, lookupOpts{stats: true, days: 7}},
		{[]string{"--days", "30", "--stats"}, lookupOpts{stats: true, days: 30}},
	} {
		got, ok := parseLookupArgs(c.args)
		if !ok || got != c.want {
			t.Errorf("%v: %+v %v", c.args, got, ok)
		}
	}
	// A bad pin or bad vectors are refused before the service is opened.
	cp, vp := lookupFiles(t, wordsContract, wordsVectors)
	_, badv := lookupFiles(t, wordsContract, `[{"input":["a","b"],"expect":{"output":[2]}}]`)
	for _, args := range [][]string{
		{cp, "--vectors", vp, "--burrow", "A/b@" + strings.Repeat("0", 64), "--pin", "bv1-" + strings.Repeat("0", 64)},
		{cp, "--vectors", badv},
		{cp, "--vectors", filepath.Join(t.TempDir(), "missing.json")},
		{filepath.Join(t.TempDir(), "missing.json")},
	} {
		code, out, e := runLookupArgs(t, fakeLookupDeps(t, nil, nil), args...)
		if code != 2 || out != "" || !strings.HasPrefix(e, "burrow: ") {
			t.Errorf("%v: code %d out %q err %q", args, code, out, e)
		}
	}
}

// Requests the trail could not store are refused (exit 2) before the service is opened, as the HTTP API refuses them
// with a 400: a contract whose intent path is over 512 bytes, an unpaired surrogate escape, vectors whose numbers
// expand past the stored cap, and a pin whose path is over 512 bytes.
func TestLookupStorageRefusalsBeforeService(t *testing.T) {
	long := strings.Replace(wordsContract, `"object":"Text.Words"`, `"object":"`+strings.TrimSuffix(strings.Repeat("Ab.", 300), ".")+`"`, 1)
	floats := "[" + strings.TrimSuffix(strings.Repeat("1e300,", 2600), ",") + "]"
	numbers := strings.Replace(wordsContract, `"type":"string"`, `"type":"list<float64>"`, 1)
	pin := []string{"--burrow", "a/" + strings.Repeat("b", 511) + "@" + strings.Repeat("0", 64), "--pin", "bv1-" + strings.Repeat("0", 64)}
	for _, tc := range []struct {
		name, contract, vectors, want string
		extra                         []string
	}{
		{"intent path", long, wordsVectors, "intent path", nil},
		{"surrogate", wordsContract, `[{"input":["\ud800"],"expect":{"output":[1]}}]`, "surrogate", nil},
		{"number expansion", numbers, `[{"input":[` + floats + `],"expect":{"output":[1]}}]`, "as stored json", nil},
		{"pin path", wordsContract, wordsVectors, "pin id path", pin},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cp, vp := lookupFiles(t, tc.contract, tc.vectors)
			code, out, e := runLookupArgs(t, fakeLookupDeps(t, nil, nil), append([]string{cp, "--vectors", vp}, tc.extra...)...)
			if code != 2 || out != "" || !strings.Contains(e, tc.want) {
				t.Errorf("code %d out %q err %q", code, out, e)
			}
		})
	}
}

// A lookup's context has a 6 minute deadline; with --prefilter (model calls outside the 200 s gate budget) it has 10.
// The service opener sees the context the lookup runs in.
func TestLookupTimeout(t *testing.T) {
	cp, vp := lookupFiles(t, wordsContract, wordsVectors)
	for _, tc := range []struct {
		args []string
		want time.Duration
	}{
		{[]string{cp}, 6 * time.Minute},
		{[]string{cp, "--vectors", vp}, 6 * time.Minute},
		{[]string{cp, "--vectors", vp, "--prefilter"}, 10 * time.Minute},
	} {
		var left time.Duration
		deps := lookupDeps{service: func(ctx context.Context, _ bool, _ *atomic.Int64, _ func(string)) (lookupAPI, func(), error) {
			dl, ok := ctx.Deadline()
			if !ok {
				t.Error("no deadline")
			}
			left = time.Until(dl)
			return &cliFakeLookup{gate: gateMiss(t)}, func() {}, nil
		}}
		runLookupArgs(t, deps, tc.args...)
		if left > tc.want || left < tc.want-30*time.Second {
			t.Errorf("%v: %v left, want %v", tc.args[1:], left, tc.want)
		}
	}
	if !strings.Contains(usage, "--prefilter calls the model outside the 200 s gate budget") {
		t.Error("usage does not say --prefilter is outside the gate budget")
	}
}

func TestLookupLegacyOutput(t *testing.T) {
	cp, _ := lookupFiles(t, wordsContract, wordsVectors)
	c := mustContract(t, wordsContract)
	k, _ := c.Key()
	for _, tc := range []struct {
		name string
		res  server.LookupResult
		code int
		out  string
	}{
		{"served", server.LookupResult{Outcome: "exact", Key: k.String(), Contract: &c,
			Rendering: &server.RenderingInfo{Lang: "go", Version: 3, Body: "package main\n"}}, 0, "exact " + k.String() + " v3\n"},
		{"unserved", server.LookupResult{Outcome: "exact", Key: k.String(), Contract: &c, AwaitingConfirmation: true}, 4,
			"exact " + k.String() + " unserved awaiting_confirmation=true\n"},
		{"none", server.LookupResult{Outcome: "none", Considered: []string{}}, 4, "none\n"},
	} {
		f := &cliFakeLookup{exact: tc.res}
		code, out, e := runLookupArgs(t, fakeLookupDeps(t, f, nil), cp)
		if code != tc.code || out != tc.out || e != "" {
			t.Errorf("%s: code %d out %q err %q", tc.name, code, out, e)
		}
		if f.exactCalls != 1 || f.gateCalls != 0 {
			t.Errorf("%s: exact %d gate %d calls", tc.name, f.exactCalls, f.gateCalls)
		}
	}
}

func TestLookupGateOutputHit(t *testing.T) {
	cp, vp := lookupFiles(t, wordsContract, wordsVectors)
	res := gateHit(t)
	f := &cliFakeLookup{gate: res}
	code, out, e := runLookupArgs(t, fakeLookupDeps(t, f, nil), cp, "--vectors", vp)
	want := "hit " + res.Key + " " + res.Outcome.BundleVersion + " rule=exact_preferred\n" +
		"exact 0 " + res.Key + " served=true type=pass prefilter=skipped vectors=pass 2/2\n" +
		"embedding 1 text/tokens/count@0123456789ab served=true type=pass prefilter=pass vectors=pass 2/2\n" +
		"cross_check agree generator=gen/v1 seed=00112233445566ff inputs=200 candidates=2\n"
	if code != 0 || out != want || e != "" {
		t.Fatalf("code %d err %q out\n%s\nwant\n%s", code, e, out, want)
	}
	if f.gateCalls != 1 || f.exactCalls != 0 || len(f.gateIn.Vectors) != 2 || f.gateIn.Pin != nil {
		t.Fatalf("calls %d/%d input %+v", f.gateCalls, f.exactCalls, f.gateIn)
	}
	if f.gateIn.Vectors[0].Name != "v0" || f.gateIn.Vectors[1].Category != "happy" {
		t.Fatalf("vectors not prepared: %+v", f.gateIn.Vectors)
	}
	if !regexp.MustCompile(`^[0-9a-f]{16}$`).MatchString(f.requestID) {
		t.Fatalf("request id %q", f.requestID)
	}
	first := f.requestID
	runLookupArgs(t, fakeLookupDeps(t, f, nil), cp, "--vectors", vp)
	if f.requestID == first {
		t.Fatalf("request id %q repeated", first)
	}
	// A pin is parsed and handed over.
	id, ver := "text/words/count@"+strings.Repeat("a", 64), "bv1-"+strings.Repeat("b", 64)
	if code, _, e := runLookupArgs(t, fakeLookupDeps(t, f, nil), cp, "--vectors", vp, "--burrow", id, "--pin", ver); code != 0 ||
		f.gateIn.Pin == nil || f.gateIn.Pin.ID != id || f.gateIn.Pin.Version != ver {
		t.Fatalf("pinned: code %d err %q pin %+v", code, e, f.gateIn.Pin)
	}
}

func TestLookupGateOutputMiss(t *testing.T) {
	cp, vp := lookupFiles(t, wordsContract, wordsVectors)
	f := &cliFakeLookup{gate: gateMiss(t)}
	code, out, e := runLookupArgs(t, fakeLookupDeps(t, f, nil), cp, "--vectors", vp)
	want := "miss all_failed\n" +
		"exact 0 text/words/count@" + f.gate.Outcome.Trail.KeyHash[:12] + " served=true type=pass prefilter=skipped vectors=fail 1/2\n" +
		"embedding 1 string/whitespace/trim@58ab01cd9e22 served=true type=signature prefilter=skipped vectors=skipped 0/0\n"
	if code != 4 || out != want || e != "" {
		t.Fatalf("code %d err %q out\n%s\nwant\n%s", code, e, out, want)
	}
	// A disagreement is printed on the cross-check line.
	amb := gateMiss(t)
	at, reason := 17, "ambiguous"
	amb.Outcome.Reason, amb.Outcome.Trail.Verdict.Reason = reason, &reason
	amb.Outcome.Trail.CrossCheck = &gate.CrossCheck{Generator: "gen/v1", Seed: "00112233445566ff", Inputs: 200,
		Candidates: []string{"a@1", "b@2"}, Status: "disagree", FirstDisagreement: &at}
	f = &cliFakeLookup{gate: amb}
	code, out, _ = runLookupArgs(t, fakeLookupDeps(t, f, nil), cp, "--vectors", vp)
	if code != 4 || !strings.HasPrefix(out, "miss ambiguous\n") ||
		!strings.HasSuffix(out, "\ncross_check disagree generator=gen/v1 seed=00112233445566ff inputs=200 candidates=2 first_disagreement=17\n") {
		t.Fatalf("ambiguous: code %d out\n%s", code, out)
	}
}

// TestLookupErrors: service errors exit 1 (2 for an invalid request) and never echo the request's text.
func TestLookupErrors(t *testing.T) {
	cp, vp := lookupFiles(t, wordsContract, wordsVectors)
	for _, tc := range []struct {
		err  error
		code int
		want string
	}{
		{errors.New("embed: status 500: boom two words Text.Words"), 1, "burrow: lookup failed (other)\n"},
		{server.ErrGateTrail, 1, "burrow: the lookup trail could not be stored\n"},
		{server.ErrBusy, 1, "burrow: too many gate lookups in flight, retry later\n"},
		{context.DeadlineExceeded, 1, "burrow: lookup failed (timeout)\n"},
	} {
		f := &cliFakeLookup{err: tc.err}
		code, out, e := runLookupArgs(t, fakeLookupDeps(t, f, nil), cp, "--vectors", vp)
		if code != tc.code || out != "" || e != tc.want {
			t.Errorf("%v: code %d out %q err %q", tc.err, code, out, e)
		}
	}
	f := &cliFakeLookup{err: errors.Join(gate.ErrInvalid, errors.New("the first problem"))}
	if code, _, e := runLookupArgs(t, fakeLookupDeps(t, f, nil), cp, "--vectors", vp); code != 2 || !strings.Contains(e, "the first problem") {
		t.Errorf("invalid: code %d err %q", code, e)
	}
}

func TestLookupJSONMatchesHTTP(t *testing.T) {
	cp, vp := lookupFiles(t, wordsContract, wordsVectors)
	c := mustContract(t, wordsContract)
	k, _ := c.Key()
	h := func(f *cliFakeLookup, body string) string {
		t.Helper()
		srv := httptest.NewServer(server.NewHandler(httpFake{f: f}, lookupToken, log.New(io.Discard, "", 0)))
		defer srv.Close()
		req, _ := http.NewRequest("POST", srv.URL+"/v1/lookup", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+lookupToken)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != 200 {
			t.Fatalf("http %d %s", resp.StatusCode, b)
		}
		return string(b)
	}
	gateBody := `{"contract":` + wordsContract + `,"vectors":` + wordsVectors + `}`
	legacyBody := `{"contract":` + wordsContract + `}`
	for _, tc := range []struct {
		name string
		f    func() *cliFakeLookup
		body string
		args []string
		code int
	}{
		{"hit", func() *cliFakeLookup { return &cliFakeLookup{gate: gateHit(t)} }, gateBody, []string{cp, "--vectors", vp, "--json"}, 0},
		{"miss", func() *cliFakeLookup { return &cliFakeLookup{gate: gateMiss(t)} }, gateBody, []string{cp, "--json", "--vectors", vp}, 4},
		{"legacy exact", func() *cliFakeLookup {
			return &cliFakeLookup{exact: server.LookupResult{Outcome: "exact", Key: k.String(), Contract: &c,
				Rendering: &server.RenderingInfo{Lang: "go", Version: 3, Body: "package main\n", VerifiedAt: time.Unix(1700000000, 0)}}}
		}, legacyBody, []string{cp, "--json"}, 0},
		{"legacy none", func() *cliFakeLookup {
			return &cliFakeLookup{exact: server.LookupResult{Outcome: "none", Considered: []string{}}}
		}, legacyBody, []string{"--json", cp}, 4},
	} {
		want := h(tc.f(), tc.body)
		code, out, e := runLookupArgs(t, fakeLookupDeps(t, tc.f(), nil), tc.args...)
		if code != tc.code || e != "" || out != want {
			t.Errorf("%s: code %d err %q\ncli  %s\nhttp %s", tc.name, code, e, out, want)
		}
		var v map[string]any
		if err := json.Unmarshal([]byte(out), &v); err != nil || v["gate"] == nil {
			t.Errorf("%s: cli output is not the response object: %v", tc.name, err)
		}
	}
}

// countVerifier counts its calls and rejects every candidate.
type countVerifier struct{ n atomic.Int64 }

func (v *countVerifier) Verify(context.Context, contract.Contract, contract.Contract) (bool, error) {
	v.n.Add(1)
	return false, nil
}

// fixedEmbedder returns the same vector for every text.
type fixedEmbedder struct{}

func (fixedEmbedder) Model() string { return "fake-model" }
func (fixedEmbedder) Embed(context.Context, string, catalog.Role) ([]float32, error) {
	v := make([]float32, catalog.EmbeddingDim)
	v[0] = 1
	return v, nil
}

// TestLookupPrefilterFlag runs the real service over a throwaway schema: one stored function served in Go (a body
// that cannot be generated, so no sandbox run is ever reached) is the embedding candidate of a requester with another
// key. The fake verifier is consulted only with --prefilter, and each call is counted in the output.
func TestLookupPrefilterFlag(t *testing.T) {
	_, admin, schema := embedEnv(t)
	ctx := context.Background()
	if code := run([]string{"migrate"}, io.Discard, io.Discard); code != 0 {
		t.Fatal("migrate failed")
	}
	wcp, _ := lookupFiles(t, wordsContract, wordsVectors)
	var sout bytes.Buffer
	if code := run([]string{"store", wcp}, &sout, io.Discard); code != 0 {
		t.Fatal("store failed")
	}
	key := strings.TrimSpace(strings.TrimPrefix(sout.String(), "created "))
	hashPrefix := key[strings.LastIndex(key, "@")+1:]
	body := "package x"
	sum := sha256.Sum256([]byte(body))
	if _, err := admin.Exec(ctx, `insert into `+schema+`.renderings (intent_hash, lang, version, body, content_hash, behavior_hash, status, verified_at)
		select intent_hash, 'go', 1, $2, $3, repeat('b', 64), 'verified', now() from `+schema+`.functions where intent_hash like $1 || '%'`,
		hashPrefix, body, hex.EncodeToString(sum[:])); err != nil {
		t.Fatal("insert rendering failed")
	}
	if _, err := admin.Exec(ctx, `insert into `+schema+`.test_vectors (intent_hash, vectors, source)
		select intent_hash, '[]'::jsonb, 'caller' from `+schema+`.functions`); err != nil {
		t.Fatal("insert suite failed")
	}
	v, _ := fixedEmbedder{}.Embed(ctx, "", catalog.RoleDocument)
	vec := make([]string, len(v))
	for i, x := range v {
		vec[i] = "0"
		if x != 0 {
			vec[i] = "1"
		}
	}
	if _, err := admin.Exec(ctx, `update `+schema+`.functions set embedding = $1::vector, embedding_model = 'fake-model'`,
		"["+strings.Join(vec, ",")+"]"); err != nil {
		t.Fatal("set embedding failed")
	}
	cp, vp := lookupFiles(t, tokensContract, wordsVectors)
	for _, tc := range []struct {
		prefilter bool
		calls     int64
		want      string
	}{
		{false, 0, "miss all_failed\nembedding 1 " + key + " served=true type=pass prefilter=skipped vectors=error 0/2\n"},
		{true, 1, "miss no_candidate\nembedding 1 " + key + " served=true type=pass prefilter=reject vectors=skipped 0/0\nprefilter_calls=1\n"},
	} {
		ver := &countVerifier{}
		deps := lookupDeps{service: envLookupService(func() (catalog.Embedder, catalog.Verifier, string, error) {
			return fixedEmbedder{}, ver, "", nil
		})}
		args := []string{cp, "--vectors", vp}
		if tc.prefilter {
			args = append(args, "--prefilter")
		}
		code, out, e := runLookupArgs(t, deps, args...)
		if code != 4 || out != tc.want || ver.n.Load() != tc.calls {
			t.Errorf("prefilter %v: code %d calls %d err %q out\n%s\nwant\n%s", tc.prefilter, code, ver.n.Load(), e, out, tc.want)
		}
		// the service writes the plan's one gate line to stderr, and nothing else goes there
		if lines := gateLines(e); len(lines) != 1 || !gateLineRE.MatchString(lines[0]) || strings.Count(e, "\n") != 1 {
			t.Errorf("prefilter %v: stderr %q", tc.prefilter, e)
		}
	}
	if n := countRows(t, admin, `select count(*) from `+schema+`.lookup_trails where result = 'miss'`); n != 2 {
		t.Fatalf("%d miss trails, want 2", n)
	}
}

func TestLookupStats(t *testing.T) {
	_, admin, schema := embedEnv(t)
	ctx := context.Background()
	if code := run([]string{"migrate"}, io.Discard, io.Discard); code != 0 {
		t.Fatal("migrate failed")
	}
	wcp, _ := lookupFiles(t, wordsContract, wordsVectors)
	if code := run([]string{"store", wcp}, io.Discard, io.Discard); code != 0 {
		t.Fatal("store failed")
	}
	put := func(result, reason string, days int) {
		t.Helper()
		var err error
		if result == "hit" {
			_, err = admin.Exec(ctx, `insert into `+schema+`.lookup_trails (request_id, created_at, intent_hash, intent_path,
				result, hit_hash, hit_version, bundle_version, candidates, sandbox_runs, duration_ms, trail)
				select '0123456789abcdef', now() - make_interval(days => $1), intent_hash, 'text/words/count', 'hit',
				intent_hash, 1, 'bv1-' || repeat('c', 64), 1, 1, 5, '{}'::jsonb from `+schema+`.functions`, days)
		} else {
			_, err = admin.Exec(ctx, `insert into `+schema+`.lookup_trails (request_id, created_at, intent_hash, intent_path,
				result, reason, candidates, sandbox_runs, duration_ms, trail, request_contract)
				values ('0123456789abcdef', now() - make_interval(days => $1), repeat('d', 64), 'text/words/count', 'miss',
				$2, 0, 0, 5, '{}'::jsonb, '{}'::jsonb)`, days, reason)
		}
		if err != nil {
			t.Fatalf("insert trail failed: %v", err)
		}
	}
	put("hit", "", 0)
	put("hit", "", 1)
	put("miss", "all_failed", 0)
	put("miss", "no_candidate", 2)
	put("miss", "no_candidate", 3)
	put("miss", "ambiguous", 10)
	do := func(args ...string) (int, string, string) {
		var out, errb bytes.Buffer
		code := run(args, &out, &errb)
		return code, out.String(), errb.String()
	}
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"lookup", "--stats"}, "hit 2\nmiss all_failed 1\nmiss no_candidate 2\ntotal 5 days=7\n"},
		{[]string{"lookup", "--stats", "--days", "30"}, "hit 2\nmiss all_failed 1\nmiss ambiguous 1\nmiss no_candidate 2\ntotal 6 days=30\n"},
		{[]string{"lookup", "--days", "1", "--stats"}, "hit 1\nmiss all_failed 1\ntotal 2 days=1\n"},
	} {
		if code, out, e := do(tc.args...); code != 0 || out != tc.want {
			t.Errorf("%v: code %d err %q out\n%s\nwant\n%s", tc.args, code, e, out, tc.want)
		}
	}
}
