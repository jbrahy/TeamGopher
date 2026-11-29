package gate

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/TeamGopher/burrow/contract"
	"github.com/TeamGopher/burrow/plugin"
	"github.com/TeamGopher/burrow/plugin/gocode"
	"github.com/TeamGopher/burrow/sandbox"
	"github.com/TeamGopher/burrow/vector"
	"github.com/TeamGopher/burrow/verify"
)

// ErrNoEmbedder is returned by Source.Nearest when no embedder is configured.
var ErrNoEmbedder = errors.New("no embedder configured")

// ErrCorruptRendering is wrapped in the error Lookup returns when a served body's sha256 is not its content hash.
var ErrCorruptRendering = errors.New("served rendering body does not match its content hash")

// Candidate is a function the Source nominates.
type Candidate struct {
	Key      contract.IntentKey
	Contract contract.Contract
	FoundBy  string // exact, embedding, pinned
	Rank     int
}

// Served is the served Go rendering of a candidate.
type Served struct {
	Version                         int
	Body, ContentHash, BehaviorHash string
	VerifiedAt                      time.Time
	// Helpers is the whole closure of the root's pinned helpers (empty for a self-contained body), each once. The
	// source returns a Served only when every function of it is served; the engine checks the closure again.
	Helpers []Helper
}

// Source nominates candidates and loads served renderings. Errors are returned, never treated as no candidate.
type Source interface {
	// Exact returns the stored function with this intent hash, or nil when none is stored.
	Exact(ctx context.Context, hash string) (*Candidate, error)
	// Nearest returns up to k served-gated functions near want; ErrNoEmbedder when no embedder is configured.
	Nearest(ctx context.Context, want contract.Contract, k int) ([]Candidate, error)
	// Served returns the served Go rendering, or nil when there is none.
	Served(ctx context.Context, hash string) (*Served, error)
	// AwaitingConfirmation reports whether a Go body waits for its model suite to be confirmed.
	AwaitingConfirmation(ctx context.Context, hash string) (bool, error)
}

// Prefilter may remove an embedding candidate before the vector gate; it never accepts one.
type Prefilter interface {
	Keep(ctx context.Context, want, cand contract.Contract) (bool, error)
}

// Engine runs gate lookups.
type Engine struct {
	Source    Source
	Runner    verify.Runner
	Prefilter Prefilter     // nil: skipped
	RunLimit  time.Duration // per sandbox run; 30 s in the service
	Budget    time.Duration // all sandbox work of one lookup; 200 s in the service
	Now       func() time.Time
}

// Outcome is the gate's answer with its trail (Trail.ID and Trail.RequestID are set by the caller).
// AwaitingConfirmation is true when the exact-key function is not served because its Go body waits for a model
// suite to be confirmed.
type Outcome struct {
	Result, Reason       string // hit or miss; reason empty for a hit
	Winner               *Candidate
	Rendering            *Served
	Mapping              Mapping
	BundleVersion        string
	AwaitingConfirmation bool
	Trail                Trail
}

// entry is one candidate inside a lookup.
type entry struct {
	cand    Candidate
	served  *Served
	mapping Mapping
	version string // the bundle version of the served rendering with its closure
	ready   bool   // reached the vector gate
}

// passed is a candidate that passed every requester vector.
type passed struct {
	cand    Candidate
	served  *Served
	mapping Mapping
	proj    plugin.Project
	version string
}

