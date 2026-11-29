package gate

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/TeamGopher/burrow/contract"
	"github.com/TeamGopher/burrow/internal/localrun"
	"github.com/TeamGopher/burrow/plugin"
	"github.com/TeamGopher/burrow/sandbox"
	"github.com/TeamGopher/burrow/seed"
	"github.com/TeamGopher/burrow/verify"
)

// behavior is what a scripted body does with input row i.
type behavior func(i int, in []json.RawMessage) plugin.Result

type runCall struct {
	files   []string
	body    string
	stdin   []byte
	timeout time.Duration
}

// scriptRunner implements verify.Runner without building anything: it looks the project's body.go up in bodies and
// answers the harness protocol with the behavior's results. errs makes a body's run fail instead, raw makes it answer
// fixed stdout, and delta adds (positive) or drops (negative) results at the end.
type scriptRunner struct {
	mu     sync.Mutex
	bodies map[string]behavior
	errs   map[string]error
	raw    map[string][]byte
	delta  map[string]int
	onRun  func(ctx context.Context) error
	calls  []runCall
}

func newScript() *scriptRunner {
	return &scriptRunner{bodies: map[string]behavior{}, errs: map[string]error{}, raw: map[string][]byte{}, delta: map[string]int{}}
}

func (r *scriptRunner) RunSpec(ctx context.Context, spec plugin.RunSpec, p plugin.Project, stdin []byte) ([]byte, error) {
	body := string(p.Files["body.go"])
	r.mu.Lock()
	var files []string
	for n := range p.Files {
		files = append(files, n)
	}
	sort.Strings(files)
	r.calls = append(r.calls, runCall{files: files, body: body, stdin: append([]byte(nil), stdin...), timeout: spec.Timeout})
	onRun, b, runErr, raw, delta := r.onRun, r.bodies[body], r.errs[body], r.raw[body], r.delta[body]
	r.mu.Unlock()
	if onRun != nil {
		if err := onRun(ctx); err != nil {
			return nil, err
		}
	}
	if runErr != nil {
		return nil, runErr
	}
	if raw != nil {
		return raw, nil
	}
	if b == nil {
		return nil, errors.New("script runner: unknown body")
	}
	var req struct {
		Nonce   string `json:"nonce"`
		Vectors []struct {
			Input []json.RawMessage `json:"input"`
		} `json:"vectors"`
	}
	if err := json.Unmarshal(stdin, &req); err != nil {
		return nil, err
	}
	results := make([]plugin.Result, len(req.Vectors))
	for i, v := range req.Vectors {
		results[i] = b(i, v.Input)
	}
	switch {
	case delta > 0:
		for d := 0; d < delta; d++ {
			results = append(results, out(0))
		}
	case delta < 0:
		results = results[:len(results)+delta]
	}
	return json.Marshal(map[string]any{"nonce": req.Nonce, "results": results})
}

func (r *scriptRunner) runs() []runCall {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]runCall(nil), r.calls...)
}

func (r *scriptRunner) runsOf(body string) []runCall {
	var out []runCall
	for _, c := range r.runs() {
		if c.body == body {
			out = append(out, c)
		}
	}
	return out
}

// goBody is a lint-clean body; tag makes it distinct (and sets its length).
func goBody(tag string) string {
	return "package main\n\n// " + tag + "\nfunc Run(in In) (Out, error) { return Out{}, nil }\n"
}

func str(in []json.RawMessage, i int) (string, bool) {
	var s string
	return s, json.Unmarshal(in[i], &s) == nil
}

func num(in []json.RawMessage, i int) (int64, bool) {
	var n int64
	return n, json.Unmarshal(in[i], &n) == nil
}

func out(vals ...any) plugin.Result {
	r := plugin.Result{Output: []json.RawMessage{}}
	for _, v := range vals {
		b, _ := json.Marshal(v)
		r.Output = append(r.Output, b)
	}
	return r
}

func decodeErr() plugin.Result { return plugin.Result{Error: "decode input"} }

// fieldsCount is the correct word count.
func fieldsCount(_ int, in []json.RawMessage) plugin.Result {
	s, ok := str(in, 0)
	if !ok {
		return decodeErr()
	}
	return out(len(strings.Fields(s)))
}

// spaceSplit counts the non-empty pieces between single spaces: it agrees with fieldsCount except on tabs.
func spaceSplit(_ int, in []json.RawMessage) plugin.Result {
	s, ok := str(in, 0)
	if !ok {
		return decodeErr()
	}
	n := 0
	for _, piece := range strings.Split(s, " ") {
		if piece != "" {
			n++
		}
	}
	return out(n)
}

// spaceCount is spaces plus one: wrong for " ".
func spaceCount(_ int, in []json.RawMessage) plugin.Result {
	s, ok := str(in, 0)
	if !ok {
		return decodeErr()
	}
	if s == "" {
		return out(0)
	}
	return out(strings.Count(s, " ") + 1)
}

func words(object string, failures ...string) contract.Contract {
	return contract.Contract{Verb: "Count", Object: object, Inputs: []contract.Param{{Name: "text", Type: "string"}},
		Outputs: []string{"int64"}, Effects: []string{}, Traits: []string{}, Failures: failures}
}

const wordVectors = `[{"input":[""],"expect":{"output":[0]}},{"input":["two words"],"expect":{"output":[2]}},{"input":[" "],"expect":{"output":[0]}}]`

func request(t *testing.T, c contract.Contract, raw string) Request {
	t.Helper()
	s, err := PrepareVectors(c, json.RawMessage(raw))
	if err != nil {
		t.Fatal(err)
	}
	return Request{Contract: c, Vectors: s}
}

func engine(src Source, r verify.Runner) *Engine {
	return &Engine{Source: src, Runner: r, RunLimit: 30 * time.Second, Budget: 200 * time.Second}
}

func lookup(t *testing.T, e *Engine, req Request) Outcome {
	t.Helper()
	o, err := e.Lookup(context.Background(), req)
	if err != nil {
		t.Fatalf("lookup: %v", err)
	}
	if _, err := o.Trail.Marshal(); err != nil {
		t.Fatalf("marshal trail: %v", err)
	}
	return o
}

func wantResult(t *testing.T, o Outcome, result, reason string) {
	t.Helper()
	if o.Result != result || o.Reason != reason {
		t.Fatalf("outcome %s/%s, want %s/%s; trail %s", o.Result, o.Reason, result, reason, trailJSON(o.Trail))
	}
	if o.Trail.Verdict.Result != result || deref(o.Trail.Verdict.Reason) != reason {
		t.Fatalf("trail verdict %+v, want %s/%s", o.Trail.Verdict, result, reason)
	}
	if (result == "hit") != (o.Winner != nil) || (result == "hit") != (o.Rendering != nil) {
		t.Fatalf("winner %v rendering %v for result %s", o.Winner, o.Rendering, result)
	}
}

func trailJSON(tr Trail) string {
	b, _ := json.Marshal(tr)
	return string(b)
}

func vg(t *testing.T, o Outcome, i int) VectorGate {
	t.Helper()
	if i >= len(o.Trail.Candidates) {
		t.Fatalf("trail has %d candidates, want index %d", len(o.Trail.Candidates), i)
	}
	return o.Trail.Candidates[i].VectorGate
}

// failSource fails the test on any call.
type failSource struct{ t *testing.T }

func (f failSource) Exact(context.Context, string) (*Candidate, error) {
	f.t.Error("Exact called")
	return nil, errBoom
}
func (f failSource) Nearest(context.Context, contract.Contract, int) ([]Candidate, error) {
	f.t.Error("Nearest called")
	return nil, errBoom
}
func (f failSource) Served(context.Context, string) (*Served, error) {
	f.t.Error("Served called")
	return nil, errBoom
}
func (f failSource) AwaitingConfirmation(context.Context, string) (bool, error) {
	f.t.Error("AwaitingConfirmation called")
	return false, errBoom
}

func TestNotEligibleNoSource(t *testing.T) {
	c := words("Text.Words")
	c.Effects = []string{"fs"}
	r := newScript()
	o := lookup(t, engine(failSource{t}, r), Request{Contract: c, Vectors: request(t, words("Text.Words"), wordVectors).Vectors})
	wantResult(t, o, "miss", "not_eligible")
	if len(r.runs()) != 0 || o.Trail.Embedding != "skipped" || o.Trail.Candidates == nil || len(o.Trail.Candidates) != 0 {
		t.Fatalf("runs %d, trail %s", len(r.runs()), trailJSON(o.Trail))
	}
	b, _ := o.Trail.Marshal()
	if !bytes.Contains(b, []byte(`"candidates":[]`)) {
		t.Fatalf("candidates not an empty array: %s", b)
	}
}

