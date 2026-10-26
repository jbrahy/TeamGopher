package server

import (
	"context"
	"errors"
	"fmt"

	"github.com/TeamGopher/burrow/catalog"
	"github.com/TeamGopher/burrow/contract"
	"github.com/TeamGopher/burrow/gate"
)

// GateSource implements gate.Source over the catalog (Go renderings, served-gated through VerifiedBody and Nearest).
// It lives in server because catalog cannot import gate: gate imports verify, which imports catalog.
type GateSource struct {
	Store *catalog.Store
	// Embed is nil when no embedder is configured (Nearest then returns gate.ErrNoEmbedder). Leave the interface
	// itself nil: a typed nil pointer stored here is not nil and Nearest calls its methods.
	Embed catalog.Embedder
}

// Exact returns the stored function with this intent hash, or nil when none is stored.
func (g GateSource) Exact(ctx context.Context, hash string) (*gate.Candidate, error) {
	c, err := g.Store.Get(ctx, hash)
	if errors.Is(err, catalog.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return candidate(c, hash)
}

// candidate builds a gate candidate from a stored contract, refusing one whose key is not the hash it is stored under.
func candidate(c contract.Contract, hash string) (*gate.Candidate, error) {
	key, err := c.Key()
	if err != nil {
		return nil, fmt.Errorf("stored contract %s: %w", hash, err)
	}
	if key.Hash != hash {
		return nil, fmt.Errorf("stored contract %s has key hash %s", hash, key.Hash)
	}
	return &gate.Candidate{Key: key, Contract: c}, nil
}

// Nearest embeds want's canonical form as a query and returns up to k functions with a served Go rendering nearest
// to it (functions served only in another language are never nominated). It
// returns gate.ErrNoEmbedder when Embed is nil; embedder errors are returned.
func (g GateSource) Nearest(ctx context.Context, want contract.Contract, k int) ([]gate.Candidate, error) {
	if g.Embed == nil {
		return nil, gate.ErrNoEmbedder
	}
	text, err := want.Canonical()
	if err != nil {
		return nil, fmt.Errorf("gate nearest canonical: %w", err)
	}
	vec, err := g.Embed.Embed(ctx, text, catalog.RoleQuery)
	if err != nil {
		return nil, fmt.Errorf("gate nearest embed: %w", err)
	}
	matches, err := g.Store.NearestLang(ctx, vec, k, g.Embed.Model(), "go", want.Verb, want.Object)
	if err != nil {
		return nil, err
	}
	out := make([]gate.Candidate, 0, len(matches))
	for _, m := range matches {
		c, err := g.Store.Get(ctx, m.Key.Hash)
		if errors.Is(err, catalog.ErrNotFound) {
			return nil, fmt.Errorf("gate nearest %s: %w", m.Key.Hash, catalog.ErrMatchedMissing)
		}
		if err != nil {
			return nil, err
		}
		cand, err := candidate(c, m.Key.Hash)
		if err != nil {
			return nil, err
		}
		out = append(out, *cand)
	}
	return out, nil
}

// Served returns the served Go rendering (the lowest verified version under a trusted suite) with the closure of its
// helpers, or nil when there is none or any function of the closure is not itself served. Candidate and retired renderings and bodies under an unconfirmed model suite are never returned.
func (g GateSource) Served(ctx context.Context, hash string) (*gate.Served, error) {
	r, err := g.Store.VerifiedBody(ctx, hash, "go")
	if errors.Is(err, catalog.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if r.VerifiedAt == nil {
		return nil, fmt.Errorf("served rendering %s v%d has no verified_at", hash, r.Version)
	}
	served := &gate.Served{Version: r.Version, Body: r.Body, ContentHash: r.ContentHash, BehaviorHash: r.BehaviorHash,
		VerifiedAt: r.VerifiedAt.UTC()}
	if len(r.Helpers) == 0 {
		return served, nil
	}
	rows, err := g.Store.ClosureOf(ctx, hash, r.Version)
	if err != nil {
		return nil, err
	}
	// The root is served only when every function of its closure is: a verified rendering that is the lowest verified
	// version of its function under a trusted suite.
	for _, row := range rows {
		if row.Status != "verified" || !row.Trusted || !row.Lowest {
			return nil, nil
		}
	}
	// Integrity: every helper's contract is the one its hash names, and every edge to a helper (the root's and each
	// row's) agrees with the others and with the row it points to. Anything else is catalog corruption.
	corrupt := func(format string, args ...any) error {
		return fmt.Errorf("served %s v%d: %w: %s", hash, r.Version, gate.ErrCorruptRendering, fmt.Sprintf(format, args...))
	}
	byHash := make(map[string]catalog.ClosureRow, len(rows))
	for _, row := range rows {
		k, err := row.Contract.Key()
		if err != nil || k.Hash != row.Hash {
			return nil, corrupt("helper %s has a contract that is not its intent key", row.Hash[:12])
		}
		byHash[row.Hash] = row
	}
	direct := make(map[string]bool, len(r.Helpers))
	edge := make(map[string]catalog.HelperPin, len(rows))
	note := func(p catalog.HelperPin) error {
		if old, ok := edge[p.Hash]; ok && old != p {
			return corrupt("edges to helper %s disagree", p.Hash[:12])
		}
		edge[p.Hash] = p
		return nil
	}
	for _, p := range r.Helpers {
		direct[p.Hash] = true
		if err := note(p); err != nil {
			return nil, err
		}
	}
	for _, row := range rows {
		for _, p := range row.Pins {
			if err := note(p); err != nil {
				return nil, err
			}
		}
	}
	for h, p := range edge {
		row, ok := byHash[h]
		if !ok || row.Version != p.Version || row.ContentHash != p.ContentHash {
			return nil, corrupt("an edge to helper %s does not match its rendering", h[:12])
		}
	}
	for _, row := range rows {
		h := gate.Helper{Key: contract.IntentKey{Path: contract.IntentPath(row.Contract.Verb, row.Contract.Object), Hash: row.Hash},
			Contract: row.Contract, Version: row.Version, Body: row.Body, ContentHash: row.ContentHash,
			BehaviorHash: row.BehaviorHash, Pin: edge[row.Hash].BundleVersion, Direct: direct[row.Hash]}
		for _, p := range row.Pins {
			h.Requires = append(h.Requires, p.Hash)
		}
		served.Helpers = append(served.Helpers, h)
	}
	return served, nil
}

// AwaitingConfirmation reports whether a Go body waits for its model suite to be confirmed. The body itself is never
// read out of the catalog's answer.
func (g GateSource) AwaitingConfirmation(ctx context.Context, hash string) (bool, error) {
	_, err := g.Store.PendingBody(ctx, hash, "go")
	if errors.Is(err, catalog.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}
