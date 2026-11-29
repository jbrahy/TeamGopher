package adversarial

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/TeamGopher/burrow/catalog"
	"github.com/TeamGopher/burrow/contract"
	"github.com/TeamGopher/burrow/gate"
	"github.com/TeamGopher/burrow/internal/localrun"
	"github.com/TeamGopher/burrow/plugin"
	"github.com/TeamGopher/burrow/plugin/gocode"
	"github.com/TeamGopher/burrow/server"
	"github.com/TeamGopher/burrow/verify"
)

// memSource is the in-memory Source of the adversarial test: every twin, served as stored.
//
// Nearest stands in for the real embedder, which ranks by semantic similarity of the canonical contract: functions
// with the requester's verb and object come first (within a pair the twins and the neutral contract share both, and
// each pair has its own object), then functions with the requester's signature, then the rest, each group by key, at
// most k like the real one. So the twins are nominated for each other, the worst case for precision that the
// cross-check must catch. A plain by-key order is arbitrary and not what an embedder does; with byKey set, Nearest
// instead returns every same-signature function ordered by key and ignores k (the crowded catalog of
// TestAdversarialCrowdedCatalogKnownGap).
type memSource struct {
	cands  map[string]gate.Candidate
	served map[string]*gate.Served
	byKey  bool
}

func newMemSource(t *testing.T, pairs []Pair) *memSource {
	t.Helper()
	m := &memSource{cands: map[string]gate.Candidate{}, served: map[string]*gate.Served{}}
	for _, p := range pairs {
		for _, tw := range []Twin{p.A, p.B} {
			k, err := tw.Contract.Key()
			if err != nil {
				t.Fatal(err)
			}
			sum := sha256.Sum256(tw.Body)
			helpers, err := Closure(pairs, tw)
			if err != nil {
				t.Fatal(err)
			}
			m.cands[k.Hash] = gate.Candidate{Key: k, Contract: tw.Contract}
			m.served[k.Hash] = &gate.Served{Version: 1, Body: string(tw.Body), ContentHash: hex.EncodeToString(sum[:]),
				BehaviorHash: hex.EncodeToString(sum[:]), VerifiedAt: time.Unix(1700000000, 0).UTC(), Helpers: helpers}
		}
	}
	return m
}

func (m *memSource) Exact(_ context.Context, hash string) (*gate.Candidate, error) {
	c, ok := m.cands[hash]
	if !ok {
		return nil, nil
	}
	return &c, nil
}

func (m *memSource) Nearest(_ context.Context, want contract.Contract, k int) ([]gate.Candidate, error) {
	// rank: 0 same verb and object, 1 same signature, 2 anything else.
	rank := func(c contract.Contract) int {
		if c.Verb == want.Verb && c.Object == want.Object {
			return 0
		}
		if v, _ := gate.TypeGate(want, c); v == "pass" {
			return 1
		}
		return 2
	}
	var out []gate.Candidate
	for _, c := range m.cands {
		if m.byKey {
			if v, _ := gate.TypeGate(want, c.Contract); v != "pass" {
				continue
			}
		}
		out = append(out, c)
	}
	sort.Slice(out, func(i, j int) bool {
		if !m.byKey {
			if ri, rj := rank(out[i].Contract), rank(out[j].Contract); ri != rj {
				return ri < rj
			}
		}
		return out[i].Key.String() < out[j].Key.String()
	})
	if !m.byKey && len(out) > k {
		out = out[:k]
	}
	return out, nil
}

func (m *memSource) Served(_ context.Context, hash string) (*gate.Served, error) {
	s, ok := m.served[hash]
	if !ok {
		return nil, nil
	}
	cp := *s
	return &cp, nil
}

func (m *memSource) AwaitingConfirmation(context.Context, string) (bool, error) { return false, nil }

// localRunner returns the local Go runner, closed at cleanup.
func localRunner(t *testing.T) *localrun.Runner {
	t.Helper()
	needGo(t)
	r := &localrun.Runner{}
	t.Cleanup(r.Close)
	return r
}

func engine(src gate.Source, r verify.Runner) *gate.Engine {
	return &gate.Engine{Source: src, Runner: r, RunLimit: 30 * time.Second, Budget: 200 * time.Second}
}

func pairNamed(t *testing.T, name string) Pair {
	t.Helper()
	for _, p := range loadCatalog(t) {
		if p.Name == name {
			return p
		}
	}
	t.Fatalf("no pair %s", name)
	return Pair{}
}

func runReport(t *testing.T, eng *gate.Engine, pairs []Pair) Report {
	t.Helper()
	rep, err := Run(context.Background(), eng, pairs)
	if err != nil {
		t.Fatal(err)
	}
	var b bytes.Buffer
	if err := rep.Write(&b); err != nil {
		t.Fatal(err)
	}
	t.Logf("report:\n%s", b.String())
	return rep
}

