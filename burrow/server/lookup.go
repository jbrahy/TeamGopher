// Package server holds the lookup and store logic behind Burrow's HTTP API.
package server

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/TeamGopher/burrow/build"
	"github.com/TeamGopher/burrow/catalog"
	"github.com/TeamGopher/burrow/contract"
	"github.com/TeamGopher/burrow/gate"
	"github.com/TeamGopher/burrow/plugin"
	"github.com/TeamGopher/burrow/plugin/gocode"
	"github.com/TeamGopher/burrow/plugin/langs"
	"github.com/TeamGopher/burrow/sandbox"
	"github.com/TeamGopher/burrow/vector"
	"github.com/TeamGopher/burrow/verify"
)

const (
	maxStores       = 4
	maxFailures     = 10
	maxVectors      = 1000
	maxFailureBytes = 200
	embedTimeout    = 60 * time.Second
	// maxProvenance is how many provenance records Get returns, newest first.
	maxProvenance = 20
)

// ErrBusy is returned by Store when the maximum number of stores is already
// in flight.
var ErrBusy = errors.New("too many stores in flight")

// ErrInvalid marks a Store request rejected for its content: an invalid
// contract, vectors or body. Callers map it to a client error.
var ErrInvalid = errors.New("invalid request")

// Service implements lookup and store over a catalog.
type Service struct {
	Catalog  *catalog.Store
	Embed    catalog.Embedder
	Verifier catalog.Verifier
	Runner   sandbox.Runner
	// CacheName, when set, remembers verifier verdicts in the catalog under
	// this name (model and prompt version) and answers repeats without the
	// verifier slot.
	CacheName string
	// CacheLog, when set, receives one line per verdict cache failure.
	CacheLog func(line string)
	// Builder, when set, serves StartBuild. StartBuilds must run for queued
	// builds to execute.
	Builder *build.Builder
	// BuildLog, when set, receives one line per finished build: id, outcome
	// and error class only.
	BuildLog func(line string)
	// GatePrefilter lets the verifier remove embedding candidates before the
	// vector gate of LookupGate. It never accepts one. Default false.
	GatePrefilter bool
	// GateLog, when set, receives one line per gate lookup: request id,
	// result, reason, candidate count, run count and milliseconds only.
	GateLog func(line string)

	waiting func()
	stores  chan struct{}
	gates   chan struct{}
	// gateFn replaces Engine.Lookup; tests use it.
	gateFn func(ctx context.Context, e *gate.Engine, req gate.Request) (gate.Outcome, error)
	// gateRunner replaces the sandbox runner copy of gate lookups (still counted); tests use it.
	gateRunner verify.Runner
	verifier   chan struct{}
	// runner replaces Builder; tests use it.
	runner   buildRunner
	bmu      sync.Mutex
	active   map[string]string
	jobs     chan buildJob
	workers  sync.WaitGroup
	verifyFn func(ctx context.Context, st *catalog.Store, r sandbox.Runner, lang plugin.Language, hash string, body []byte, opt verify.Options) (verify.Outcome, error)
	// langFn and langNames default to the language registry; tests replace them.
	langFn    func(string) (plugin.Language, error)
	langNames func() []string
}

// New returns a Service over the given parts. Embed and Verifier may be nil
// for operations that do not need them.
func New(store *catalog.Store, e catalog.Embedder, v catalog.Verifier, r sandbox.Runner) *Service {
	return &Service{
		Catalog: store, Embed: e, Verifier: v, Runner: r,
		stores:   make(chan struct{}, maxStores),
		gates:    make(chan struct{}, maxGateLookups),
		verifier: make(chan struct{}, 1),
		active:   make(map[string]string),
		jobs:     make(chan buildJob, maxBuilds),
		verifyFn: verify.VerifyLang,
		langFn:   langs.Get, langNames: langs.Names,
	}
}

// RenderingInfo is a verified rendering of a function.
// Provenance is set by Get only: the newest 20 provenance records of the
// rendering, never nil there.
type RenderingInfo struct {
	Lang         string
	Version      int
	Body         string
	BehaviorHash string
	ContentHash  string
	VerifiedAt   time.Time
	Provenance   []catalog.ProvenanceRecord
	// Helpers are the rendering's direct helper pins and BundleVersion its bundle version; both are empty for a
	// self-contained body.
	Helpers       []HelperRef
	BundleVersion string
}