// Lookup runs the gate for req. It returns an error only for Source or internal failures; every sandbox failure is
// recorded in the trail and decided by the rules (never a hit).
func (e *Engine) Lookup(ctx context.Context, req Request) (Outcome, error) {
	now := e.Now
	if now == nil {
		now = time.Now
	}
	start := now()
	want := req.Contract
	if err := want.Validate(); err != nil {
		return Outcome{}, invalid("contract: %v", err)
	}
	key, err := want.Key()
	if err != nil {
		return Outcome{}, invalid("contract: %v", err)
	}
	// An empty or invalid suite would let every candidate pass; the engine refuses it whatever the caller checked.
	if err := req.Vectors.Validate(want); err != nil {
		return Outcome{}, invalid("vectors: %v", err)
	}
	if err := CheckContract(want); err != nil {
		return Outcome{}, err
	}
	if vb, err := json.Marshal(req.Vectors); err != nil {
		return Outcome{}, invalid("vectors: %v", err)
	} else if err := checkStoredVectors(vb); err != nil {
		return Outcome{}, err
	}
	var out Outcome
	tr := &out.Trail
	tr.Key, tr.KeyHash, tr.Candidates = key.String(), key.Hash, []TrailCandidate{}
	if len(want.Effects) > 0 {
		tr.Embedding = "skipped"
		return e.finish(out, now, start, "not_eligible", nil, "")
	}

	// Step 2: candidates.
	var entries []*entry
	if req.Pin != nil {
		pin, err := ParsePin(req.Pin.ID, req.Pin.Version)
		if err != nil {
			return Outcome{}, err
		}
		tr.Embedding = "skipped"
		if Unobservable(want) {
			tr.Note = UnobservablePinnedNote
		}
		tr.Pinned = &TrailPin{ID: pin.ID, Version: pin.Version}
		en, err := e.resolvePin(ctx, pin)
		if err != nil {
			return Outcome{}, err
		}
		if en == nil {
			return e.finish(out, now, start, "no_candidate", nil, "")
		}
		tr.Pinned.Resolved = true
		entries = append(entries, en)
	} else {
		tr.Embedding = "used"
		unobservable := Unobservable(want)
		if unobservable {
			tr.Embedding, tr.Note = "skipped", UnobservableNote
		}
		c, err := e.Source.Exact(ctx, key.Hash)
		if err != nil {
			return Outcome{}, fmt.Errorf("gate exact: %w", err)
		}
		if c != nil {
			c.FoundBy, c.Rank = "exact", 0
			entries = append(entries, &entry{cand: *c})
		}
		var near []Candidate
		if !unobservable {
			near, err = e.Source.Nearest(ctx, want, 4)
		}
		switch {
		case errors.Is(err, ErrNoEmbedder):
			tr.Embedding = "unavailable"
		case err != nil:
			return Outcome{}, fmt.Errorf("gate nearest: %w", err)
		}
		seen := map[string]bool{key.Hash: true}
		rank := 0
		for _, n := range near {
			if rank == 3 {
				break
			}
			if seen[n.Key.Hash] {
				continue
			}
			seen[n.Key.Hash] = true
			rank++
			n.FoundBy, n.Rank = "embedding", rank
			entries = append(entries, &entry{cand: n})
		}
	}

	// Step 3: served gate, type gate, pre-filter.
	for _, en := range entries {
		tc := TrailCandidate{Key: en.cand.Key.String(), FoundBy: en.cand.FoundBy, Rank: en.cand.Rank,
			TypeGate: "skipped", Prefilter: "skipped", VectorGate: VectorGate{Status: "skipped"}}
		if en.served == nil {
			s, err := e.Source.Served(ctx, en.cand.Key.Hash)
			if err != nil {
				return Outcome{}, fmt.Errorf("gate served: %w", err)
			}
			en.served = s
		}
		if en.served != nil {
			sum := sha256.Sum256([]byte(en.served.Body))
			if hex.EncodeToString(sum[:]) != en.served.ContentHash {
				return Outcome{}, fmt.Errorf("gate served %s: %w", en.cand.Key, ErrCorruptRendering)
			}
			v, err := bundleVersion(en.cand.Key, en.served)
			if err != nil {
				return Outcome{}, err
			}
			en.version = v
		}
		if en.served == nil {
			if en.cand.FoundBy == "exact" {
				aw, err := e.Source.AwaitingConfirmation(ctx, en.cand.Key.Hash)
				if err != nil {
					return Outcome{}, fmt.Errorf("gate awaiting confirmation: %w", err)
				}
				out.AwaitingConfirmation = aw
			}
			tr.Candidates = append(tr.Candidates, tc)
			continue
		}
		tc.Served = true
		verdict, m := TypeGate(want, en.cand.Contract)
		tc.TypeGate = verdict
		en.mapping = m
		en.ready = verdict == "pass"
		if en.ready && en.cand.FoundBy == "embedding" && e.Prefilter != nil {
			keep, err := e.Prefilter.Keep(ctx, want, en.cand.Contract)
			switch {
			case err != nil:
				tc.Prefilter = "error"
			case !keep:
				tc.Prefilter = "reject"
				en.ready = false
			default:
				tc.Prefilter = "pass"
			}
		}
		tr.Candidates = append(tr.Candidates, tc)
	}

	// Step 4: vector gate, sequentially, inside the budget.
	b := &budget{now: now, start: now(), limit: e.Budget}
	var pass []passed
	reached, failed, undecided := 0, 0, 0
	for i, en := range entries {
		if !en.ready {
			continue
		}
		reached++
		g := &tr.Candidates[i].VectorGate
		t0 := now()
		res, err := e.vectorGate(ctx, b, en, req.Vectors)
		if err != nil {
			return Outcome{}, err
		}
		*g = res.gate
		g.MS = now().Sub(t0).Milliseconds()
		switch {
		case g.Status == "pass":
			v, n := en.version, bundleBytes(en.served)
			tr.Candidates[i].BundleVersion, tr.Candidates[i].BodyBytes = &v, &n
			pass = append(pass, passed{cand: en.cand, served: en.served, mapping: en.mapping, proj: res.proj, version: v})
		case g.Status == "fail" || res.generateFailed:
			failed++
		default:
			undecided++
		}
	}

	// Step 5: cross-check.
	cross := ""
	if len(pass) >= 2 && undecided == 0 {
		cc, err := e.crossCheck(ctx, b, want, key, pass)
		if err != nil {
			return Outcome{}, err
		}
		tr.CrossCheck = cc
		cross = cc.Status
	}

	// Step 6: decision.
	result, reason := decide(len(pass), failed, undecided, cross)
	if result != "hit" {
		return e.finish(out, now, start, reason, nil, "")
	}
	w, rule := 0, "only_pass"
	if len(pass) > 1 {
		w, rule = choose(pass)
	}
	return e.finish(out, now, start, "", &pass[w], rule)
}