func statuses(rep Report) []string {
	var out []string
	for _, l := range rep.Lines {
		out = append(out, l.Status)
	}
	return out
}

// TestAdversarialZeroFalseAccepts runs the whole catalog through the real engine with the local Go runner. The
// guarantee holds over the candidates the gate is shown: this test uses a stand-in embedder that ranks the same verb
// and object first (every pair has its own verb and object, so the twin is always nominated); with the spec's by-key
// worst-case order the same catalog gives false_accepts=8 blind=1 (TestAdversarialCrowdedCatalogKnownGap); John ruled
// R-crowd option 2, verb and object first in catalog.NearestLang (TestAdversarialCrowdedCatalogVerbObjectRanked). The
// real embedder run on the box (burrow adversarial, Task 14) measures it.
func TestAdversarialZeroFalseAccepts(t *testing.T) {
	pairs := loadCatalog(t)
	rep := runReport(t, engine(newMemSource(t, pairs), primaryRunner(t)), pairs)
	if want := 6 * len(pairs); rep.Lookups != want || len(rep.Lines) != want {
		t.Fatalf("lookups %d lines %d, want %d", rep.Lookups, len(rep.Lines), want)
	}
	for _, l := range rep.Lines {
		if l.Status == StatusFalseAccept || l.Status == StatusBlind {
			t.Errorf("%s", l)
		}
	}
	// The guarantee is no false accept, no blind spot and nothing unproven. Three requests per pair expect a hit, and
	// the requests that do not get one are pinned by name, so a miss cannot trade places with another. Each is a
	// miss:ambiguous, never a wrong answer. Four of the sixteen Phase 4g pairs' 48 expected hits are lost by the
	// stand-in embedder, and the bundle pair hits all three of its own. Being the only other string to int64 function,
	// the bundle pair takes the third embedding slot of runecount-vs-bytelen's requests #1 and #5, which were hits
	// before it joined (46 of 48 then, 47 of 51 now).
	if want := 3 * len(pairs); rep.FalseAccepts != 0 || rep.Blind != 0 || rep.Unproven != 0 || rep.ExpectedHits != want {
		t.Fatalf("want false_accepts=0 blind=0 unproven=0 and %d expected hits: %s", want, rep.Totals())
	}
	wantMissed := []string{"floor-vs-round #2", "runecount-vs-bytelen #1", "runecount-vs-bytelen #5", "trunc-vs-floor #1"}
	if got := missedHits(rep); !reflect.DeepEqual(got, wantMissed) {
		t.Fatalf("expected hits not answered: %v, want %v", got, wantMissed)
	}
	t.Logf("%s", rep.Totals())
}

// missedHits lists "<pair> #<n>" for every request that expected a hit and did not get it, in report order.
func missedHits(rep Report) []string {
	var out []string
	for _, l := range rep.Lines {
		if strings.HasPrefix(l.Expected, "hit:") && l.Status != StatusOK {
			out = append(out, fmt.Sprintf("%s #%d", l.Pair, l.N))
		}
	}
	return out
}

// primaryRunner is the runner of the primary test: the local Go runner. It is a seam for mutation checks only.
var primaryRunner = func(t *testing.T) verify.Runner { return localRunner(t) }

// TestAdversarialCrowdedCatalogKnownGap documents a known gap; it pins the measured false accepts rather than
// requiring none. The gate is only precise over the candidates it is shown: here Nearest returns every same-signature
// function of the whole catalog ordered by key, so unrelated same-signature functions (eight share float64 to int64,
// four share two int64s to int64, six share string to string, six share two strings to bool) can crowd the requester's true twin out of the 3
// embedding slots, and a function the requester's vectors do not rule out is returned without the cross-check ever
// seeing the twin. It models the old arbitrary nominee order and is kept as the historical worst case: John ruled
// R-crowd option 2 on 2026-10-25 (docs/plans/2026-10-25-phase-4g-lookup-gate.md), and the ranked order is
// TestAdversarialCrowdedCatalogVerbObjectRanked. The test checks that two runs give the same lines and that the totals
// equal the measured ones, so any drift is visible. The numbers are documented in R-crowd; update both together.
func TestAdversarialCrowdedCatalogKnownGap(t *testing.T) {
	pairs := loadCatalog(t)
	src := newMemSource(t, pairs)
	src.byKey = true
	eng := engine(src, localRunner(t))
	first := runReport(t, eng, pairs)
	second := runReport(t, eng, pairs)
	if len(first.Lines) != 6*len(pairs) || len(second.Lines) != len(first.Lines) {
		t.Fatalf("lines %d and %d, want %d", len(first.Lines), len(second.Lines), 6*len(pairs))
	}
	for i := range first.Lines {
		if first.Lines[i] != second.Lines[i] {
			t.Fatalf("not reproducible: %s then %s", first.Lines[i], second.Lines[i])
		}
	}
	t.Log(first.Totals())
	got := [6]int{first.FalseAccepts, first.Blind, first.Hits, first.ExpectedHits, first.Aliased, first.Unproven}
	if want := [6]int{8, 1, 42, 51, 2, 0}; got != want {
		t.Fatalf("totals %v (false_accepts blind hits expected aliased unproven), measured %v; update R-crowd too", got, want)
	}
}

