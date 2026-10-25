package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sync/atomic"
	"time"

	"github.com/TeamGopher/burrow/catalog"
	"github.com/TeamGopher/burrow/contract"
	"github.com/TeamGopher/burrow/gate"
	"github.com/TeamGopher/burrow/plugin"
	"github.com/TeamGopher/burrow/vector"
	"github.com/TeamGopher/burrow/verify"
)

const (
	maxGateLookups = 2
	gateRunLimit   = 30 * time.Second
	gateBudget     = 200 * time.Second
	// gateTrailTimeout bounds the trail write, which runs even when the caller has gone.
	gateTrailTimeout = 5 * time.Second
)

// errGatesBusy is ErrBusy for gate lookups.
var errGatesBusy = fmt.Errorf("%w: gate lookups", ErrBusy)

// ErrGateTrail is returned by LookupGate when the trail could not be stored. The answer is never returned without its
// record. The message is fixed: the database's error can carry the request's contract and vectors.
var ErrGateTrail = errors.New("the lookup trail could not be stored")

var requestIDRE = regexp.MustCompile(`^[0-9a-f]{16}$`)

// GateInput is a gate lookup as the HTTP layer hands it over (vectors already prepared by gate.PrepareVectors).
type GateInput struct {
	Contract contract.Contract
	Vectors  vector.Suite
	Pin      *gate.Pin
}

// GateResult is the gate outcome with the stored trail id, ready for the response. Stored and Key describe the
// winner of a hit and are empty for a miss.
type GateResult struct {
	Outcome              gate.Outcome
	TrailID              int64
	Stored               *contract.Contract
	Key                  string
	AwaitingConfirmation bool
}

type requestIDKey struct{}

// WithRequestID returns ctx carrying the HTTP request id, which LookupGate stores with the trail.
func WithRequestID(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, requestIDKey{}, id)
}

// RequestID returns the request id carried by ctx, or "" when there is none.
func RequestID(ctx context.Context) string {
	id, _ := ctx.Value(requestIDKey{}).(string)
	return id
}

// countingRunner counts the sandbox runs of one lookup.
type countingRunner struct {
	r verify.Runner
	n atomic.Int32
}

func (c *countingRunner) RunSpec(ctx context.Context, spec plugin.RunSpec, p plugin.Project, stdin []byte) ([]byte, error) {
	c.n.Add(1)
	return c.r.RunSpec(ctx, spec, p, stdin)
}

// gatePrefilter adapts a verifier to gate.Prefilter.
type gatePrefilter struct{ v catalog.Verifier }

func (p gatePrefilter) Keep(ctx context.Context, want, cand contract.Contract) (bool, error) {
	return p.v.Verify(ctx, want, cand)
}

// gateEngine builds the engine for one lookup: the catalog source, a copy of the service runner with Timeout 0 (so
// the engine's RunLimit of gateRunLimit is the single per-run limit), the budget, and the prefilter only when
// GatePrefilter is set.
func (s *Service) gateEngine() (*gate.Engine, *countingRunner) {
	var inner verify.Runner = s.gateRunner
	if inner == nil {
		r := s.Runner
		r.Timeout = 0
		inner = r
	}
	cr := &countingRunner{r: inner}
	e := &gate.Engine{Source: GateSource{Store: s.Catalog, Embed: s.Embed}, Runner: cr,
		RunLimit: gateRunLimit, Budget: gateBudget}
	if s.GatePrefilter && s.Verifier != nil {
		e.Prefilter = gatePrefilter{s.verifierChain()}
	}
	return e, cr
}

// LookupGate runs a gate lookup: the requester's vectors judge every candidate in the sandbox. It returns ErrBusy at
// once when maxGateLookups are already running. Engine errors (gate.ErrInvalid, embedder and catalog errors) are
// returned as they are and store no trail. Every answer is stored as a trail first; when that fails the error is
// ErrGateTrail and no answer is returned.
func (s *Service) LookupGate(ctx context.Context, in GateInput) (GateResult, error) {
	select {
	case s.gates <- struct{}{}:
		defer func() { <-s.gates }()
	default:
		return GateResult{}, errGatesBusy
	}
	start := time.Now()
	id := RequestID(ctx)
	if !requestIDRE.MatchString(id) {
		id = requestID()
	}
	e, runs := s.gateEngine()
	lookup := s.gateFn
	if lookup == nil {
		lookup = func(ctx context.Context, e *gate.Engine, req gate.Request) (gate.Outcome, error) {
			return e.Lookup(ctx, req)
		}
	}
	out, err := lookup(ctx, e, gate.Request{Contract: in.Contract, Vectors: in.Vectors, Pin: in.Pin})
	if err != nil {
		return GateResult{}, err
	}
	out.Trail.RequestID = id
	rec, err := trailRecord(in, out, int(runs.n.Load()))
	if err != nil {
		s.gateLog("gate id=%s trail_failed", id)
		return GateResult{}, ErrGateTrail
	}
	tctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), gateTrailTimeout)
	defer cancel()
	trailID, err := s.Catalog.PutTrail(tctx, rec)
	if err != nil {
		s.gateLog("gate id=%s trail_failed", id)
		return GateResult{}, ErrGateTrail
	}
	out.Trail.ID = trailID
	res := GateResult{Outcome: out, TrailID: trailID, AwaitingConfirmation: out.AwaitingConfirmation}
	if out.Winner != nil {
		c := out.Winner.Contract
		res.Stored, res.Key = &c, out.Winner.Key.String()
	}
	s.gateLog("gate id=%s result=%s reason=%s candidates=%d runs=%d ms=%d", id, out.Result, out.Reason,
		len(out.Trail.Candidates), rec.SandboxRuns, time.Since(start).Milliseconds())
	return res, nil
}

// trailRecord builds the stored row of a gate outcome. A miss keeps the requester's contract and prepared vectors;
// a hit keeps neither. The stored trail's id is 0: the row id is the trail id.
func trailRecord(in GateInput, out gate.Outcome, runs int) (catalog.TrailRecord, error) {
	key, err := in.Contract.Key()
	if err != nil {
		return catalog.TrailRecord{}, err
	}
	tj, err := out.Trail.Marshal()
	if err != nil {
		return catalog.TrailRecord{}, err
	}
	rec := catalog.TrailRecord{RequestID: out.Trail.RequestID, IntentHash: key.Hash, IntentPath: key.Path,
		Result: out.Result, Reason: out.Reason, Pinned: in.Pin != nil, Candidates: len(out.Trail.Candidates),
		SandboxRuns: runs, DurationMS: int(out.Trail.MS), Trail: tj}
	if out.Result == "hit" {
		if out.Winner == nil || out.Rendering == nil {
			return catalog.TrailRecord{}, errors.New("gate hit without a winner")
		}
		rec.HitHash, rec.HitVersion, rec.BundleVersion = out.Winner.Key.Hash, out.Rendering.Version, out.BundleVersion
		return rec, nil
	}
	if rec.RequestContract, err = json.Marshal(in.Contract); err != nil {
		return catalog.TrailRecord{}, err
	}
	if rec.RequestVectors, err = json.Marshal(in.Vectors); err != nil {
		return catalog.TrailRecord{}, err
	}
	return rec, nil
}

func (s *Service) gateLog(format string, args ...any) {
	if s.GateLog != nil {
		s.GateLog(fmt.Sprintf(format, args...))
	}
}