// LookupResult is the answer to a Lookup. Outcome is exact, similar or none.
// Key, Contract and Rendering describe the matched function and are empty
// for none; Rendering is also nil for a hit with no verified rendering in the
// requested language.
// Considered lists the candidate keys checked for none.
// AwaitingConfirmation is true only for an exact or similar hit in go with no
// rendering, when a generated body waits for its vectors to be confirmed.
type LookupResult struct {
	Outcome              string
	Key                  string
	Contract             *contract.Contract
	Rendering            *RenderingInfo
	Considered           []string
	AwaitingConfirmation bool
}

// serialVerifier lets one LLM verification run at a time across all callers.
type serialVerifier struct{ s *Service }

func (v serialVerifier) Verify(ctx context.Context, want, cand contract.Contract) (bool, error) {
	ok, _, err := v.VerifyWithReason(ctx, want, cand)
	return ok, err
}

// VerifyWithReason lets a cache above the slot store the verifier's reason.
func (v serialVerifier) VerifyWithReason(ctx context.Context, want, cand contract.Contract) (bool, string, error) {
	if err := ctx.Err(); err != nil {
		return false, "", err
	}
	select {
	case v.s.verifier <- struct{}{}:
	default:
		if v.s.waiting != nil {
			v.s.waiting()
		}
		select {
		case v.s.verifier <- struct{}{}:
		case <-ctx.Done():
			return false, "", ctx.Err()
		}
	}
	defer func() { <-v.s.verifier }()
	if rv, ok := v.s.Verifier.(catalog.ReasonVerifier); ok {
		return rv.VerifyWithReason(ctx, want, cand)
	}
	ok, err := v.s.Verifier.Verify(ctx, want, cand)
	return ok, "", err
}

// PreCheck runs the verifier's local pre-check, if it has one, without taking
// the verifier slot. A verifier without one passes every pair.
func (v serialVerifier) PreCheck(want, cand contract.Contract) (bool, error) {
	if pc, ok := v.s.Verifier.(catalog.PreChecker); ok {
		return pc.PreCheck(want, cand)
	}
	return true, nil
}

// verifierChain returns the verifier behind the one-at-a-time slot and, when
// CacheName is set, the verdict cache. Verifier must not be nil.
func (s *Service) verifierChain() catalog.Verifier {
	var v catalog.Verifier = serialVerifier{s}
	if s.CacheName != "" {
		v = &catalog.CachedVerifier{Store: s.Catalog, Inner: v, Name: s.CacheName, Log: s.CacheLog}
	}
	return v
}

// Lookup finds an existing function for c and returns its verified rendering
// in lang. An unknown lang wraps ErrInvalid. Embedder and verifier errors are
// returned, never turned into a none outcome.
//
// Lookup serves the operator tools (burrow find, burrow seed --eval) and is
// not on the HTTP path: its similar answer rests on the model verifier, so it
// is not the 100 percent path. HTTP uses LookupExact and LookupGate.
func (s *Service) Lookup(ctx context.Context, c contract.Contract, lang string) (LookupResult, error) {
	if _, err := s.language(lang); err != nil {
		return LookupResult{}, err
	}
	var v catalog.Verifier
	if s.Verifier != nil {
		v = s.verifierChain()
	}
	res, err := s.Catalog.Lookup(ctx, s.Embed, v, c)
	if err != nil {
		return LookupResult{}, err
	}
	switch res.Outcome {
	case catalog.OutcomeNone:
		out := LookupResult{Outcome: "none", Considered: make([]string, 0, len(res.Considered))}
		for _, k := range res.Considered {
			out.Considered = append(out.Considered, k.String())
		}
		return out, nil
	case catalog.OutcomeExact, catalog.OutcomeVerified:
	default:
		return LookupResult{}, fmt.Errorf("lookup: unexpected outcome %s", res.Outcome)
	}
	out := LookupResult{Outcome: "exact", Key: res.Key.String()}
	if res.Outcome == catalog.OutcomeVerified {
		out.Outcome = "similar"
	}
	stored, err := s.Catalog.Get(ctx, res.Key.Hash)
	if errors.Is(err, catalog.ErrNotFound) {
		return LookupResult{}, fmt.Errorf("lookup load contract %s: %w", res.Key.Hash, catalog.ErrMatchedMissing)
	}
	if err != nil {
		return LookupResult{}, fmt.Errorf("lookup load contract: %w", err)
	}
	out.Contract = &stored
	return s.withRendering(ctx, out, res.Key.Hash, lang)
}