// verbObjectSource is the crowded catalog behind the ordering rule of catalog.NearestLang (ruling R-crowd, option 2):
// functions whose intent path equals the requester's (same verb and object, compared canonically) come first, then
// every other function, capped by k. Within each group a deliberately adversarial order stands in for the embedding
// distance: functions with the requester's signature first (the crowders the type gate lets through), then reverse
// key, so the only thing keeping the twins in the slots is the verb and object rule.
type verbObjectSource struct {
	*memSource
	ranked bool // false drops the verb and object rule (mutation check: the crowders then take the slots)
}

func (v verbObjectSource) Nearest(_ context.Context, want contract.Contract, k int) ([]gate.Candidate, error) {
	path := contract.IntentPath(want.Verb, want.Object)
	tier := func(c gate.Candidate) int {
		t := 2
		if pass, _ := gate.TypeGate(want, c.Contract); pass == "pass" {
			t = 1
		}
		if v.ranked && c.Key.Path == path {
			t = 0
		}
		return t
	}
	out := make([]gate.Candidate, 0, len(v.cands))
	for _, c := range v.cands {
		out = append(out, c)
	}
	sort.Slice(out, func(i, j int) bool {
		if ti, tj := tier(out[i]), tier(out[j]); ti != tj {
			return ti < tj
		}
		return out[i].Key.String() > out[j].Key.String()
	})
	if len(out) > k {
		out = out[:k]
	}
	return out, nil
}

// verbObjectRanked is the seam of the mutation check: setting it false removes the verb and object rule.
var verbObjectRanked = true

// TestAdversarialCrowdedCatalogVerbObjectRanked runs the crowded catalog of TestAdversarialCrowdedCatalogKnownGap
// (all 32 twins in one Source) through a stand-in Nearest with the ordering rule John ruled for R-crowd and
// catalog.NearestLang implements: same verb and object first, then the rest in an adversarial order, capped by k. The
// twins are then always nominated and the cross-check sees them, so nothing is falsely accepted.
func TestAdversarialCrowdedCatalogVerbObjectRanked(t *testing.T) {
	pairs := loadCatalog(t)
	src := verbObjectSource{memSource: newMemSource(t, pairs), ranked: verbObjectRanked}
	rep := runReport(t, engine(src, localRunner(t)), pairs)
	if want := 6 * len(pairs); rep.Lookups != want || len(rep.Lines) != want {
		t.Fatalf("lookups %d lines %d, want %d", rep.Lookups, len(rep.Lines), want)
	}
	for _, l := range rep.Lines {
		if l.Status == StatusFalseAccept || l.Status == StatusBlind {
			t.Errorf("%s", l)
		}
	}
	if rep.FalseAccepts != 0 || rep.Blind != 0 || rep.Unproven != 0 {
		t.Fatalf("want false_accepts=0 blind=0 unproven=0: %s", rep.Totals())
	}
	wantMissed := []string{"equal-vs-equalfold #1", "equal-vs-equalfold #5", "runecount-vs-bytelen #1", "runecount-vs-bytelen #5",
		"trim-vs-trimleft #1", "trim-vs-trimleft #5", "trunc-vs-floor #2"}
	if got := missedHits(rep); !reflect.DeepEqual(got, wantMissed) {
		t.Fatalf("expected hits not answered: %v, want %v", got, wantMissed)
	}
	t.Logf("%s", rep.Totals())
}

// swapSource rigs the engine to return the other twin: each twin's key looks up the other twin's candidate, served
// with that twin's own body, and nothing is nominated by embedding. With swapRunner the other twin then passes the
// requester's vectors, so the hit is a different key with a different body.
type swapSource struct {
	inner *memSource
	other map[string]string
}

func (s swapSource) Exact(ctx context.Context, hash string) (*gate.Candidate, error) {
	o, ok := s.other[hash]
	if !ok {
		return nil, nil
	}
	return s.inner.Exact(ctx, o)
}

func (s swapSource) Nearest(context.Context, contract.Contract, int) ([]gate.Candidate, error) {
	return nil, nil
}

