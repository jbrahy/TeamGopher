package catalog

import (
	"context"
	"errors"
	"fmt"

	"github.com/TeamGopher/burrow/contract"
)

// lookupCandidates is how many nearest neighbours Lookup offers the Verifier.
const lookupCandidates = 3

// ErrMatchedMissing marks a function that a lookup matched but could not load
// afterwards. It is an internal inconsistency, not a missing key, and must not
// be reported as not found.
var ErrMatchedMissing = errors.New("matched function missing")

// Verifier decides whether a stored candidate satisfies a wanted contract.
type Verifier interface {
	// Verify reports whether candidate satisfies want, trait by trait.
	Verify(ctx context.Context, want, candidate contract.Contract) (bool, error)
}

// Outcome says how a Lookup was resolved.
type Outcome int

// Lookup outcomes. The zero Outcome is deliberately none of them, so an
// unset Result is never mistaken for a hit.
const (
	// OutcomeExact means the wanted intent key is already in the catalog.
	OutcomeExact Outcome = iota + 1
	// OutcomeVerified means a near neighbour was verified to satisfy the contract.
	OutcomeVerified
	// OutcomeNone means nothing in the catalog satisfies the contract.
	OutcomeNone
)

// String returns the lowercase name of the outcome.
func (o Outcome) String() string {
	switch o {
	case OutcomeExact:
		return "exact"
	case OutcomeVerified:
		return "verified"
	case OutcomeNone:
		return "none"
	}
	return fmt.Sprintf("outcome(%d)", int(o))
}

// Result is the answer to a Lookup. Key is set for OutcomeExact and
// OutcomeVerified. Considered lists the candidates the Verifier was asked
// about, in nearest-first order. Considered is nil when no candidates were
// checked.
type Result struct {
	Outcome    Outcome
	Key        contract.IntentKey
	Considered []contract.IntentKey
}

// Lookup finds an existing function for want: an exact intent key hit, else
// the first of the 3 nearest embeddings that v verifies, else OutcomeNone.
// The exact path never calls e.Embed or v.Verify. A non-nil e with an invalid model name
// is rejected before the store is touched. Any error from the store, e or v is
// returned, never treated as "no match".
func (s *Store) Lookup(ctx context.Context, e Embedder, v Verifier, want contract.Contract) (Result, error) {
	if e != nil {
		if err := validateModel(e.Model()); err != nil {
			return Result{}, fmt.Errorf("lookup embedder: %w", err)
		}
	}
	key, err := want.Key()
	if err != nil {
		return Result{}, fmt.Errorf("lookup key: %w", err)
	}
	_, err = s.Get(ctx, key.Hash)
	switch {
	case err == nil:
		return Result{Outcome: OutcomeExact, Key: key}, nil
	case !errors.Is(err, ErrNotFound):
		return Result{}, fmt.Errorf("lookup exact %s: %w", key.Hash, err)
	}

	if e == nil {
		return Result{}, errors.New("lookup: embedder is nil")
	}
	if v == nil {
		return Result{}, errors.New("lookup: verifier is nil")
	}
	text, err := want.Canonical()
	if err != nil {
		return Result{}, fmt.Errorf("lookup canonical: %w", err)
	}
	vec, err := e.Embed(ctx, text, RoleQuery)
	if err != nil {
		return Result{}, fmt.Errorf("lookup embed: %w", err)
	}
	matches, err := s.Nearest(ctx, vec, lookupCandidates, e.Model())
	if err != nil {
		return Result{}, fmt.Errorf("lookup nearest: %w", err)
	}

	res := Result{Outcome: OutcomeNone}
	for _, m := range matches {
		cand, err := s.Get(ctx, m.Key.Hash)
		if errors.Is(err, ErrNotFound) {
			return Result{}, fmt.Errorf("lookup candidate %s: %w", m.Key.Hash, ErrMatchedMissing)
		}
		if err != nil {
			return Result{}, fmt.Errorf("lookup candidate %s: %w", m.Key.Hash, err)
		}
		res.Considered = append(res.Considered, m.Key)
		ok, err := v.Verify(ctx, want, cand)
		if err != nil {
			return Result{}, fmt.Errorf("lookup verify %s: %w", m.Key.Hash, err)
		}
		if ok {
			res.Outcome, res.Key = OutcomeVerified, m.Key
			return res, nil
		}
	}
	return res, nil
}