// LookupExact is the legacy HTTP lookup: exact intent key only, no embedder,
// no verifier. A stored function is exact with its served rendering in lang
// (nil when there is none) and the pending flag as Lookup sets it; otherwise
// the outcome is none with an empty Considered. An invalid contract or an
// unknown lang wraps ErrInvalid.
func (s *Service) LookupExact(ctx context.Context, c contract.Contract, lang string) (LookupResult, error) {
	if _, err := s.language(lang); err != nil {
		return LookupResult{}, err
	}
	if err := c.Validate(); err != nil {
		return LookupResult{}, fmt.Errorf("%w: contract: %w", ErrInvalid, err)
	}
	key, err := c.Key()
	if err != nil {
		return LookupResult{}, fmt.Errorf("%w: contract: %w", ErrInvalid, err)
	}
	stored, err := s.Catalog.Get(ctx, key.Hash)
	switch {
	case errors.Is(err, catalog.ErrNotFound):
		return LookupResult{Outcome: "none", Considered: []string{}}, nil
	case err != nil:
		return LookupResult{}, fmt.Errorf("lookup load contract: %w", err)
	}
	out := LookupResult{Outcome: "exact", Key: key.String(), Contract: &stored}
	return s.withRendering(ctx, out, key.Hash, lang)
}

// withRendering sets the served rendering of hash in lang on out and, for go
// with none served, whether a body waits for its suite to be confirmed.
func (s *Service) withRendering(ctx context.Context, out LookupResult, hash, lang string) (LookupResult, error) {
	r, err := s.Catalog.VerifiedBody(ctx, hash, lang)
	switch {
	case err == nil:
		info, err := s.renderingInfo(ctx, r)
		if err != nil {
			return LookupResult{}, fmt.Errorf("lookup load helpers: %w", err)
		}
		out.Rendering = info
	case !errors.Is(err, catalog.ErrNotFound):
		return LookupResult{}, fmt.Errorf("lookup load rendering: %w", err)
	}
	if out.Rendering == nil && lang == "go" {
		_, err := s.Catalog.PendingBody(ctx, hash, "go")
		switch {
		case err == nil:
			out.AwaitingConfirmation = true
		case !errors.Is(err, catalog.ErrNotFound):
			return LookupResult{}, fmt.Errorf("lookup load pending: %w", err)
		}
	}
	return out, nil
}

// FailureInfo is one failing vector of a candidate, with texts capped at 200 bytes.
type FailureInfo struct {
	Vector   string
	Expected string
	Actual   string
}

// StoreResult describes the outcome of a Store. Status is verified or
// candidate; a candidate lists up to 10 Failures. Reused is true when the
// body was byte-identical to a verified rendering in the language and no
// verify ran. EmbedError is an error class, never the embedder's own text.
type StoreResult struct {
	Key        string
	Created    bool
	Status     string
	Version    int
	Behavior   string
	Embedded   bool
	Reused     bool
	Served     bool
	EmbedError string
	Failures   []FailureInfo
	// Provenance echoes the request's provenance, nil when it had none.
	Provenance *catalog.Provenance
	// Helpers are the declared helper pins sorted by bundle id and BundleVersion is the stored rendering's bundle
	// version, also for a candidate. Both are empty for a store without helpers.
	Helpers       []HelperRef
	BundleVersion string
}

// StoreInput is a Store request. Provenance is optional; when set it is
// recorded for the resulting rendering (source store).
type StoreInput struct {
	Contract   contract.Contract
	Vectors    vector.Suite
	Body       []byte
	Lang       string
	Provenance *catalog.Provenance
	// Helpers declares the pinned helper functions the Go body imports; see resolveHelpers.
	Helpers []HelperRef
}