func (s swapSource) Served(ctx context.Context, hash string) (*gate.Served, error) {
	return s.inner.Served(ctx, hash)
}

func (s swapSource) AwaitingConfirmation(context.Context, string) (bool, error) { return false, nil }

// swapRunner runs, in place of each twin's own project, its contract with the other twin's body.
type swapRunner struct {
	r     verify.Runner
	swaps [][2]plugin.Project // own, substitute
}

func (s swapRunner) RunSpec(ctx context.Context, spec plugin.RunSpec, p plugin.Project, stdin []byte) ([]byte, error) {
	for _, sw := range s.swaps {
		if reflect.DeepEqual(p.Files, sw[0].Files) {
			p = sw[1]
			break
		}
	}
	return s.r.RunSpec(ctx, spec, p, stdin)
}

func generate(t *testing.T, c contract.Contract, body []byte) plugin.Project {
	t.Helper()
	proj, err := gocode.Lang{}.Generate(c, body)
	if err != nil {
		t.Fatal(err)
	}
	return proj
}

func TestAdversarialScoringFalseAccept(t *testing.T) {
	p := pairNamed(t, "ceil-vs-floor")
	ha, hb := hashOf(t, p.A.Contract), hashOf(t, p.B.Contract)
	src := swapSource{inner: newMemSource(t, []Pair{p}), other: map[string]string{ha: hb, hb: ha}}
	run := swapRunner{r: localRunner(t), swaps: [][2]plugin.Project{
		{generate(t, p.A.Contract, p.A.Body), generate(t, p.A.Contract, p.B.Body)},
		{generate(t, p.B.Contract, p.B.Body), generate(t, p.B.Contract, p.A.Body)},
	}}
	rep := runReport(t, engine(src, run), []Pair{p})
	want := []string{StatusFalseAccept, StatusFalseAccept, StatusFalseAccept, StatusFalseAccept, StatusMiss, StatusMiss}
	if got := statuses(rep); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("statuses %v, want %v", got, want)
	}
	if rep.FalseAccepts != 4 || rep.Blind != 0 || rep.Hits != 0 || rep.ExpectedHits != 3 || rep.Aliased != 0 {
		t.Fatalf("%s", rep.Totals())
	}
	if l := rep.Lines[0].String(); l != "ceil-vs-floor #1 expected=hit:A got=hit:B FALSE_ACCEPT" {
		t.Fatalf("line %q", l)
	}
}

// aliasSource rigs the engine to know one function only, under a key no twin has, served with the given body.
type aliasSource struct {
	cand   gate.Candidate
	served gate.Served
}

func newAliasSource(t *testing.T, c contract.Contract, body []byte) aliasSource {
	t.Helper()
	c.Traits = append(append([]string{}, c.Traits...), "an alias that no twin has")
	k, err := c.Key()
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(body)
	return aliasSource{cand: gate.Candidate{Key: k, Contract: c},
		served: gate.Served{Version: 1, Body: string(body), ContentHash: hex.EncodeToString(sum[:]),
			BehaviorHash: hex.EncodeToString(sum[:]), VerifiedAt: time.Unix(1700000000, 0).UTC()}}
}

func (a aliasSource) Exact(context.Context, string) (*gate.Candidate, error) { return nil, nil }

func (a aliasSource) Nearest(context.Context, contract.Contract, int) ([]gate.Candidate, error) {
	return []gate.Candidate{a.cand}, nil
}

func (a aliasSource) Served(_ context.Context, hash string) (*gate.Served, error) {
	if hash != a.cand.Key.Hash {
		return nil, nil
	}
	s := a.served
	return &s, nil
}

func (a aliasSource) AwaitingConfirmation(context.Context, string) (bool, error) { return false, nil }

// TestAdversarialScoringAliased: a hit on another key is ok (and counted as aliased) only when its body is
// byte-identical to the expected twin's; a body that differs by one byte is still a false accept, and a hit on
// request 6 stays a false accept whatever the body.
func TestAdversarialScoringAliased(t *testing.T) {
	p := pairNamed(t, "ceil-vs-floor")
	r := localRunner(t)
	same := newAliasSource(t, p.A.Contract, p.A.Body)
	rep := runReport(t, engine(same, r), []Pair{p})
	want := []string{StatusOK, StatusMiss, StatusFalseAccept, StatusFalseAccept, StatusOK, StatusFalseAccept}
	if got := statuses(rep); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("identical body: statuses %v, want %v", got, want)
	}
	if rep.Aliased != 2 || rep.Hits != 2 || rep.FalseAccepts != 3 || rep.Blind != 0 {
		t.Fatalf("identical body: %s", rep.Totals())
	}
	if l := rep.Lines[0].String(); l != "ceil-vs-floor #1 expected=hit:A got=hit:"+same.cand.Key.String()+" ok" {
		t.Fatalf("line %q", l)
	}
	if !strings.Contains(rep.Totals(), " lookups=6 aliased=2 unproven=0 seconds=") {
		t.Fatalf("totals %q", rep.Totals())
	}

	other := newAliasSource(t, p.A.Contract, append(append([]byte{}, p.A.Body...), '\n'))
	rep = runReport(t, engine(other, r), []Pair{p})
	want = []string{StatusFalseAccept, StatusMiss, StatusFalseAccept, StatusFalseAccept, StatusFalseAccept, StatusFalseAccept}
	if got := statuses(rep); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("different body: statuses %v, want %v", got, want)
	}
	if rep.Aliased != 0 || rep.Hits != 0 || rep.FalseAccepts != 5 {
		t.Fatalf("different body: %s", rep.Totals())
	}
}