// resolvePin returns the pinned candidate with its served rendering, or nil when the pin does not name the currently
// served Go rendering.
func (e *Engine) resolvePin(ctx context.Context, pin *Pin) (*entry, error) {
	hash := pin.ID[strings.LastIndexByte(pin.ID, '@')+1:]
	c, err := e.Source.Exact(ctx, hash)
	if err != nil {
		return nil, fmt.Errorf("gate exact: %w", err)
	}
	if c == nil || BundleID(c.Key) != pin.ID {
		return nil, nil
	}
	s, err := e.Source.Served(ctx, hash)
	if err != nil {
		return nil, fmt.Errorf("gate served: %w", err)
	}
	if s == nil {
		return nil, nil
	}
	var v string
	if len(s.Helpers) == 0 {
		if v, err = BundleVersion(s.ContentHash); err != nil {
			return nil, nil
		}
	} else if v, err = bundleVersion(c.Key, s); err != nil {
		return nil, err
	}
	if v != pin.Version {
		return nil, nil
	}
	c.FoundBy, c.Rank = "pinned", 0
	return &entry{cand: *c, served: s, version: v}, nil
}

// finish records the verdict and the total time and checks the trail's size. A non-nil winner makes it a hit.
func (e *Engine) finish(out Outcome, now func() time.Time, start time.Time, reason string, w *passed, rule string) (Outcome, error) {
	tr := &out.Trail
	if w != nil {
		out.Result = "hit"
		cand, served := w.cand, *w.served
		out.Winner, out.Rendering, out.Mapping, out.BundleVersion = &cand, &served, w.mapping, w.version
		chosen := cand.Key.String()
		tr.Verdict = Verdict{Result: "hit", Chosen: &chosen, Rule: &rule}
	} else {
		out.Result, out.Reason = "miss", reason
		tr.Verdict = Verdict{Result: "miss", Reason: &reason}
	}
	tr.MS = now().Sub(start).Milliseconds()
	if _, err := tr.Marshal(); err != nil {
		return Outcome{}, err
	}
	return out, nil
}

// decide applies the decision rules to the vector gate counts and the cross-check status ("" when none ran).
// A lint or generate failure of a stored body counts as failed; timeout, budget, sandbox, harness errors and a compile
// failure reported by the sandbox as undecided.
func decide(passed, failed, undecided int, cross string) (result, reason string) {
	switch {
	case passed+failed+undecided == 0:
		return "miss", "no_candidate"
	case passed == 0:
		return "miss", "all_failed"
	case undecided > 0:
		return "miss", "ambiguous"
	case passed == 1:
		return "hit", ""
	case cross == "agree":
		return "hit", ""
	}
	return "miss", "ambiguous"
}

// bundleVersion returns the bundle version of a served rendering: BundleVersion of its content hash when it has no
// helpers, else CheckClosure over its closure. A closure that does not check out is catalog corruption: the error
// wraps ErrCorruptRendering.
func bundleVersion(key contract.IntentKey, s *Served) (string, error) {
	if len(s.Helpers) == 0 {
		v, err := BundleVersion(s.ContentHash)
		if err != nil {
			return "", fmt.Errorf("gate bundle version: %w", err)
		}
		return v, nil
	}
	var direct []string
	for _, h := range s.Helpers {
		if k, err := h.Contract.Key(); err != nil || k != h.Key {
			return "", fmt.Errorf("gate served %s: %w: helper %s has a contract that is not its intent key", key, ErrCorruptRendering, h.Key.Hash[:12])
		}
		if h.Direct {
			direct = append(direct, h.Key.Hash)
		}
	}
	v, err := CheckClosure(key.Hash, s.Body, s.ContentHash, direct, s.Helpers)
	if err != nil {
		return "", fmt.Errorf("gate served %s: %w: %v", key, ErrCorruptRendering, err)
	}
	return v, nil
}