func TestInvalidContractIsErrInvalid(t *testing.T) {
	c := words("Text.Words")
	c.Verb = ""
	_, err := engine(failSource{t}, newScript()).Lookup(context.Background(), Request{Contract: c})
	if !errors.Is(err, ErrInvalid) {
		t.Fatalf("err %v, want ErrInvalid", err)
	}
	// A request with no vectors would pass every candidate; it is refused, never run.
	_, err = engine(failSource{t}, newScript()).Lookup(context.Background(), Request{Contract: words("Text.Words")})
	if !errors.Is(err, ErrInvalid) {
		t.Fatalf("empty vectors err %v, want ErrInvalid", err)
	}
}

func TestNoCandidate(t *testing.T) {
	src := newMemSource()
	r := newScript()
	o := lookup(t, engine(src, r), request(t, words("Text.Words"), wordVectors))
	wantResult(t, o, "miss", "no_candidate")
	if len(o.Trail.Candidates) != 0 || o.Trail.Embedding != "used" || len(r.runs()) != 0 || src.nearestK != 4 {
		t.Fatalf("trail %s runs %d k %d", trailJSON(o.Trail), len(r.runs()), src.nearestK)
	}
	k, _ := words("Text.Words").Key()
	if o.Trail.Key != k.String() || o.Trail.KeyHash != k.Hash || o.Trail.Pinned != nil || o.Trail.CrossCheck != nil {
		t.Fatalf("trail %s", trailJSON(o.Trail))
	}
}

func TestExactPass(t *testing.T) {
	src := newMemSource()
	body := goBody("exact")
	k := src.add(t, words("Text.Words"), body)
	r := newScript()
	r.bodies[body] = fieldsCount
	o := lookup(t, engine(src, r), request(t, words("Text.Words"), wordVectors))
	wantResult(t, o, "hit", "")
	if o.Winner.Key != k || o.Winner.FoundBy != "exact" || o.Winner.Rank != 0 {
		t.Fatalf("winner %+v", o.Winner)
	}
	want, _ := BundleVersion(src.served[k.Hash].ContentHash)
	c := o.Trail.Candidates[0]
	if o.BundleVersion != want || deref(c.BundleVersion) != want || deref(c.BodyBytes) != len(body) {
		t.Fatalf("bundle %q trail %s", o.BundleVersion, trailJSON(o.Trail))
	}
	if c.Key != k.String() || c.FoundBy != "exact" || !c.Served || c.TypeGate != "pass" || c.Prefilter != "skipped" {
		t.Fatalf("candidate %+v", c)
	}
	if g := c.VectorGate; g.Status != "pass" || g.Passed != 3 || g.Total != 3 || g.FirstFailed != nil || g.Error != nil {
		t.Fatalf("vector gate %+v", g)
	}
	if v := o.Trail.Verdict; deref(v.Chosen) != k.String() || deref(v.Rule) != "only_pass" || v.Reason != nil {
		t.Fatalf("verdict %+v", v)
	}
	if o.Rendering.Body != body || !reflect.DeepEqual(o.Mapping.Input, []int{0}) || !reflect.DeepEqual(o.Mapping.Output, []int{0}) {
		t.Fatalf("rendering %+v mapping %+v", o.Rendering, o.Mapping)
	}
	if runs := r.runs(); len(runs) != 1 || runs[0].timeout != 30*time.Second {
		t.Fatalf("runs %+v, want one with the 30 s run limit", runs)
	}
	if o.Trail.CrossCheck != nil {
		t.Fatal("cross-check for a single pass")
	}
}

func TestExactFailsOneVector(t *testing.T) {
	src := newMemSource()
	body := goBody("exact")
	src.add(t, words("Text.Words"), body)
	r := newScript()
	r.bodies[body] = spaceCount
	o := lookup(t, engine(src, r), request(t, words("Text.Words"), wordVectors))
	wantResult(t, o, "miss", "all_failed")
	g := vg(t, o, 0)
	if g.Status != "fail" || g.Passed != 2 || g.Total != 3 || deref(g.FirstFailed) != 2 || g.Error != nil {
		t.Fatalf("vector gate %+v", g)
	}
	if c := o.Trail.Candidates[0]; c.BundleVersion != nil || c.BodyBytes != nil {
		t.Fatalf("bundle fields set for a failing candidate: %+v", c)
	}
	if o.Trail.Verdict.Rule != nil || o.Trail.Verdict.Chosen != nil {
		t.Fatalf("verdict %+v", o.Trail.Verdict)
	}
}

func TestUnservedSkipped(t *testing.T) {
	src := newMemSource()
	k := src.addUnserved(t, words("Text.Words"))
	src.awaiting[k.Hash] = true
	r := newScript()
	o := lookup(t, engine(src, r), request(t, words("Text.Words"), wordVectors))
	wantResult(t, o, "miss", "no_candidate")
	if !o.AwaitingConfirmation || len(r.runs()) != 0 {
		t.Fatalf("awaiting %v runs %d", o.AwaitingConfirmation, len(r.runs()))
	}
	c := o.Trail.Candidates[0]
	if c.Served || c.TypeGate != "skipped" || c.Prefilter != "skipped" || c.VectorGate.Status != "skipped" {
		t.Fatalf("candidate %+v", c)
	}
	// Not awaiting: passed through as false.
	src.awaiting[k.Hash] = false
	if o := lookup(t, engine(src, r), request(t, words("Text.Words"), wordVectors)); o.AwaitingConfirmation {
		t.Fatal("awaiting true")
	}
}

// The served gate comes before the type gate: a candidate that is unserved and would also fail the type gate is
// recorded served=false with type_gate skipped (not signature), and nothing else looks at it.
func TestUnservedBeforeTypeGate(t *testing.T) {
	src := newMemSource()
	other := words("Text.Lines")
	other.Outputs = []string{"string"}
	src.nominate(src.addUnserved(t, other))
	r := newScript()
	e := engine(src, r)
	e.Prefilter = failPrefilter{t}
	o := lookup(t, e, request(t, words("Text.Words"), wordVectors))
	wantResult(t, o, "miss", "no_candidate")
	if len(o.Trail.Candidates) != 1 {
		t.Fatalf("trail %s", trailJSON(o.Trail))
	}
	c := o.Trail.Candidates[0]
	if c.FoundBy != "embedding" || c.Served || c.TypeGate != "skipped" || c.Prefilter != "skipped" ||
		c.VectorGate.Status != "skipped" || len(r.runs()) != 0 {
		t.Fatalf("candidate %+v runs %d", c, len(r.runs()))
	}
}

// failPrefilter fails the test when it is consulted.
type failPrefilter struct{ t *testing.T }

func (p failPrefilter) Keep(context.Context, contract.Contract, contract.Contract) (bool, error) {
	p.t.Error("prefilter consulted")
	return false, errBoom
}

func TestTypeGateFiltersEmbedding(t *testing.T) {
	src := newMemSource()
	other := words("Text.Lines")
	other.Outputs = []string{"string"}
	body := goBody("lines")
	k := src.add(t, other, body)
	src.nominate(k)
	r := newScript()
	r.bodies[body] = fieldsCount
	o := lookup(t, engine(src, r), request(t, words("Text.Words"), wordVectors))
	wantResult(t, o, "miss", "no_candidate")
	c := o.Trail.Candidates[0]
	if c.FoundBy != "embedding" || c.Rank != 1 || c.TypeGate != "signature" || c.VectorGate.Status != "skipped" || len(r.runs()) != 0 {
		t.Fatalf("candidate %+v runs %d", c, len(r.runs()))
	}
}

func TestSimilarPassHit(t *testing.T) {
	src := newMemSource()
	body := goBody("tokens")
	k := src.add(t, words("Text.Tokens"), body)
	src.nominate(k)
	r := newScript()
	r.bodies[body] = fieldsCount
	o := lookup(t, engine(src, r), request(t, words("Text.Words"), wordVectors))
	wantResult(t, o, "hit", "")
	if o.Winner.Key != k || o.Winner.FoundBy != "embedding" || o.Winner.Rank != 1 || deref(o.Trail.Verdict.Rule) != "only_pass" {
		t.Fatalf("winner %+v verdict %+v", o.Winner, o.Trail.Verdict)
	}
}