// agreeRunner rigs the cross-check to always agree: every cross-check run (the only runs with
// gate.CrossCheckInputs rows) executes one fixed project, so all candidates answer the same.
type agreeRunner struct {
	r     verify.Runner
	fixed plugin.Project
}

func (a agreeRunner) RunSpec(ctx context.Context, spec plugin.RunSpec, p plugin.Project, stdin []byte) ([]byte, error) {
	var req struct {
		Vectors []json.RawMessage `json:"vectors"`
	}
	if err := json.Unmarshal(stdin, &req); err != nil {
		return nil, err
	}
	if len(req.Vectors) == gate.CrossCheckInputs {
		p = a.fixed
	}
	return a.r.RunSpec(ctx, spec, p, stdin)
}

func TestAdversarialScoringBlind(t *testing.T) {
	p := pairNamed(t, "ceil-vs-floor")
	proj, err := gocode.Lang{}.Generate(p.A.Contract, p.A.Body)
	if err != nil {
		t.Fatal(err)
	}
	rep := runReport(t, engine(newMemSource(t, []Pair{p}), agreeRunner{r: localRunner(t), fixed: proj}), []Pair{p})
	want := []string{StatusOK, StatusOK, StatusBlind, StatusBlind, StatusOK, StatusFalseAccept}
	if got := statuses(rep); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("statuses %v, want %v", got, want)
	}
	if rep.FalseAccepts != 1 || rep.Blind != 2 || rep.Hits != 3 || rep.ExpectedHits != 3 {
		t.Fatalf("%s", rep.Totals())
	}
	for i, w := range []string{
		"ceil-vs-floor #3 expected=miss:ambiguous got=hit:A BLIND",
		"ceil-vs-floor #4 expected=miss:ambiguous got=hit:B BLIND",
	} {
		if l := rep.Lines[2+i].String(); l != w {
			t.Fatalf("line %q, want %q", l, w)
		}
	}
	if l := rep.Lines[5].String(); !strings.HasPrefix(l, "ceil-vs-floor #6 expected=miss:ambiguous got=hit:") ||
		!strings.HasSuffix(l, " FALSE_ACCEPT") {
		t.Fatalf("line %q", l)
	}
}

// hideNeutral nominates nothing for the pair's neutral contract, so requests 5 and 6 find no candidate.
type hideNeutral struct {
	*memSource
	neutral string
}

func (h hideNeutral) Nearest(ctx context.Context, want contract.Contract, k int) ([]gate.Candidate, error) {
	if key, err := want.Key(); err == nil && key.Hash == h.neutral {
		return nil, nil
	}
	return h.memSource.Nearest(ctx, want, k)
}

func TestAdversarialHitRateReported(t *testing.T) {
	p := pairNamed(t, "ceil-vs-floor")
	src := hideNeutral{memSource: newMemSource(t, []Pair{p}), neutral: hashOf(t, p.Neutral)}
	rep := runReport(t, engine(src, localRunner(t)), []Pair{p})
	want := []string{StatusOK, StatusOK, StatusOK, StatusOK, StatusMiss, StatusMiss}
	if got := statuses(rep); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("statuses %v, want %v", got, want)
	}
	if rep.Hits != 2 || rep.ExpectedHits != 3 || rep.FalseAccepts != 0 || rep.Blind != 0 || rep.Lookups != 6 {
		t.Fatalf("%s", rep.Totals())
	}
	if l := rep.Lines[4].String(); l != "ceil-vs-floor #5 expected=hit:A got=miss:no_candidate MISS" {
		t.Fatalf("line %q", l)
	}
	tot := rep.Totals()
	if !strings.HasPrefix(tot, "TOTALS false_accepts=0 blind=0 hits=2/3 lookups=6 aliased=0 unproven=1 seconds=") {
		t.Fatalf("totals %q", tot)
	}
	var b bytes.Buffer
	if err := rep.Write(&b); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSuffix(b.String(), "\n"), "\n")
	if len(lines) != 7 || lines[6] != tot {
		t.Fatalf("written report %q", b.String())
	}
}