// Store saves the contract and vectors, verifies body, written in lang,
// against them and embeds the function. Provenance, when given, is validated
// before anything is written (ErrInvalid) and recorded for the resulting
// rendering version, whether verified, reused or candidate. A body that fails vectors is a
// candidate, not an error. A non-Go body must also reproduce the behavior of
// the function's verified Go rendering, and a function without one returns an
// error wrapping verify.ErrNoReference before anything is stored; a different
// behavior is a candidate with one "(behavior)" failure. An embedding failure
// does not fail the store. It returns ErrBusy at once when too many stores are
// in flight.
//
// The Go reference of a non-Go store is read with VerifiedBody, so it is the
// served rendering: a Go body that waits for the confirmation of a model suite
// is no reference, and the store fails with verify.ErrNoReference.
func (s *Service) Store(ctx context.Context, in StoreInput) (StoreResult, error) {
	c, suite, body, lang := in.Contract, in.Vectors, in.Body, in.Lang
	l, err := s.language(lang)
	if err != nil {
		return StoreResult{}, err
	}
	select {
	case s.stores <- struct{}{}:
		defer func() { <-s.stores }()
	default:
		return StoreResult{}, ErrBusy
	}
	if err := c.Validate(); err != nil {
		return StoreResult{}, fmt.Errorf("%w: contract: %w", ErrInvalid, err)
	}
	if len(suite) > maxVectors {
		return StoreResult{}, fmt.Errorf("%w: vectors must not exceed %d entries", ErrInvalid, maxVectors)
	}
	if err := suite.Validate(c); err != nil {
		return StoreResult{}, fmt.Errorf("%w: vectors: %w", ErrInvalid, err)
	}
	if len(body) == 0 {
		return StoreResult{}, fmt.Errorf("%w: body must not be empty", ErrInvalid)
	}
	if len(body) >= catalog.MaxBodyBytes {
		return StoreResult{}, fmt.Errorf("%w: body must be under %d bytes", ErrInvalid, catalog.MaxBodyBytes)
	}
	if in.Provenance != nil {
		if err := in.Provenance.Validate(); err != nil {
			return StoreResult{}, fmt.Errorf("%w: %w", ErrInvalid, err)
		}
	}
	var opt verify.Options
	var bundle resolvedBundle
	if len(in.Helpers) == 0 && lang == langs.Default {
		// No helpers are declared, so the body may import none (however its path is spelled: the check reads the
		// parsed import, not the text); refuse before anything is written. A body that does not parse takes the 4g path
		// unchanged: the contract and vectors are stored and the compile refuses it.
		if _, err := gocode.CheckHelperImports(body, nil); err != nil && !strings.HasPrefix(err.Error(), "parse body") {
			return StoreResult{}, fmt.Errorf("%w: body: %w", ErrInvalid, err)
		}
	}
	if len(in.Helpers) > 0 {
		if lang != langs.Default {
			return StoreResult{}, fmt.Errorf("%w: helpers require lang %q", ErrInvalid, langs.Default)
		}
		k, err := c.Key()
		if err != nil {
			return StoreResult{}, fmt.Errorf("%w: contract: %w", ErrInvalid, err)
		}
		if bundle, err = s.resolveHelpers(ctx, k, body, in.Helpers); err != nil {
			return StoreResult{}, err
		}
		opt.Helpers, opt.Pins = bundle.Sources, bundle.Pins
	}
	if lang != langs.Default {
		k, err := c.Key()
		if err != nil {
			return StoreResult{}, fmt.Errorf("%w: contract: %w", ErrInvalid, err)
		}
		ref, err := s.Catalog.VerifiedBody(ctx, k.Hash, langs.Default)
		if errors.Is(err, catalog.ErrNotFound) {
			return StoreResult{}, fmt.Errorf("store %s: %w", lang, verify.ErrNoReference)
		}
		if err != nil {
			return StoreResult{}, fmt.Errorf("store load reference: %w", err)
		}
		if !behaviorHashRE.MatchString(ref.BehaviorHash) {
			return StoreResult{}, errors.New("store: go reference has no valid behavior hash")
		}
		opt.ExpectBehavior = ref.BehaviorHash
	}
	key, created, err := s.Catalog.Put(ctx, c)
	if err != nil {
		return StoreResult{}, fmt.Errorf("store contract: %w", err)
	}
	if err := s.Catalog.PutVectors(ctx, key.Hash, suite); err != nil {
		return StoreResult{}, fmt.Errorf("store vectors: %w", err)
	}
	res := StoreResult{Key: key.String(), Created: created, Provenance: in.Provenance, Helpers: bundle.Refs, BundleVersion: bundle.Version}
	prev, err := s.Catalog.FindVerifiedByBody(ctx, key.Hash, lang, body, bundle.Pins)
	switch {
	case err == nil:
		res.Status, res.Version, res.Reused = prev.Status, prev.Version, true
		if len(prev.BehaviorHash) >= 12 {
			res.Behavior = prev.BehaviorHash[:12]
		}
		if err := s.addProvenance(ctx, in, key.Hash, res.Version); err != nil {
			return StoreResult{}, err
		}
		res.Served = s.served(ctx, key.Hash, lang, prev.Version)
		s.embed(ctx, key.Hash, &res)
		return res, nil
	case !errors.Is(err, catalog.ErrNotFound):
		return StoreResult{}, fmt.Errorf("store load rendering: %w", err)
	}
	out, err := s.verifyFn(ctx, s.Catalog, s.Runner, l, key.Hash, body, opt)
	var fails *verify.Failures
	switch {
	case errors.As(err, &fails):
		res.Status, res.Version = "candidate", out.Version
		for i, it := range fails.Items {
			if i == maxFailures {
				break
			}
			res.Failures = append(res.Failures, FailureInfo{Vector: capBytes(it.Name), Expected: capBytes(it.Expected), Actual: capBytes(it.Actual)})
		}
		if err := s.addProvenance(ctx, in, key.Hash, res.Version); err != nil {
			return StoreResult{}, err
		}
		if has, err := s.Catalog.HasServed(ctx, key.Hash); err == nil && has {
			s.embed(ctx, key.Hash, &res)
		}
		return res, nil
	case errors.Is(err, verify.ErrBehaviorMismatch):
		res.Status, res.Version = "candidate", out.Version
		res.Failures = []FailureInfo{{Vector: "(behavior)", Expected: short12(opt.ExpectBehavior), Actual: short12(out.BehaviorHash)}}
		if err := s.addProvenance(ctx, in, key.Hash, res.Version); err != nil {
			return StoreResult{}, err
		}
		if has, err := s.Catalog.HasServed(ctx, key.Hash); err == nil && has {
			s.embed(ctx, key.Hash, &res)
		}
		return res, nil
	case errors.Is(err, catalog.ErrHelperCycle):
		// defense in depth: resolveHelpers checks first, so this is a cycle that appeared since
		return StoreResult{}, fmt.Errorf("%w: %w", ErrInvalid, err)
	case errors.Is(err, plugin.ErrContract):
		return StoreResult{}, fmt.Errorf("%w: contract: %w", ErrInvalid, err)
	case errors.Is(err, plugin.ErrInput):
		return StoreResult{}, fmt.Errorf("%w: body: %w", ErrInvalid, err)
	case err != nil:
		return StoreResult{}, fmt.Errorf("verify: %w", err)
	}
	res.Status, res.Version = out.Status, out.Version
	if len(out.BehaviorHash) >= 12 {
		res.Behavior = out.BehaviorHash[:12]
	}
	if err := s.addProvenance(ctx, in, key.Hash, res.Version); err != nil {
		return StoreResult{}, err
	}
	res.Served = s.served(ctx, key.Hash, lang, out.Version)
	s.embed(ctx, key.Hash, &res)
	return res, nil
}