func TestNearestExactRemovedAndCapped(t *testing.T) {
	src := newMemSource()
	exact := src.add(t, words("Text.Words"), goBody("exact"))
	var ks []contract.IntentKey
	for _, obj := range []string{"Text.A", "Text.B", "Text.C", "Text.D"} {
		ks = append(ks, src.add(t, words(obj), goBody(obj)))
	}
	src.nominate(ks[0], exact, ks[1], ks[2], ks[3])
	r := newScript()
	for _, b := range []string{goBody("exact"), goBody("Text.A"), goBody("Text.B"), goBody("Text.C"), goBody("Text.D")} {
		r.bodies[b] = spaceCount
	}
	o := lookup(t, engine(src, r), request(t, words("Text.Words"), wordVectors))
	var got []string
	for _, c := range o.Trail.Candidates {
		got = append(got, fmt.Sprintf("%s/%s/%d", c.Key, c.FoundBy, c.Rank))
	}
	// Nearest returns 4: A, exact, B, C. The exact key is removed, so A, B and C are ranks 1 to 3.
	want := []string{exact.String() + "/exact/0", ks[0].String() + "/embedding/1", ks[1].String() + "/embedding/2", ks[2].String() + "/embedding/3"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("candidates %v, want %v", got, want)
	}
}

func TestTwoPassAgreeExactPreferred(t *testing.T) {
	src := newMemSource()
	big, small := goBody("exact with a much longer comment than the other"), goBody("t")
	exact := src.add(t, words("Text.Words"), big)
	other := src.add(t, words("Text.Tokens"), small)
	src.nominate(other)
	r := newScript()
	r.bodies[big], r.bodies[small] = fieldsCount, fieldsCount
	o := lookup(t, engine(src, r), request(t, words("Text.Words"), wordVectors))
	wantResult(t, o, "hit", "")
	if o.Winner.Key != exact || deref(o.Trail.Verdict.Rule) != "exact_preferred" {
		t.Fatalf("winner %v verdict %+v", o.Winner.Key, o.Trail.Verdict)
	}
	cc := o.Trail.CrossCheck
	if cc == nil || cc.Status != "agree" || cc.FirstDisagreement != nil || cc.Error != nil ||
		!reflect.DeepEqual(cc.Candidates, []string{exact.String(), other.String()}) {
		t.Fatalf("cross-check %+v", cc)
	}
	for _, b := range []string{big, small} {
		if runs := r.runsOf(b); len(runs) != 2 {
			t.Fatalf("body ran %d times, want vector gate plus cross-check", len(runs))
		}
	}
}

func TestTwoPassAgreeSmallestBundle(t *testing.T) {
	src := newMemSource()
	big, small := goBody("a longer comment"), goBody("short")
	kb := src.add(t, words("Text.Tokens"), big)
	ks := src.add(t, words("Text.Pieces"), small)
	src.nominate(kb, ks)
	r := newScript()
	r.bodies[big], r.bodies[small] = fieldsCount, fieldsCount
	o := lookup(t, engine(src, r), request(t, words("Text.Words"), wordVectors))
	wantResult(t, o, "hit", "")
	if o.Winner.Key != ks || deref(o.Trail.Verdict.Rule) != "smallest_bundle" {
		t.Fatalf("winner %v verdict %+v", o.Winner.Key, o.Trail.Verdict)
	}
}

func TestSmallestBundleTieBreaks(t *testing.T) {
	mk := func(path string, bytes, version int) passed {
		return passed{cand: Candidate{Key: contract.IntentKey{Path: path, Hash: strings.Repeat("a", 64)}, FoundBy: "embedding"},
			served: &Served{Version: version, Body: strings.Repeat("x", bytes)}}
	}
	cases := []struct {
		in   []passed
		want int
	}{
		{[]passed{mk("b/x", 10, 1), mk("a/x", 11, 1)}, 0},
		{[]passed{mk("b/x", 10, 1), mk("a/x", 10, 1)}, 1},
		{[]passed{mk("a/x", 10, 2), mk("a/x", 10, 1)}, 1},
	}
	for i, c := range cases {
		got, rule := choose(c.in)
		if got != c.want || rule != "smallest_bundle" {
			t.Errorf("case %d: chose %d rule %s, want %d", i, got, rule, c.want)
		}
	}
	in := []passed{mk("a/x", 1, 1), mk("z/x", 99, 1)}
	in[1].cand.FoundBy = "exact"
	if got, rule := choose(in); got != 1 || rule != "exact_preferred" {
		t.Fatalf("chose %d rule %s, want the exact candidate", got, rule)
	}
}

// firstDiff runs two behaviors on the cross-check rows of want and returns the first index where they differ.
func firstDiff(t *testing.T, want contract.Contract, a, b behavior) int {
	t.Helper()
	k, _ := want.Key()
	types := make([]contract.Type, len(want.Inputs))
	for i, in := range want.Inputs {
		types[i], _ = contract.ParseType(in.Type)
	}
	rows, err := Generate(types, Seed(k.Hash), CrossCheckInputs)
	if err != nil {
		t.Fatal(err)
	}
	for i, row := range rows {
		da, _ := verify.Describe(a(i, row))
		db, _ := verify.Describe(b(i, row))
		if da != db {
			return i
		}
	}
	t.Fatal("behaviors agree on every row")
	return -1
}

func TestTwoPassDisagreeAmbiguous(t *testing.T) {
	src := newMemSource()
	ba, bb := goBody("fields"), goBody("split")
	src.add(t, words("Text.Words"), ba)
	k := src.add(t, words("Text.Tokens"), bb)
	src.nominate(k)
	r := newScript()
	r.bodies[ba], r.bodies[bb] = fieldsCount, spaceSplit
	o := lookup(t, engine(src, r), request(t, words("Text.Words"), wordVectors))
	wantResult(t, o, "miss", "ambiguous")
	want := firstDiff(t, words("Text.Words"), fieldsCount, spaceSplit)
	cc := o.Trail.CrossCheck
	if cc == nil || cc.Status != "disagree" || deref(cc.FirstDisagreement) != want || cc.Error != nil {
		t.Fatalf("cross-check %+v, want first disagreement %d", cc, want)
	}
}

func TestCrossCheckErrorResultIsDisagreement(t *testing.T) {
	src := newMemSource()
	ba, bb := goBody("one"), goBody("two")
	src.add(t, words("Text.Words"), ba)
	k := src.add(t, words("Text.Tokens"), bb)
	src.nominate(k)
	r := newScript()
	errOn5 := func(i int, in []json.RawMessage) plugin.Result {
		if i == 5 { // only the 200-row cross-check has an input 5
			return plugin.Result{Error: "same error"}
		}
		return fieldsCount(i, in)
	}
	r.bodies[ba], r.bodies[bb] = errOn5, errOn5
	o := lookup(t, engine(src, r), request(t, words("Text.Words"), wordVectors))
	wantResult(t, o, "miss", "ambiguous")
	if cc := o.Trail.CrossCheck; cc == nil || cc.Status != "disagree" || deref(cc.FirstDisagreement) != 5 {
		t.Fatalf("cross-check %+v", cc)
	}
}

func TestCrossCheckRunErrorIsError(t *testing.T) {
	src := newMemSource()
	ba, bb := goBody("one"), goBody("two")
	src.add(t, words("Text.Words"), ba)
	k := src.add(t, words("Text.Tokens"), bb)
	src.nominate(k)
	r := newScript()
	r.bodies[ba] = fieldsCount
	r.bodies[bb] = fieldsCount
	r.onRun = func(context.Context) error {
		if len(r.runs()) == 4 { // the second candidate's cross-check run
			return sandbox.ErrOutputTooLarge
		}
		return nil
	}
	o := lookup(t, engine(src, r), request(t, words("Text.Words"), wordVectors))
	wantResult(t, o, "miss", "ambiguous")
	if cc := o.Trail.CrossCheck; cc == nil || cc.Status != "error" || deref(cc.Error) != "sandbox" || cc.FirstDisagreement != nil {
		t.Fatalf("cross-check %+v", cc)
	}
}