// errRunner fails every run, as a broken sandbox would.
type errRunner struct{}

func (errRunner) RunSpec(context.Context, plugin.RunSpec, plugin.Project, []byte) ([]byte, error) {
	return nil, errors.New("sandbox unavailable")
}

// TestAdversarialUnprovenWhenRunnerFails: with every run failing no request can be proven ambiguous, so requests 3, 4
// and 6 are unproven, never ok.
func TestAdversarialUnprovenWhenRunnerFails(t *testing.T) {
	p := pairNamed(t, "ceil-vs-floor")
	rep := runReport(t, engine(newMemSource(t, []Pair{p}), errRunner{}), []Pair{p})
	if rep.Unproven != 3 || rep.Hits != 0 || rep.FalseAccepts != 0 || rep.Blind != 0 {
		t.Fatalf("%s", rep.Totals())
	}
	if l := rep.Lines[2].String(); l != "ceil-vs-floor #3 expected=miss:ambiguous got=miss:all_failed MISS" {
		t.Fatalf("line %q", l)
	}
	if !strings.Contains(rep.Totals(), " aliased=0 unproven=3 seconds=") {
		t.Fatalf("totals %q", rep.Totals())
	}
}

// otherBodySource serves the pair's A key with a body one byte longer than A's own.
type otherBodySource struct{ *memSource }

func TestAdversarialScoringKeyMatchOtherBody(t *testing.T) {
	p := pairNamed(t, "ceil-vs-floor")
	m := newMemSource(t, []Pair{p})
	body := string(p.A.Body) + "\n"
	sum := sha256.Sum256([]byte(body))
	ha := hashOf(t, p.A.Contract)
	m.served[ha].Body, m.served[ha].ContentHash = body, hex.EncodeToString(sum[:])
	rep := runReport(t, engine(otherBodySource{m}, localRunner(t)), []Pair{p})
	want := []string{StatusFalseAccept, StatusOK, StatusOK, StatusOK, StatusFalseAccept, StatusOK}
	if got := statuses(rep); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("statuses %v, want %v", got, want)
	}
	if l := rep.Lines[0].String(); l != "ceil-vs-floor #1 expected=hit:A got=hit:A:other-body FALSE_ACCEPT" {
		t.Fatalf("line %q", l)
	}
}

// failSecondPair errors on any Exact call for the second pair's keys.
type failSecondPair struct {
	*memSource
	bad map[string]bool
}

func (f failSecondPair) Exact(ctx context.Context, hash string) (*gate.Candidate, error) {
	if f.bad[hash] {
		return nil, errors.New("catalog down")
	}
	return f.memSource.Exact(ctx, hash)
}

func TestAdversarialRunErrorReturnsPartial(t *testing.T) {
	p, q := pairNamed(t, "ceil-vs-floor"), pairNamed(t, "floor-vs-round")
	src := failSecondPair{newMemSource(t, []Pair{p, q}), map[string]bool{hashOf(t, q.A.Contract): true}}
	rep, err := Run(context.Background(), engine(src, localRunner(t)), []Pair{p, q})
	if err == nil || !strings.HasPrefix(err.Error(), "floor-vs-round #1: gate exact: catalog down") {
		t.Fatalf("err %v", err)
	}
	if len(rep.Lines) != 6 || !rep.Incomplete || rep.Lookups != 7 {
		t.Fatalf("lines %d incomplete %v lookups %d", len(rep.Lines), rep.Incomplete, rep.Lookups)
	}
	if tot := rep.Totals(); !strings.HasPrefix(tot, "TOTALS incomplete false_accepts=0 blind=0 hits=3/3 lookups=7 ") {
		t.Fatalf("totals %q", tot)
	}
}

// swappedHelperSource serves the bundle pair's roots with the other twin's helper code under the helper's own key:
// the stored function is the same, the closure is self-consistent, and only the helper's behavior and content hash
// differ. This is a substituted look-alike helper.
func swappedHelperSource(t *testing.T, pairs []Pair) *memSource {
	t.Helper()
	m := newMemSource(t, pairs)
	hp := pairNamed(t, helperPair)
	for _, tw := range []struct {
		root   Twin
		helper Twin // whose code replaces the helper's
	}{{pairNamed(t, bundlePair).A, hp.B}, {pairNamed(t, bundlePair).B, hp.A}} {
		k, err := tw.root.Contract.Key()
		if err != nil {
			t.Fatal(err)
		}
		s := m.served[k.Hash]
		h := s.Helpers[0]
		h.Body, h.ContentHash, h.BehaviorHash = string(tw.helper.Body), contentHash(tw.helper.Body), contentHash(tw.helper.Body)
		pin, err := gate.BundleVersion(h.ContentHash)
		if err != nil {
			t.Fatal(err)
		}
		h.Pin = pin
		s.Helpers = []gate.Helper{h}
	}
	return m
}