// addProvenance records the request's provenance, if any, for the rendering
// (hash, lang, version) with source store.
func (s *Service) addProvenance(ctx context.Context, in StoreInput, hash string, version int) error {
	if in.Provenance == nil {
		return nil
	}
	if err := s.Catalog.AddProvenance(ctx, hash, in.Lang, version, *in.Provenance, "store"); err != nil {
		return fmt.Errorf("store provenance: %w", err)
	}
	return nil
}

// short12 returns the first 12 characters of a behavior hash.
func short12(h string) string {
	if len(h) > 12 {
		return h[:12]
	}
	return h
}

// served reports whether version is the one lookups return for hash in lang.
func (s *Service) served(ctx context.Context, hash, lang string, version int) bool {
	r, err := s.Catalog.VerifiedBody(ctx, hash, lang)
	return err == nil && r.Version == version
}

// embed embeds the function, which must have a verified rendering, unless it already has an embedding for the
// current model, and records the result on res. A failure is never an error.
func (s *Service) embed(ctx context.Context, hash string, res *StoreResult) {
	if s.Embed == nil {
		return
	}
	if has, err := s.Catalog.HasEmbedding(ctx, hash, s.Embed.Model()); err == nil && has {
		res.Embedded = true
		return
	}
	ectx, cancel := context.WithTimeout(ctx, embedTimeout)
	defer cancel()
	if err := catalog.EmbedFunction(ectx, s.Catalog, s.Embed, hash); err != nil {
		res.EmbedError = embedClass(err)
	} else {
		res.Embedded = true
	}
}

func embedClass(err error) string {
	switch {
	case errors.Is(err, catalog.ErrEmbedderTimeout):
		return "embedder timeout"
	case errors.Is(err, catalog.ErrEmbedder):
		return "embedder error"
	}
	return "internal error"
}