// TestUndecidedWithPassIsAmbiguous: one pass plus one candidate of each undecided class is ambiguous, with no
// cross-check. A compile failure reported by the sandbox is undecided.
func TestUndecidedWithPassIsAmbiguous(t *testing.T) {
	cases := []struct {
		class string
		runs  int
		setup func(r *scriptRunner, e *Engine, bb string)
	}{
		{"timeout", 2, func(r *scriptRunner, _ *Engine, bb string) { r.errs[bb] = fmt.Errorf("run: %w", sandbox.ErrTimeout) }},
		{"sandbox", 2, func(r *scriptRunner, _ *Engine, bb string) { r.errs[bb] = errors.New("podman error: no space") }},
		{"compile", 2, func(r *scriptRunner, _ *Engine, bb string) {
			r.errs[bb] = fmt.Errorf("%w: undefined: x", sandbox.ErrCompile)
		}},
		{"harness", 2, func(r *scriptRunner, _ *Engine, bb string) { r.raw[bb] = []byte(`{"nonce":"wrong","results":[]}`) }},
		{"budget", 1, func(r *scriptRunner, e *Engine, _ string) {
			clk := &fakeClock{t: time.Unix(1700000000, 0)}
			r.onRun = func(context.Context) error { clk.advance(250 * time.Second); return nil }
			e.Now = clk.now
		}},
	}
	for _, c := range cases {
		t.Run(c.class, func(t *testing.T) {
			src := newMemSource()
			ba, bb := goBody("one"), goBody("two")
			src.add(t, words("Text.Words"), ba)
			src.nominate(src.add(t, words("Text.Tokens"), bb))
			r := newScript()
			r.bodies[ba], r.bodies[bb] = fieldsCount, fieldsCount
			e := engine(src, r)
			c.setup(r, e, bb)
			o := lookup(t, e, request(t, words("Text.Words"), wordVectors))
			wantResult(t, o, "miss", "ambiguous")
			if g := vg(t, o, 0); g.Status != "pass" {
				t.Fatalf("first vector gate %+v", g)
			}
			if g := vg(t, o, 1); g.Status != "error" || deref(g.Error) != c.class {
				t.Fatalf("vector gate %+v", g)
			}
			if o.Trail.CrossCheck != nil || len(r.runs()) != c.runs {
				t.Fatalf("cross-check %+v runs %d", o.Trail.CrossCheck, len(r.runs()))
			}
		})
	}
}

func TestAllUndecidedIsAllFailed(t *testing.T) {
	src := newMemSource()
	ba, bb := goBody("one"), goBody("two")
	src.add(t, words("Text.Words"), ba)
	k := src.add(t, words("Text.Tokens"), bb)
	src.nominate(k)
	r := newScript()
	r.errs[ba] = sandbox.ErrTimeout
	r.errs[bb] = errors.New("podman error: no space")
	o := lookup(t, engine(src, r), request(t, words("Text.Words"), wordVectors))
	wantResult(t, o, "miss", "all_failed")
	if deref(vg(t, o, 0).Error) != "timeout" || deref(vg(t, o, 1).Error) != "sandbox" {
		t.Fatalf("trail %s", trailJSON(o.Trail))
	}
}

func TestHarnessParseErrorIsHarness(t *testing.T) {
	src := newMemSource()
	body := goBody("one")
	src.add(t, words("Text.Words"), body)
	r := &rawRunner{stdout: []byte(`{"nonce":"wrong","results":[]}`)}
	o := lookup(t, engine(src, r), request(t, words("Text.Words"), wordVectors))
	wantResult(t, o, "miss", "all_failed")
	if g := vg(t, o, 0); g.Status != "error" || deref(g.Error) != "harness" {
		t.Fatalf("vector gate %+v", g)
	}
}

// rawRunner returns fixed stdout.
type rawRunner struct{ stdout []byte }

func (r *rawRunner) RunSpec(context.Context, plugin.RunSpec, plugin.Project, []byte) ([]byte, error) {
	return r.stdout, nil
}

type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

func TestBudgetStopsRuns(t *testing.T) {
	t.Run("fake clock", func(t *testing.T) {
		src := newMemSource()
		bodies := []string{goBody("one"), goBody("two"), goBody("three")}
		src.add(t, words("Text.Words"), bodies[0])
		src.nominate(src.add(t, words("Text.Tokens"), bodies[1]), src.add(t, words("Text.Pieces"), bodies[2]))
		r := newScript()
		for _, b := range bodies {
			r.bodies[b] = fieldsCount
		}
		clk := &fakeClock{t: time.Unix(1700000000, 0)}
		r.onRun = func(context.Context) error { clk.advance(250 * time.Second); return nil }
		e := engine(src, r)
		e.Now = clk.now
		o := lookup(t, e, request(t, words("Text.Words"), wordVectors))
		wantResult(t, o, "miss", "ambiguous")
		if len(r.runs()) != 1 {
			t.Fatalf("%d runs after the budget, want 1", len(r.runs()))
		}
		for i := 1; i < 3; i++ {
			if g := vg(t, o, i); g.Status != "error" || deref(g.Error) != "budget" || g.MS != 0 {
				t.Fatalf("candidate %d vector gate %+v", i, g)
			}
		}
		if g := vg(t, o, 0); g.Status != "pass" || g.MS != 250000 || o.Trail.MS != 250000 {
			t.Fatalf("first vector gate %+v, trail ms %d", g, o.Trail.MS)
		}
	})
	t.Run("deadline during a run or a lock wait", func(t *testing.T) {
		src := newMemSource()
		ba, bb := goBody("one"), goBody("two")
		src.add(t, words("Text.Words"), ba)
		src.nominate(src.add(t, words("Text.Tokens"), bb))
		r := newScript()
		r.onRun = func(ctx context.Context) error {
			<-ctx.Done()
			return fmt.Errorf("wait for sandbox lock: %w", ctx.Err())
		}
		e := engine(src, r)
		e.Budget = 50 * time.Millisecond
		o := lookup(t, e, request(t, words("Text.Words"), wordVectors))
		wantResult(t, o, "miss", "all_failed")
		if len(r.runs()) != 1 || deref(vg(t, o, 0).Error) != "budget" || deref(vg(t, o, 1).Error) != "budget" {
			t.Fatalf("runs %d trail %s", len(r.runs()), trailJSON(o.Trail))
		}
	})
}