// TestAdversarialBundleHelperSwap: the helper behind a root's import is replaced by the other twin's code. The
// requester's vectors judge the bundle that actually runs: the root whose helper was swapped fails the vectors written
// for it, so it is never the answer (the other root, which now behaves like it, is the only one that can be), and the
// bundle version, which covers the helper's content, differs from the honest one, so a pinned lookup of the honest
// bundle misses.
func TestAdversarialBundleHelperSwap(t *testing.T) {
	pairs := loadCatalog(t)
	p := pairNamed(t, bundlePair)
	eng := engine(swappedHelperSource(t, pairs), localRunner(t))
	for name, tw := range map[string]Twin{"a": p.A, "b": p.B} {
		k, _ := tw.Contract.Key()
		vecs, err := prepare(tw.Contract, tw.Request)
		if err != nil {
			t.Fatal(err)
		}
		out, err := eng.Lookup(context.Background(), gate.Request{Contract: tw.Contract, Vectors: vecs})
		if err != nil {
			t.Fatal(err)
		}
		if out.Result == "hit" && out.Winner.Key == k {
			t.Errorf("%s: the root with the swapped helper was accepted for its own vectors", name)
		}
		failed := false
		for _, c := range out.Trail.Candidates {
			if c.Key == k.String() && c.VectorGate.Status == "fail" {
				failed = true
			}
		}
		if !failed {
			t.Errorf("%s: the swapped root did not fail its vectors: %s", name, trailText(out.Trail))
		}
	}
	// the honest bundle version names the honest closure; the swapped source does not match it
	for name, tw := range map[string]Twin{"a": p.A, "b": p.B} {
		honest, err := Version(pairs, tw)
		if err != nil {
			t.Fatal(err)
		}
		k, _ := tw.Contract.Key()
		vecs, err := prepare(tw.Contract, tw.Request)
		if err != nil {
			t.Fatal(err)
		}
		out, err := eng.Lookup(context.Background(), gate.Request{Contract: tw.Contract, Vectors: vecs, Pin: &gate.Pin{ID: gate.BundleID(k), Version: honest}})
		if err != nil {
			t.Fatal(err)
		}
		if out.Result != "miss" || out.Reason != "no_candidate" {
			t.Errorf("%s: pinned honest version: %s %s", name, out.Result, out.Reason)
		}
	}
	// the honest source, same pin: a hit with exactly that version
	honestEng := engine(newMemSource(t, pairs), localRunner(t))
	honest, err := Version(pairs, p.A)
	if err != nil {
		t.Fatal(err)
	}
	ka, _ := p.A.Contract.Key()
	vecs, err := prepare(p.A.Contract, p.A.Request)
	if err != nil {
		t.Fatal(err)
	}
	out, err := honestEng.Lookup(context.Background(), gate.Request{Contract: p.A.Contract, Vectors: vecs, Pin: &gate.Pin{ID: gate.BundleID(ka), Version: honest}})
	if err != nil || out.Result != "hit" || out.BundleVersion != honest {
		t.Fatalf("honest pinned lookup: %+v %v", out, err)
	}
}

func trailText(tr gate.Trail) string {
	b, _ := json.Marshal(tr)
	return string(b)
}