func capBytes(s string) string {
	if len(s) <= maxFailureBytes {
		return s
	}
	cut := maxFailureBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

var behaviorHashRE = regexp.MustCompile(`^[0-9a-f]{64}$`)

var keyRefRE = regexp.MustCompile(`^(?:[0-9a-f]{64}|.+@[0-9a-f]{12,64})$`)

// mapResolveError turns an ambiguous-key error into one wrapping ErrInvalid and
// returns any other error unchanged.
func mapResolveError(err error) error {
	if errors.Is(err, catalog.ErrAmbiguousKey) {
		return fmt.Errorf("%w: ambiguous key", ErrInvalid)
	}
	return err
}

// Get returns the served verified rendering in lang, the first that passed, with its newest 20 provenance records, for
// the function named by ref, either the full 64 hex hash or path@prefix, along with its
// path@12hex key. found is false when the function exists but has no
// verified rendering in lang. An unknown lang, a malformed or ambiguous ref
// wraps ErrInvalid and an unknown ref wraps catalog.ErrNotFound.
func (s *Service) Get(ctx context.Context, ref, lang string) (key string, info RenderingInfo, found bool, err error) {
	if _, err := s.language(lang); err != nil {
		return "", RenderingInfo{}, false, err
	}
	if !validKeyText(ref) || !keyRefRE.MatchString(ref) {
		return "", RenderingInfo{}, false, fmt.Errorf("%w: key must be 64 hex characters or path@hash-prefix", ErrInvalid)
	}
	hash, err := s.Catalog.ResolveKey(ctx, ref)
	if err != nil {
		return "", RenderingInfo{}, false, mapResolveError(err)
	}
	c, err := s.Catalog.Get(ctx, hash)
	if errors.Is(err, catalog.ErrNotFound) {
		return "", RenderingInfo{}, false, fmt.Errorf("get load contract %s: %w", hash, catalog.ErrMatchedMissing)
	}
	if err != nil {
		return "", RenderingInfo{}, false, fmt.Errorf("get load contract: %w", err)
	}
	k, err := c.Key()
	if err != nil {
		return "", RenderingInfo{}, false, fmt.Errorf("get derive key: %w", err)
	}
	k.Hash = hash
	r, err := s.Catalog.VerifiedBody(ctx, hash, lang)
	switch {
	case errors.Is(err, catalog.ErrNotFound):
		return k.String(), RenderingInfo{}, false, nil
	case err != nil:
		return "", RenderingInfo{}, false, fmt.Errorf("get load rendering: %w", err)
	}
	gi, err := s.renderingInfo(ctx, r)
	if err != nil {
		return "", RenderingInfo{}, false, fmt.Errorf("get load helpers: %w", err)
	}
	info = *gi
	info.Provenance, err = s.Catalog.ProvenanceOf(ctx, hash, lang, r.Version, maxProvenance)
	if err != nil {
		return "", RenderingInfo{}, false, fmt.Errorf("get load provenance: %w", err)
	}
	return k.String(), info, true, nil
}

// Vectors returns the stored suite for the function named by ref, either the
// full 64 hex hash or path@prefix, along with its path@12hex key. A malformed
// or ambiguous ref wraps ErrInvalid; an unknown ref or a function with no
// stored suite wraps catalog.ErrNotFound.
func (s *Service) Vectors(ctx context.Context, ref string) (key string, suite vector.Suite, err error) {
	if !validKeyText(ref) || !keyRefRE.MatchString(ref) {
		return "", nil, fmt.Errorf("%w: key must be 64 hex characters or path@hash-prefix", ErrInvalid)
	}
	hash, err := s.Catalog.ResolveKey(ctx, ref)
	if err != nil {
		return "", nil, mapResolveError(err)
	}
	c, err := s.Catalog.Get(ctx, hash)
	if errors.Is(err, catalog.ErrNotFound) {
		return "", nil, fmt.Errorf("vectors load contract %s: %w", hash, catalog.ErrMatchedMissing)
	}
	if err != nil {
		return "", nil, fmt.Errorf("vectors load contract: %w", err)
	}
	k, err := c.Key()
	if err != nil {
		return "", nil, fmt.Errorf("vectors derive key: %w", err)
	}
	k.Hash = hash
	suite, err = s.Catalog.Vectors(ctx, hash)
	if err != nil {
		return "", nil, fmt.Errorf("vectors load suite: %w", err)
	}
	return k.String(), suite, nil
}