// The budget's deadline reaches the run's context: a runner that blocks until its context ends returns at the budget
// (well inside the 30 s run limit) and the candidate is undecided with error budget. The test bounds its own wait, so a
// budget that does not reach the run fails in seconds rather than at the go test timeout.
func TestBudgetDeadlineReachesRun(t *testing.T) {
	src := newMemSource()
	src.add(t, words("Text.Words"), goBody("one"))
	r := newScript()
	r.onRun = func(ctx context.Context) error {
		<-ctx.Done()
		return ctx.Err()
	}
	e := engine(src, r)
	e.Budget = 20 * time.Millisecond
	req := request(t, words("Text.Words"), wordVectors)
	type result struct {
		o   Outcome
		err error
	}
	done := make(chan result, 1)
	start := time.Now()
	go func() {
		o, err := e.Lookup(context.Background(), req)
		done <- result{o, err}
	}()
	select {
	case got := <-done:
		if got.err != nil {
			t.Fatalf("lookup: %v", got.err)
		}
		wantResult(t, got.o, "miss", "all_failed")
		if g := vg(t, got.o, 0); g.Status != "error" || deref(g.Error) != "budget" {
			t.Fatalf("vector gate %+v", g)
		}
		if d := time.Since(start); d > time.Second {
			t.Fatalf("returned after %v, want within a second of the 20 ms budget", d)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the run did not end at the budget: the budget's deadline does not reach the run's context")
	}
}

func TestCallerCancelIsError(t *testing.T) {
	src := newMemSource()
	body := goBody("one")
	src.add(t, words("Text.Words"), body)
	r := newScript()
	ctx, cancel := context.WithCancel(context.Background())
	r.onRun = func(c context.Context) error { cancel(); <-c.Done(); return c.Err() }
	if _, err := engine(src, r).Lookup(ctx, request(t, words("Text.Words"), wordVectors)); !errors.Is(err, context.Canceled) {
		t.Fatalf("err %v, want context.Canceled", err)
	}
}

// TestCompileIsFail: a lint or generate failure of a stored body (deterministic, found before any run) counts as a
// fail, so one pass plus such candidates is a hit.
func TestCompileIsFail(t *testing.T) {
	src := newMemSource()
	lintBad := "package main\n\nfunc init() {}\n\nfunc Run(in In) (Out, error) { return Out{}, nil }\n"
	parseBad := "package main\n\nfunc Run(in In) (Out, error) {\n"
	good := goBody("good")
	src.add(t, words("Text.Words"), lintBad)
	src.nominate(src.add(t, words("Text.Tokens"), parseBad), src.add(t, words("Text.Pieces"), good))
	r := newScript()
	r.bodies[good] = fieldsCount
	o := lookup(t, engine(src, r), request(t, words("Text.Words"), wordVectors))
	wantResult(t, o, "hit", "")
	for i := 0; i < 2; i++ {
		if g := vg(t, o, i); g.Status != "error" || deref(g.Error) != "compile" {
			t.Fatalf("candidate %d vector gate %+v", i, g)
		}
	}
	if len(r.runsOf(lintBad)) != 0 || len(r.runsOf(parseBad)) != 0 || deref(o.Trail.Verdict.Rule) != "only_pass" {
		t.Fatalf("a body that failed Generate ran or verdict %+v", o.Trail.Verdict)
	}
}

// TestSandboxCompileIsUndecided: a compile failure reported by the sandbox is undecided, so one pass plus one such
// candidate is ambiguous, and alone it is all_failed.
func TestSandboxCompileIsUndecided(t *testing.T) {
	src := newMemSource()
	good, compileBad := goBody("good"), goBody("does not compile")
	src.add(t, words("Text.Words"), good)
	src.nominate(src.add(t, words("Text.Tokens"), compileBad))
	r := newScript()
	r.bodies[good] = fieldsCount
	r.errs[compileBad] = fmt.Errorf("%w: undefined: x", sandbox.ErrCompile)
	o := lookup(t, engine(src, r), request(t, words("Text.Words"), wordVectors))
	wantResult(t, o, "miss", "ambiguous")
	if g := vg(t, o, 1); g.Status != "error" || deref(g.Error) != "compile" {
		t.Fatalf("vector gate %+v", g)
	}
	if o.Trail.CrossCheck != nil || len(r.runsOf(compileBad)) != 1 {
		t.Fatalf("cross-check %+v runs %d", o.Trail.CrossCheck, len(r.runsOf(compileBad)))
	}
	r.errs[good] = r.errs[compileBad]
	wantResult(t, lookup(t, engine(src, r), request(t, words("Text.Words"), wordVectors)), "miss", "all_failed")
}

// TestNearestExtrasCapped: a Source that returns more than k candidates still gives at most 3 embedding candidates.
func TestNearestExtrasCapped(t *testing.T) {
	src := newMemSource()
	src.ignoreK = true
	r := newScript()
	var want []string
	for i, obj := range []string{"Text.A", "Text.B", "Text.C", "Text.D", "Text.E", "Text.F"} {
		k := src.add(t, words(obj), goBody(obj))
		src.nominate(k)
		r.bodies[goBody(obj)] = spaceCount
		if i < 3 {
			want = append(want, fmt.Sprintf("%s/embedding/%d", k, i+1))
		}
	}
	o := lookup(t, engine(src, r), request(t, words("Text.Words"), wordVectors))
	var got []string
	for _, c := range o.Trail.Candidates {
		got = append(got, fmt.Sprintf("%s/%s/%d", c.Key, c.FoundBy, c.Rank))
	}
	if !reflect.DeepEqual(got, want) || len(r.runs()) != 3 {
		t.Fatalf("candidates %v runs %d, want %v", got, len(r.runs()), want)
	}
}

// TestThirdPassDisagreesAmbiguous: the cross-check compares every passing candidate, not only the first two.
func TestThirdPassDisagreesAmbiguous(t *testing.T) {
	src := newMemSource()
	ba, bb, bc := goBody("one"), goBody("two"), goBody("three")
	src.add(t, words("Text.Words"), ba)
	src.nominate(src.add(t, words("Text.Tokens"), bb), src.add(t, words("Text.Pieces"), bc))
	r := newScript()
	r.bodies[ba], r.bodies[bb], r.bodies[bc] = fieldsCount, fieldsCount, spaceSplit
	o := lookup(t, engine(src, r), request(t, words("Text.Words"), wordVectors))
	wantResult(t, o, "miss", "ambiguous")
	want := firstDiff(t, words("Text.Words"), fieldsCount, spaceSplit)
	cc := o.Trail.CrossCheck
	if cc == nil || cc.Status != "disagree" || deref(cc.FirstDisagreement) != want || len(cc.Candidates) != 3 {
		t.Fatalf("cross-check %+v, want first disagreement %d", cc, want)
	}
}

// TestResultCountMismatchIsHarness: a runner that answers more or fewer results than inputs is a harness error,
// never a pass and never a panic.
func TestResultCountMismatchIsHarness(t *testing.T) {
	for _, d := range []int{1, -1, -3} {
		t.Run(fmt.Sprint(d), func(t *testing.T) {
			src := newMemSource()
			body := goBody("one")
			src.add(t, words("Text.Words"), body)
			r := newScript()
			r.bodies[body] = fieldsCount
			r.delta[body] = d
			o := lookup(t, engine(src, r), request(t, words("Text.Words"), wordVectors))
			wantResult(t, o, "miss", "all_failed")
			if g := vg(t, o, 0); g.Status != "error" || deref(g.Error) != "harness" || g.Passed != 0 {
				t.Fatalf("vector gate %+v", g)
			}
		})
	}
	t.Run("cross-check", func(t *testing.T) {
		src := newMemSource()
		ba, bb := goBody("one"), goBody("two")
		src.add(t, words("Text.Words"), ba)
		src.nominate(src.add(t, words("Text.Tokens"), bb))
		r := newScript()
		r.bodies[ba], r.bodies[bb] = fieldsCount, fieldsCount
		r.onRun = func(context.Context) error {
			if len(r.runs()) == 2 { // after both vector gates: ba's cross-check run answers one extra result
				r.mu.Lock()
				r.delta[ba] = 1
				r.mu.Unlock()
			}
			return nil
		}
		o := lookup(t, engine(src, r), request(t, words("Text.Words"), wordVectors))
		wantResult(t, o, "miss", "ambiguous")
		if cc := o.Trail.CrossCheck; cc == nil || cc.Status != "error" || deref(cc.Error) != "harness" {
			t.Fatalf("cross-check %+v", cc)
		}
	})
}

// TestCrossCheckFailureSpellings: two candidates that spell the same failure differently agree on it.
func TestCrossCheckFailureSpellings(t *testing.T) {
	src := newMemSource()
	ba, bb := goBody("one"), goBody("two")
	src.add(t, words("Text.Words", "too_long"), ba)
	src.nominate(src.add(t, words("Text.Tokens", "Too_Long"), bb))
	failAs := func(name string) behavior {
		return func(i int, in []json.RawMessage) plugin.Result {
			s, _ := str(in, 0)
			if s == "x" || i == 5 { // only the 200-row cross-check has an input 5
				return plugin.Result{Failure: name}
			}
			return fieldsCount(i, in)
		}
	}
	r := newScript()
	r.bodies[ba], r.bodies[bb] = failAs("too_long"), failAs("Too_Long")
	o := lookup(t, engine(src, r), request(t, words("Text.Words", "too_long"),
		`[{"input":["two words"],"expect":{"output":[2]}},{"input":["x"],"expect":{"failure":"too_long"}}]`))
	wantResult(t, o, "hit", "")
	if cc := o.Trail.CrossCheck; cc == nil || cc.Status != "agree" {
		t.Fatalf("cross-check %+v", cc)
	}
}

// TestCorruptRenderingIsError: a served body whose sha256 is not its content hash is a Source error, never a hit.
func TestCorruptRenderingIsError(t *testing.T) {
	for _, pinned := range []bool{false, true} {
		t.Run(fmt.Sprint("pinned ", pinned), func(t *testing.T) {
			src := newMemSource()
			body := goBody("one")
			k := src.add(t, words("Text.Words"), body)
			r := newScript()
			r.bodies[body], r.bodies[goBody("tampered")] = fieldsCount, fieldsCount
			req := request(t, words("Text.Words"), wordVectors)
			if pinned {
				req.Pin = pinFor(t, src, k)
			}
			src.served[k.Hash].Body = goBody("tampered")
			o, err := engine(src, r).Lookup(context.Background(), req)
			if !errors.Is(err, ErrCorruptRendering) || o.Result == "hit" || len(r.runs()) != 0 {
				t.Fatalf("err %v result %q runs %d", err, o.Result, len(r.runs()))
			}
		})
	}
}

type recPrefilter struct {
	mu   sync.Mutex
	seen []string
	keep bool
	err  error
}

func (p *recPrefilter) Keep(_ context.Context, _, cand contract.Contract) (bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.seen = append(p.seen, cand.Object)
	return p.keep, p.err
}

func TestPrefilterRejectOnlyEmbedding(t *testing.T) {
	src := newMemSource()
	ba, bb := goBody("one"), goBody("two")
	src.add(t, words("Text.Words"), ba)
	src.nominate(src.add(t, words("Text.Tokens"), bb))
	r := newScript()
	r.bodies[ba], r.bodies[bb] = fieldsCount, fieldsCount
	pf := &recPrefilter{keep: false}
	e := engine(src, r)
	e.Prefilter = pf
	o := lookup(t, e, request(t, words("Text.Words"), wordVectors))
	wantResult(t, o, "hit", "")
	if !reflect.DeepEqual(pf.seen, []string{"Text.Tokens"}) {
		t.Fatalf("prefilter saw %v, want only the embedding candidate", pf.seen)
	}
	if c := o.Trail.Candidates; c[0].Prefilter != "skipped" || c[1].Prefilter != "reject" || c[1].VectorGate.Status != "skipped" {
		t.Fatalf("trail %s", trailJSON(o.Trail))
	}
	if len(r.runsOf(bb)) != 0 || deref(o.Trail.Verdict.Rule) != "only_pass" {
		t.Fatal("rejected candidate ran")
	}
}

func TestPrefilterErrorProceeds(t *testing.T) {
	src := newMemSource()
	body := goBody("tokens")
	src.nominate(src.add(t, words("Text.Tokens"), body))
	r := newScript()
	r.bodies[body] = fieldsCount
	e := engine(src, r)
	e.Prefilter = &recPrefilter{keep: false, err: errBoom}
	o := lookup(t, e, request(t, words("Text.Words"), wordVectors))
	wantResult(t, o, "hit", "")
	if c := o.Trail.Candidates[0]; c.Prefilter != "error" || c.VectorGate.Status != "pass" {
		t.Fatalf("candidate %+v", c)
	}
}

func TestPrefilterNeverAccepts(t *testing.T) {
	src := newMemSource()
	body := goBody("tokens")
	src.nominate(src.add(t, words("Text.Tokens"), body))
	r := newScript()
	r.bodies[body] = spaceCount
	e := engine(src, r)
	e.Prefilter = &recPrefilter{keep: true}
	o := lookup(t, e, request(t, words("Text.Words"), wordVectors))
	wantResult(t, o, "miss", "all_failed")
	if c := o.Trail.Candidates[0]; c.Prefilter != "pass" || c.VectorGate.Status != "fail" || len(r.runs()) != 1 {
		t.Fatalf("candidate %+v runs %d", c, len(r.runs()))
	}
}

func pinFor(t *testing.T, src *memSource, k contract.IntentKey) *Pin {
	t.Helper()
	v, err := BundleVersion(src.served[k.Hash].ContentHash)
	if err != nil {
		t.Fatal(err)
	}
	return &Pin{ID: BundleID(k), Version: v}
}

func TestPinnedOnlyCandidate(t *testing.T) {
	src := newMemSource()
	ba, bb := goBody("exact"), goBody("pinned")
	src.add(t, words("Text.Words"), ba)
	pk := src.add(t, words("Text.Tokens"), bb)
	src.nominate(pk)
	r := newScript()
	r.bodies[ba], r.bodies[bb] = fieldsCount, fieldsCount
	req := request(t, words("Text.Words"), wordVectors)
	req.Pin = pinFor(t, src, pk)
	o := lookup(t, engine(src, r), req)
	wantResult(t, o, "hit", "")
	if src.nearestCalls != 0 || len(o.Trail.Candidates) != 1 || o.Winner.Key != pk || o.Winner.FoundBy != "pinned" || o.Winner.Rank != 0 {
		t.Fatalf("nearest %d trail %s", src.nearestCalls, trailJSON(o.Trail))
	}
	p := o.Trail.Pinned
	if p == nil || !p.Resolved || p.ID != req.Pin.ID || p.Version != req.Pin.Version || o.Trail.Embedding != "skipped" {
		t.Fatalf("trail %s", trailJSON(o.Trail))
	}
	if len(r.runsOf(ba)) != 0 || o.BundleVersion != req.Pin.Version {
		t.Fatal("exact candidate ran in pinned mode")
	}
}

func TestPinnedVersionMismatch(t *testing.T) {
	src := newMemSource()
	body := goBody("pinned")
	pk := src.add(t, words("Text.Words"), body)
	r := newScript()
	r.bodies[body] = fieldsCount
	cases := map[string]func(req *Request){
		"other version": func(req *Request) { req.Pin.Version = "bv1-" + strings.Repeat("0", 64) },
		"not stored":    func(req *Request) { req.Pin.ID = pk.Path + "@" + strings.Repeat("0", 64) },
		"other path":    func(req *Request) { req.Pin.ID = "text/other/count@" + pk.Hash },
		"unserved": func(req *Request) {
			delete(src.served, pk.Hash)
		},
	}
	for name, mod := range cases {
		t.Run(name, func(t *testing.T) {
			src.add(t, words("Text.Words"), body)
			req := request(t, words("Text.Words"), wordVectors)
			req.Pin = pinFor(t, src, pk)
			mod(&req)
			o := lookup(t, engine(src, r), req)
			wantResult(t, o, "miss", "no_candidate")
			if p := o.Trail.Pinned; p == nil || p.Resolved || len(o.Trail.Candidates) != 0 || o.Trail.Embedding != "skipped" {
				t.Fatalf("trail %s", trailJSON(o.Trail))
			}
		})
	}
	if len(r.runs()) != 0 || src.nearestCalls != 0 {
		t.Fatalf("runs %d nearest %d", len(r.runs()), src.nearestCalls)
	}
}

func TestPinnedMalformedIsErrInvalid(t *testing.T) {
	req := request(t, words("Text.Words"), wordVectors)
	req.Pin = &Pin{ID: "nope", Version: "bv1-x"}
	if _, err := engine(failSource{t}, newScript()).Lookup(context.Background(), req); !errors.Is(err, ErrInvalid) {
		t.Fatalf("err %v", err)
	}
}

func TestNearestErrorReturned(t *testing.T) {
	src := newMemSource()
	src.add(t, words("Text.Words"), goBody("exact"))
	src.nearestErr = errBoom
	r := newScript()
	if _, err := engine(src, r).Lookup(context.Background(), request(t, words("Text.Words"), wordVectors)); !errors.Is(err, errBoom) {
		t.Fatalf("err %v, want the Nearest error", err)
	}
	if len(r.runs()) != 0 {
		t.Fatal("ran with a partial candidate set")
	}
	src.nearestErr, src.exactErr = nil, errBoom
	if _, err := engine(src, r).Lookup(context.Background(), request(t, words("Text.Words"), wordVectors)); !errors.Is(err, errBoom) {
		t.Fatalf("err %v, want the Exact error", err)
	}
}

func TestNoEmbedderUnavailable(t *testing.T) {
	src := newMemSource()
	body := goBody("exact")
	src.add(t, words("Text.Words"), body)
	src.nearestErr = fmt.Errorf("nearest: %w", ErrNoEmbedder)
	r := newScript()
	r.bodies[body] = fieldsCount
	o := lookup(t, engine(src, r), request(t, words("Text.Words"), wordVectors))
	wantResult(t, o, "hit", "")
	if o.Trail.Embedding != "unavailable" {
		t.Fatalf("embedding %q", o.Trail.Embedding)
	}
}

func pair(verb string, inputs []contract.Param, outputs []string) contract.Contract {
	return contract.Contract{Verb: verb, Object: "Text.Pair", Inputs: inputs, Outputs: outputs, Effects: []string{}, Traits: []string{}}
}

func TestMappingAppliedToRunAndCrossCheck(t *testing.T) {
	want := pair("Join", []contract.Param{{Name: "a", Type: "string"}, {Name: "n", Type: "int64"}}, []string{"string", "int64"})
	stored := pair("Merge", []contract.Param{{Name: "n", Type: "int64"}, {Name: "a", Type: "string"}}, []string{"int64", "string"})
	inOrder := func(_ int, in []json.RawMessage) plugin.Result {
		a, ok1 := str(in, 0)
		n, ok2 := num(in, 1)
		if !ok1 || !ok2 {
			return decodeErr()
		}
		return out(a+"!", n)
	}
	reversed := func(_ int, in []json.RawMessage) plugin.Result {
		n, ok1 := num(in, 0)
		a, ok2 := str(in, 1)
		if !ok1 || !ok2 {
			return decodeErr()
		}
		return out(n, a+"!")
	}
	vectors := `[{"input":["x",3],"expect":{"output":["x!",3]}}]`
	revBody := goBody("reversed")

	t.Run("vector gate", func(t *testing.T) {
		src := newMemSource()
		src.nominate(src.add(t, stored, revBody))
		r := newScript()
		r.bodies[revBody] = reversed
		o := lookup(t, engine(src, r), request(t, want, vectors))
		wantResult(t, o, "hit", "")
		if !reflect.DeepEqual(o.Mapping.Input, []int{1, 0}) || !reflect.DeepEqual(o.Mapping.Output, []int{1, 0}) {
			t.Fatalf("mapping %+v", o.Mapping)
		}
		if runs := r.runs(); len(runs) != 1 || !bytes.Contains(runs[0].stdin, []byte(`"input":[3,"x"]`)) {
			t.Fatalf("stdin %s, want stored order", runs[0].stdin)
		}
	})
	t.Run("cross-check", func(t *testing.T) {
		src := newMemSource()
		exactBody := goBody("in order")
		src.add(t, want, exactBody)
		src.nominate(src.add(t, stored, revBody))
		r := newScript()
		r.bodies[exactBody], r.bodies[revBody] = inOrder, reversed
		o := lookup(t, engine(src, r), request(t, want, vectors))
		wantResult(t, o, "hit", "")
		if o.Trail.CrossCheck.Status != "agree" {
			t.Fatalf("cross-check %+v", o.Trail.CrossCheck)
		}
		rowsOf := func(c runCall) [][]json.RawMessage {
			var req struct {
				Vectors []struct{ Input []json.RawMessage } `json:"vectors"`
			}
			if err := json.Unmarshal(c.stdin, &req); err != nil {
				t.Fatal(err)
			}
			var rows [][]json.RawMessage
			for _, v := range req.Vectors {
				rows = append(rows, v.Input)
			}
			return rows
		}
		a, b := rowsOf(r.runsOf(exactBody)[1]), rowsOf(r.runsOf(revBody)[1])
		if len(a) != CrossCheckInputs || len(b) != CrossCheckInputs {
			t.Fatalf("rows %d and %d", len(a), len(b))
		}
		for i := range a {
			if string(a[i][0]) != string(b[i][1]) || string(a[i][1]) != string(b[i][0]) {
				t.Fatalf("row %d: %s vs %s", i, a[i], b[i])
			}
		}
	})
}

// TestMappingThreeCycle: requester (string, int64, bool) -> (string, int64, bool) against a rival stored as
// (bool, string, int64) -> (bool, string, int64). The mapping is a 3-cycle, so it differs from its inverse, unlike a
// swap: the cross-check only agrees when inputs are mapped forward and outputs mapped back.
func TestMappingThreeCycle(t *testing.T) {
	want := pair("Join", []contract.Param{{Name: "s", Type: "string"}, {Name: "n", Type: "int64"}, {Name: "b", Type: "bool"}},
		[]string{"string", "int64", "bool"})
	stored := pair("Merge", []contract.Param{{Name: "flag", Type: "bool"}, {Name: "text", Type: "string"}, {Name: "count", Type: "int64"}},
		[]string{"bool", "string", "int64"})
	boolAt := func(in []json.RawMessage, i int) (bool, bool) {
		var b bool
		return b, json.Unmarshal(in[i], &b) == nil
	}
	inOrder := func(_ int, in []json.RawMessage) plugin.Result {
		s, ok1 := str(in, 0)
		n, ok2 := num(in, 1)
		b, ok3 := boolAt(in, 2)
		if !ok1 || !ok2 || !ok3 {
			return decodeErr()
		}
		return out(s+"!", n+1, !b)
	}
	cycled := func(_ int, in []json.RawMessage) plugin.Result {
		b, ok1 := boolAt(in, 0)
		s, ok2 := str(in, 1)
		n, ok3 := num(in, 2)
		if !ok1 || !ok2 || !ok3 {
			return decodeErr()
		}
		return out(!b, s+"!", n+1)
	}
	src := newMemSource()
	exactBody, cycBody := goBody("in order"), goBody("cycled")
	exact := src.add(t, want, exactBody)
	src.nominate(src.add(t, stored, cycBody))
	r := newScript()
	r.bodies[exactBody], r.bodies[cycBody] = inOrder, cycled
	o := lookup(t, engine(src, r), request(t, want, `[{"input":["x",3,true],"expect":{"output":["x!",4,false]}}]`))
	wantResult(t, o, "hit", "")
	if o.Winner.Key != exact || vg(t, o, 1).Status != "pass" {
		t.Fatalf("winner %v trail %s", o.Winner.Key, trailJSON(o.Trail))
	}
	if cc := o.Trail.CrossCheck; cc == nil || cc.Status != "agree" {
		t.Fatalf("cross-check %+v", cc)
	}
	if runs := r.runsOf(cycBody); len(runs) != 2 || !bytes.Contains(runs[0].stdin, []byte(`"input":[true,"x",3]`)) {
		t.Fatalf("runs %d, want the vector gate in stored order", len(runs))
	}
}

func TestSeedRecorded(t *testing.T) {
	src := newMemSource()
	ba, bb := goBody("one"), goBody("two")
	src.add(t, words("Text.Words"), ba)
	src.nominate(src.add(t, words("Text.Tokens"), bb))
	r := newScript()
	r.bodies[ba], r.bodies[bb] = fieldsCount, fieldsCount
	o := lookup(t, engine(src, r), request(t, words("Text.Words"), wordVectors))
	k, _ := words("Text.Words").Key()
	cc := o.Trail.CrossCheck
	if cc == nil || cc.Seed != fmt.Sprintf("%016x", Seed(k.Hash)) || len(cc.Seed) != 16 || cc.Generator != GeneratorName || cc.Inputs != CrossCheckInputs {
		t.Fatalf("cross-check %+v", cc)
	}
}

func TestTrailNoValues(t *testing.T) {
	const input, expected, output = "zebraquux", "31337", "777777"
	check := func(t *testing.T, o Outcome) {
		t.Helper()
		b, err := o.Trail.Marshal()
		if err != nil {
			t.Fatal(err)
		}
		for _, s := range []string{input, expected, output, `"output"`, `"expect"`, `"input"`, "package main"} {
			if bytes.Contains(b, []byte(s)) {
				t.Fatalf("trail contains %q: %s", s, b)
			}
		}
	}
	t.Run("failing", func(t *testing.T) {
		src := newMemSource()
		body := goBody("one")
		src.add(t, words("Text.Words"), body)
		r := newScript()
		r.bodies[body] = func(int, []json.RawMessage) plugin.Result { return out(777777) }
		o := lookup(t, engine(src, r), request(t, words("Text.Words"), `[{"input":["zebraquux"],"expect":{"output":[31337]}}]`))
		wantResult(t, o, "miss", "all_failed")
		check(t, o)
	})
	t.Run("ambiguous", func(t *testing.T) {
		echo := func(obj string) contract.Contract {
			return contract.Contract{Verb: "Echo", Object: obj, Inputs: []contract.Param{{Name: "text", Type: "string"}},
				Outputs: []string{"string"}, Effects: []string{}, Traits: []string{}}
		}
		src := newMemSource()
		ba, bb := goBody("one"), goBody("two")
		src.add(t, echo("Text.Value"), ba)
		src.nominate(src.add(t, echo("Text.Other"), bb))
		r := newScript()
		r.bodies[ba] = func(_ int, in []json.RawMessage) plugin.Result { s, _ := str(in, 0); return out(s) }
		r.bodies[bb] = func(_ int, in []json.RawMessage) plugin.Result { s, _ := str(in, 0); return out(strings.TrimSpace(s)) }
		o := lookup(t, engine(src, r), request(t, echo("Text.Value"), `[{"input":["zebraquux"],"expect":{"output":["zebraquux"]}}]`))
		wantResult(t, o, "miss", "ambiguous")
		check(t, o)
	})
}

func TestExpectationsNeverInStdin(t *testing.T) {
	c := words("Text.Words", "too_long")
	src := newMemSource()
	ba, bb := goBody("one"), goBody("two")
	src.add(t, c, ba)
	src.nominate(src.add(t, words("Text.Tokens", "Too_Long"), bb))
	r := newScript()
	fn := func(_ int, in []json.RawMessage) plugin.Result {
		s, _ := str(in, 0)
		if s == "x" {
			return plugin.Result{Failure: "too_long"}
		}
		return out(424242)
	}
	r.bodies[ba], r.bodies[bb] = fn, fn
	o := lookup(t, engine(src, r), request(t, c, `[{"input":["abc"],"expect":{"output":[424242]}},{"input":["x"],"expect":{"failure":"too_long"}}]`))
	if len(r.runs()) < 2 {
		t.Fatalf("runs %d trail %s", len(r.runs()), trailJSON(o.Trail))
	}
	for _, run := range r.runs() {
		for _, s := range []string{"424242", "too_long", "Too_Long", "expect", "output", "failure"} {
			if bytes.Contains(run.stdin, []byte(s)) {
				t.Fatalf("stdin contains %q", s)
			}
		}
	}
}

func TestDecideTable(t *testing.T) {
	for p := 0; p <= 3; p++ {
		for f := 0; f <= 3; f++ {
			for u := 0; u <= 3; u++ {
				for _, cross := range []string{"", "agree", "disagree", "error"} {
					result, reason := decide(p, f, u, cross)
					name := fmt.Sprintf("p%d f%d u%d cross %q: %s/%s", p, f, u, cross, result, reason)
					if (result == "hit") != (reason == "") || (result != "hit" && result != "miss") {
						t.Fatalf("%s: malformed", name)
					}
					if p+f+u == 0 && reason != "no_candidate" {
						t.Errorf("%s: nothing reached the vector gate", name)
					}
					if p == 0 && p+f+u > 0 && reason != "all_failed" {
						t.Errorf("%s: none passed", name)
					}
					if p >= 1 && u >= 1 && reason != "ambiguous" {
						t.Errorf("%s: a pass with an undecided rival", name)
					}
					if p == 1 && u == 0 && result != "hit" {
						t.Errorf("%s: exactly one pass", name)
					}
					if p >= 2 && u == 0 && (cross == "agree") != (result == "hit") {
						t.Errorf("%s: two or more passed", name)
					}
					if p >= 2 && u == 0 && cross != "agree" && reason != "ambiguous" {
						t.Errorf("%s: cross-check did not agree", name)
					}
				}
			}
		}
	}
}

// Twins on float64 -> int64: round half up and round half to even agree everywhere but on .5 values.
func roundContract(trait string) contract.Contract {
	return contract.Contract{Verb: "Round", Object: "Number.Float", Inputs: []contract.Param{{Name: "x", Type: "float64"}},
		Outputs: []string{"int64"}, Effects: []string{}, Traits: []string{trait}, Failures: []string{}}
}

const (
	halfUpBody   = "package main\n\nimport \"math\"\n\nfunc Run(in In) (Out, error) { return Out{R0: int64(math.Floor(in.X + 0.5))}, nil }\n"
	halfEvenBody = "package main\n\nimport \"math\"\n\nfunc Run(in In) (Out, error) { return Out{R0: int64(math.RoundToEven(in.X))}, nil }\n"
)

func twinSource(t *testing.T) (*memSource, contract.IntentKey) {
	src := newMemSource()
	up := src.add(t, roundContract("half up"), halfUpBody)
	src.nominate(src.add(t, roundContract("half even"), halfEvenBody))
	return src, up
}

// twinsAmbiguous: requester vectors without a .5 value pass both twins, and the cross-check finds the difference.
func twinsAmbiguous(t *testing.T, r verify.Runner) {
	t.Helper()
	src, _ := twinSource(t)
	o := lookup(t, engine(src, r), request(t, roundContract("half up"), `[{"input":[1.2],"expect":{"output":[1]}},{"input":[2.7],"expect":{"output":[3]}},{"input":[-3.2],"expect":{"output":[-3]}}]`))
	wantResult(t, o, "miss", "ambiguous")
	if g0, g1 := vg(t, o, 0), vg(t, o, 1); g0.Status != "pass" || g1.Status != "pass" {
		t.Fatalf("vector gates %+v %+v", g0, g1)
	}
	if cc := o.Trail.CrossCheck; cc == nil || cc.Status != "disagree" || cc.FirstDisagreement == nil {
		t.Fatalf("cross-check %+v", cc)
	}
}

// twinsDistinguished: a 2.5 vector fails half even, so only the requested half-up twin is a hit.
func twinsDistinguished(t *testing.T, r verify.Runner) {
	t.Helper()
	src, up := twinSource(t)
	o := lookup(t, engine(src, r), request(t, roundContract("half up"), `[{"input":[1.2],"expect":{"output":[1]}},{"input":[2.5],"expect":{"output":[3]}}]`))
	wantResult(t, o, "hit", "")
	if o.Winner.Key != up || vg(t, o, 1).Status != "fail" || deref(vg(t, o, 1).FirstFailed) != 1 || o.Trail.CrossCheck != nil {
		t.Fatalf("winner %v trail %s", o.Winner.Key, trailJSON(o.Trail))
	}
}

func needLocalGo(t *testing.T) {
	t.Helper()
	if testing.Short() {
		t.Skip("short mode")
	}
	if _, skip := seed.LocalGo(); skip != "" {
		t.Skip(skip)
	}
}

func TestLocalTwinsAmbiguous(t *testing.T) {
	needLocalGo(t)
	r := &localrun.Runner{}
	defer r.Close()
	twinsAmbiguous(t, r)
}

func TestLocalTwinsDistinguished(t *testing.T) {
	needLocalGo(t)
	r := &localrun.Runner{}
	defer r.Close()
	twinsDistinguished(t, r)
}

// Lookup refuses a NUL in the contract or in vectors that did not come through PrepareVectors.
func TestLookupRejectsNUL(t *testing.T) {
	c := words("Text.Words")
	req := request(t, c, wordVectors)
	bad := c
	bad.Inputs = []contract.Param{{Name: "te\x00xt", Type: "string"}}
	_, err := engine(failSource{t}, newScript()).Lookup(context.Background(), Request{Contract: bad, Vectors: req.Vectors})
	if !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "NUL") {
		t.Fatalf("contract NUL: err %v, want ErrInvalid naming NUL", err)
	}
	req.Vectors[0].Name = "v\x000"
	_, err = engine(failSource{t}, newScript()).Lookup(context.Background(), req)
	if !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "NUL") {
		t.Fatalf("vector NUL: err %v, want ErrInvalid naming NUL", err)
	}
}