// generateProject builds the project for a served rendering: Generate for a self-contained body, GenerateBundle with
// its closure otherwise.
func generateProject(c contract.Contract, s *Served) (plugin.Project, error) {
	if len(s.Helpers) == 0 {
		return gocode.Lang{}.Generate(c, []byte(s.Body))
	}
	srcs := make([]gocode.HelperSource, len(s.Helpers))
	for i, h := range s.Helpers {
		srcs[i] = gocode.HelperSource{Hash: h.Key.Hash, Contract: h.Contract, Body: []byte(h.Body)}
	}
	return gocode.GenerateBundle(c, []byte(s.Body), srcs)
}

// choose picks the winner among agreeing passing candidates: the exact-key candidate when present, else the
// smallest bundle (fewest body bytes of the root and its helpers, then key string, then rendering version).
func choose(pass []passed) (int, string) {
	for i, p := range pass {
		if p.cand.FoundBy == "exact" {
			return i, "exact_preferred"
		}
	}
	best := 0
	for i := 1; i < len(pass); i++ {
		a, b := pass[i], pass[best]
		la, lb := bundleBytes(a.served), bundleBytes(b.served)
		ka, kb := a.cand.Key.String(), b.cand.Key.String()
		if la < lb || la == lb && (ka < kb || ka == kb && a.served.Version < b.served.Version) {
			best = i
		}
	}
	return best, "smallest_bundle"
}

type gateResult struct {
	gate           VectorGate
	proj           plugin.Project
	generateFailed bool // lint or generate failed before any run: deterministic, counted as a fail
}

// vectorGate runs one candidate against the requester's vectors mapped into its stored order.
func (e *Engine) vectorGate(ctx context.Context, b *budget, en *entry, suite vector.Suite) (gateResult, error) {
	res := gateResult{gate: VectorGate{Status: "error", Total: len(suite)}}
	fail := func(class string) (gateResult, error) {
		res.gate.Error = &class
		return res, nil
	}
	if b.exhausted() {
		return fail("budget")
	}
	proj, err := generateProject(en.cand.Contract, en.served)
	if err != nil {
		res.generateFailed = true
		return fail("compile")
	}
	mapped := MapSuite(suite, en.mapping)
	inputs := make([][]json.RawMessage, len(mapped))
	for i, v := range mapped {
		inputs[i] = v.Input
	}
	results, class, err := e.run(ctx, b, proj, inputs)
	if err != nil {
		return res, err
	}
	if class != "" {
		return fail(class)
	}
	first := -1
	for i := range mapped {
		_, fails, err := verify.Evaluate(mapped[i:i+1], results[i:i+1])
		if err != nil {
			return fail("harness")
		}
		if len(fails) == 0 {
			res.gate.Passed++
		} else if first < 0 {
			first = i
		}
	}
	res.gate.Status, res.proj = "pass", proj
	if first >= 0 {
		res.gate.Status, res.gate.FirstFailed = "fail", &first
	}
	return res, nil
}

// crossCheck runs every passing candidate once on the same generated rows and compares the results in requester
// output order. Any error result or run error is a disagreement or an error, never agreement.
func (e *Engine) crossCheck(ctx context.Context, b *budget, want contract.Contract, key contract.IntentKey, pass []passed) (*CrossCheck, error) {
	types := make([]contract.Type, len(want.Inputs))
	for i, in := range want.Inputs {
		t, err := contract.ParseType(in.Type)
		if err != nil {
			return nil, fmt.Errorf("cross-check input type: %w", err)
		}
		types[i] = t
	}
	seed := Seed(key.Hash)
	rows, err := Generate(types, seed, CrossCheckInputs)
	if err != nil {
		return nil, fmt.Errorf("cross-check inputs: %w", err)
	}
	cc := &CrossCheck{Generator: GeneratorName, Seed: fmt.Sprintf("%016x", seed), Inputs: len(rows), Status: "agree"}
	for _, p := range pass {
		cc.Candidates = append(cc.Candidates, p.cand.Key.String())
	}
	descs := make([][]string, len(pass))
	for j, p := range pass {
		inputs := make([][]json.RawMessage, len(rows))
		for r, row := range rows {
			in := make([]json.RawMessage, len(p.mapping.Input))
			for i, k := range p.mapping.Input {
				in[i] = row[k]
			}
			inputs[r] = in
		}
		class := ""
		var results []gocode.Result
		if b.exhausted() {
			class = "budget"
		} else if results, class, err = e.run(ctx, b, p.proj, inputs); err != nil {
			return nil, err
		}
		if class != "" {
			if class == "compile" {
				class = "sandbox" // the body compiled for the vector gate; the cross-check has no compile class
			}
			cc.Status, cc.Error = "error", &class
			return cc, nil
		}
		descs[j] = make([]string, len(results))
		for r, res := range results {
			descs[j][r] = describeBack(res, p.mapping)
		}
	}
	for r := range rows {
		for j := range descs {
			if strings.HasPrefix(descs[j][r], "error:") || descs[j][r] != descs[0][r] {
				cc.Status = "disagree"
				cc.FirstDisagreement = &r
				return cc, nil
			}
		}
	}
	return cc, nil
}