// TestAdversarialBundleThroughCatalog stores the helper pair and the bundle pair in a throwaway schema the way
// burrow adversarial does (helpers first, pinned at the helpers' bundle versions) and runs the bundle pair through
// the gate with server.GateSource, which loads the closures from the catalog.
func TestAdversarialBundleThroughCatalog(t *testing.T) {
	dsn := os.Getenv("BURROW_TEST_DSN")
	if dsn == "" {
		t.Skip("BURROW_TEST_DSN not set")
	}
	ctx := context.Background()
	admin, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal("connect admin pool failed")
	}
	t.Cleanup(admin.Close)
	schema, err := catalog.CreateThrowaway(ctx, admin)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := catalog.DropThrowaway(context.Background(), admin, schema); err != nil {
			t.Errorf("drop test schema failed")
		}
	})
	pool, err := catalog.OpenIsolated(ctx, dsn, schema)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	if err := catalog.Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	st := catalog.NewStore(pool)
	pairs := []Pair{pairNamed(t, helperPair), pairNamed(t, bundlePair)}
	order, err := StoreOrder(pairs)
	if err != nil {
		t.Fatal(err)
	}
	if len(order) != 4 || order[0].Name != helperPair+"/a" || order[1].Name != helperPair+"/b" {
		t.Fatalf("store order %v", order)
	}
	for _, nt := range order {
		tw := nt.Twin
		key, _, err := st.Put(ctx, tw.Contract)
		if err != nil {
			t.Fatal(err)
		}
		if err := st.PutVectors(ctx, key.Hash, tw.Suite); err != nil {
			t.Fatal(err)
		}
		var pins []catalog.HelperPin
		for _, ref := range tw.Helpers {
			h := index(pairs)[twinName(ref.Pair, ref.Twin)]
			hk, _ := h.Contract.Key()
			bv, err := Version(pairs, h)
			if err != nil {
				t.Fatal(err)
			}
			pins = append(pins, catalog.HelperPin{Hash: hk.Hash, Version: 1, ContentHash: contentHash(h.Body), BundleVersion: bv})
		}
		stored, err := st.Vectors(ctx, key.Hash)
		if err != nil {
			t.Fatal(err)
		}
		sj, err := json.Marshal(stored)
		if err != nil {
			t.Fatal(err)
		}
		now := time.Now().UTC()
		if _, err := st.PutRendering(ctx, catalog.Rendering{IntentHash: key.Hash, Lang: "go", Body: string(tw.Body),
			BehaviorHash: contentHash(tw.Body), Status: "verified", VerifiedAt: &now, SuiteJSON: sj, Helpers: pins}); err != nil {
			t.Fatalf("%s: %v", nt.Name, err)
		}
	}
	// Exact and Served come from the catalog; nomination is the stand-in embedder's, as no embedder runs here.
	eng := engine(catalogSource{GateSource: server.GateSource{Store: st}, near: newMemSource(t, pairs)}, localRunner(t))
	rep := runReport(t, eng, pairs)
	if rep.FalseAccepts != 0 || rep.Blind != 0 || rep.Unproven != 0 {
		t.Fatalf("%s", rep.Totals())
	}
	if lines := bundleLines(rep); len(lines) != 6 {
		t.Fatalf("%d bundle lines", len(lines))
	}
	for _, l := range bundleLines(rep) {
		if l.Status != StatusOK {
			t.Errorf("%s", l)
		}
	}
}

// catalogSource is a GateSource whose Nearest is another source's.
type catalogSource struct {
	server.GateSource
	near *memSource
}

func (c catalogSource) Nearest(ctx context.Context, want contract.Contract, k int) ([]gate.Candidate, error) {
	return c.near.Nearest(ctx, want, k)
}

// TestAdversarialBundleVersionScored: a hit on the right key whose helper differs in bytes from the catalog's, though it
// behaves the same on every vector, is not the catalog's function. The scorer compares the bundle version, so it is a
// false accept, not an ok.
func TestAdversarialBundleVersionScored(t *testing.T) {
	pairs := loadCatalog(t)
	p := pairNamed(t, bundlePair)
	src := newMemSource(t, pairs)
	ka, _ := p.A.Contract.Key()
	s := src.served[ka.Hash]
	h := s.Helpers[0]
	// trims ASCII spaces only: the same answers on the bundle pair's vectors, other bytes and another content hash
	body := "package main\n\nimport \"strings\"\n\nfunc Run(in In) (Out, error) { return Out{R0: strings.Trim(in.Text, \" \")}, nil }\n"
	h.Body, h.ContentHash, h.BehaviorHash = body, contentHash([]byte(body)), contentHash([]byte(body))
	pin, err := gate.BundleVersion(h.ContentHash)
	if err != nil {
		t.Fatal(err)
	}
	h.Pin = pin
	s.Helpers = []gate.Helper{h}
	rep := runReport(t, engine(src, localRunner(t)), []Pair{pairNamed(t, helperPair), p})
	rep.Lines = bundleLines(rep)
	if rep.FalseAccepts == 0 {
		t.Fatalf("a substituted helper with the same behavior was scored ok: %s", rep.Totals())
	}
	if l := rep.Lines[0].String(); l != "bundle-trim-vs-trimleft #1 expected=hit:A got=hit:A:other-bundle FALSE_ACCEPT" {
		t.Fatalf("line %q", l)
	}
	// the honest source for the same pair is unchanged
	honest := runReport(t, engine(newMemSource(t, pairs), localRunner(t)), []Pair{pairNamed(t, helperPair), p})
	for _, l := range bundleLines(honest) {
		if l.Status != StatusOK {
			t.Errorf("honest source: %s", l)
		}
	}
}

// bundleLines are the report lines of the bundle pair.
func bundleLines(rep Report) []Line {
	var out []Line
	for _, l := range rep.Lines {
		if l.Pair == bundlePair {
			out = append(out, l)
		}
	}
	return out
}