func logLine(object string, in string) contract.Contract {
	return contract.Contract{Verb: "Log", Object: object, Inputs: []contract.Param{{Name: in, Type: "string"}},
		Outputs: []string{"record{}"}, Effects: []string{}, Traits: []string{}, Failures: []string{}}
}

const logVectors = `[{"input":["hello"],"expect":{"output":[{}]}},{"input":[""],"expect":{"output":[{}]}},{"input":["a b"],"expect":{"output":[{ }]}}]`

// emptyRecord returns the empty record: the object {}.
func emptyRecord(_ int, _ []json.RawMessage) plugin.Result { return out(map[string]any{}) }

// A lookup for a contract whose output is record{} hits a stored candidate whose runs return {}, and refuses ones
// that return null, an array or an object with a field: those are not the empty record.
func TestLookupEmptyRecordOutput(t *testing.T) {
	src := newMemSource()
	good := goBody("log good")
	k := src.add(t, logLine("Log.Line", "text"), good)
	r := newScript()
	r.bodies[good] = emptyRecord
	o := lookup(t, engine(src, r), request(t, logLine("Log.Line", "text"), logVectors))
	wantResult(t, o, "hit", "")
	if o.Winner.Key != k || o.Winner.FoundBy != "exact" || o.Trail.Candidates[0].VectorGate.Passed != 3 {
		t.Fatalf("winner %+v trail %s", o.Winner, trailJSON(o.Trail))
	}
	for name, bad := range map[string]behavior{
		"null":     func(int, []json.RawMessage) plugin.Result { return out(nil) },
		"array":    func(int, []json.RawMessage) plugin.Result { return out([]any{}) },
		"a field":  func(int, []json.RawMessage) plugin.Result { return out(map[string]any{"ok": true}) },
		"a string": func(int, []json.RawMessage) plugin.Result { return out("") },
		"nothing":  func(int, []json.RawMessage) plugin.Result { return plugin.Result{Output: []json.RawMessage{}} },
	} {
		src := newMemSource()
		body := goBody("log " + name)
		src.add(t, logLine("Log.Line", "text"), body)
		r := newScript()
		r.bodies[body] = bad
		o := lookup(t, engine(src, r), request(t, logLine("Log.Line", "text"), logVectors))
		wantResult(t, o, "miss", "all_failed")
	}
}

// The stored candidate may name its input differently: the type gate maps it and the run still returns {}.
func TestLookupEmptyRecordMapsInputs(t *testing.T) {
	src := newMemSource()
	body := goBody("log renamed")
	k := src.add(t, logLine("Log.Line", "message"), body)
	r := newScript()
	r.bodies[body] = emptyRecord
	// The input name is not part of the intent key, so this is the same function and an exact hit.
	o := lookup(t, engine(src, r), request(t, logLine("Log.Line", "text"), logVectors))
	wantResult(t, o, "hit", "")
	if o.Winner.Key != k {
		t.Fatalf("winner %+v", o.Winner)
	}
}