// describeBack describes a stored-order result in the requester's output order and failure names. A result that
// cannot be mapped back is described as an error, which never agrees.
func describeBack(r gocode.Result, m Mapping) string {
	switch {
	case r.Error != "":
	case r.Failure != "":
		name := ""
		for req, stored := range m.Failure {
			if stored == r.Failure {
				name = req
			}
		}
		if name == "" {
			return "error: failure not in the stored contract"
		}
		r.Failure = name
	default:
		if len(r.Output) != len(m.Output) {
			return "error: output count does not match the contract"
		}
		o := make([]json.RawMessage, len(r.Output))
		for i, j := range m.Output {
			o[j] = r.Output[i]
		}
		r.Output = o
	}
	d, err := verify.Describe(r)
	if err != nil {
		return "error: output is not valid json"
	}
	return d
}

// limitRunner applies the per-run limit and records whether the runner was reached and what it returned.
type limitRunner struct {
	r      verify.Runner
	limit  time.Duration
	called bool
	err    error
}

func (l *limitRunner) RunSpec(ctx context.Context, spec plugin.RunSpec, p plugin.Project, stdin []byte) ([]byte, error) {
	if l.limit > 0 {
		spec.Timeout = l.limit
	}
	l.called = true
	out, err := l.r.RunSpec(ctx, spec, p, stdin)
	l.err = err
	return out, err
}

// run executes one harness run inside the remaining budget. It returns the results, or an error class (timeout,
// budget, compile, harness, sandbox) with no error, or an error when the caller's context ended or the run could not
// be prepared.
func (e *Engine) run(ctx context.Context, b *budget, proj plugin.Project, inputs [][]json.RawMessage) ([]gocode.Result, string, error) {
	rem, ok := b.remaining()
	if !ok {
		return nil, "budget", nil
	}
	rctx := ctx
	if b.limit > 0 {
		var cancel context.CancelFunc
		rctx, cancel = context.WithTimeout(ctx, rem)
		defer cancel()
	}
	lr := &limitRunner{r: e.Runner, limit: e.RunLimit}
	results, err := verify.RunInputs(rctx, lr, gocode.Lang{}, proj, inputs)
	switch {
	case err == nil && len(results) != len(inputs):
		return nil, "harness", nil
	case err == nil:
		return results, "", nil
	case ctx.Err() != nil:
		return nil, "", ctx.Err()
	case rctx.Err() != nil || b.exhausted():
		return nil, "budget", nil
	case !lr.called:
		return nil, "", fmt.Errorf("gate run: %w", err)
	case lr.err == nil:
		return nil, "harness", nil // the runner answered, its output did not parse
	case errors.Is(lr.err, sandbox.ErrTimeout):
		return nil, "timeout", nil
	case errors.Is(lr.err, sandbox.ErrCompile):
		return nil, "compile", nil
	}
	return nil, "sandbox", nil
}

// budget is the sandbox time one lookup may spend, measured with the engine's clock.
type budget struct {
	now   func() time.Time
	start time.Time
	limit time.Duration // zero: unlimited
}

func (b *budget) remaining() (time.Duration, bool) {
	if b.limit <= 0 {
		return 0, true
	}
	r := b.limit - b.now().Sub(b.start)
	return r, r > 0
}

func (b *budget) exhausted() bool {
	_, ok := b.remaining()
	return !ok
}

func deref[T any](p *T) T {
	var zero T
	if p == nil {
		return zero
	}
	return *p
}

// bundleBytes is the total body bytes of a served bundle: the root and every helper.
func bundleBytes(s *Served) int {
	n := len(s.Body)
	for _, h := range s.Helpers {
		n += len(h.Body)
	}
	return n
}
