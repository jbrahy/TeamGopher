package main

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/TeamGopher/burrow/catalog"
	"github.com/TeamGopher/burrow/contract"
	"github.com/TeamGopher/burrow/gate"
	"github.com/TeamGopher/burrow/plugin/langs"
	"github.com/TeamGopher/burrow/server"
)

// notServedError reports that a function has no served Go rendering; it exits with exitMiss.
type notServedError struct{ key string }

func (e *notServedError) Error() string { return "no served go rendering for " + e.key }

// errBundleCorrupt is all the operator is told about a closure that fails its integrity checks; the details stay in the
// catalog.
var errBundleCorrupt = errors.New("the stored closure fails its integrity checks")

// bundleOutput prints the closure of the served Go rendering of ref as an indented tree, one line per function:
// "<depth> <key> v<rendering version> <bundle version>", the root first at depth 0, then each helper once at its
// longest depth in hash order, and a last line "pinned_by <n>", the number of live renderings that pin a rendering of
// the function. A closure that is not fully served ends with "closure_not_served"; one that fails an integrity check
// is an error and prints no tree. It is the operator's view before a retire or a suite change.
func bundleOutput(ctx context.Context, st *catalog.Store, ref string) (string, error) {
	return bundleOutputWith(ctx, st, ref, server.GateSource{Store: st}.Served)
}

// bundleOutputWith is bundleOutput with the loader of the served closure given, which tests replace.
func bundleOutputWith(ctx context.Context, st *catalog.Store, ref string, load func(ctx context.Context, hash string) (*gate.Served, error)) (string, error) {
	key, _, err := resolveKey(ctx, st, ref)
	if err != nil {
		return "", err
	}
	r, err := st.VerifiedBody(ctx, key.Hash, langs.Default)
	if errors.Is(err, catalog.ErrNotFound) {
		return "", &notServedError{key: key.String()}
	}
	if err != nil {
		return "", err
	}
	rootVersion, err := bundleVersionOfPins(r.ContentHash, r.Helpers)
	if err != nil {
		return "", err
	}
	unserved := false
	if len(r.Helpers) > 0 {
		// The same checks the gate makes before it runs a bundle. A closure that is not fully served is a normal
		// state the operator wants to see, so it is printed and marked; one that fails an integrity check is not.
		served, err := load(ctx, key.Hash)
		if err != nil {
			if errors.Is(err, gate.ErrCorruptRendering) {
				return "", fmt.Errorf("%s: %w", key, errBundleCorrupt)
			}
			return "", err // a database or timeout failure is reported as itself
		}
		if served != nil {
			var direct []string
			for _, h := range served.Helpers {
				if h.Direct {
					direct = append(direct, h.Key.Hash)
				}
			}
			if _, err := gate.CheckClosure(key.Hash, served.Body, served.ContentHash, direct, served.Helpers); err != nil {
				return "", fmt.Errorf("%s: %w", key, errBundleCorrupt)
			}
		}
		unserved = served == nil
	}
	var b strings.Builder
	line := func(depth int, k contract.IntentKey, version int, bv string) {
		fmt.Fprintf(&b, "%s%d %s v%d %s\n", strings.Repeat("  ", depth), depth, k.String(), version, bv)
	}
	line(0, key, r.Version, rootVersion)
	if len(r.Helpers) > 0 {
		rows, err := st.ClosureOf(ctx, key.Hash, r.Version)
		if err != nil {
			return "", err
		}
		for _, row := range rows {
			bv, err := bundleVersionOfPins(row.ContentHash, row.Pins)
			if err != nil {
				return "", err
			}
			line(row.Depth, contract.IntentKey{Path: contract.IntentPath(row.Contract.Verb, row.Contract.Object), Hash: row.Hash}, row.Version, bv)
		}
	}
	n, err := st.PinnedBy(ctx, key.Hash)
	if err != nil {
		return "", err
	}
	fmt.Fprintf(&b, "pinned_by %d\n", n)
	if unserved {
		b.WriteString("closure_not_served\n")
	}
	return b.String(), nil
}

// bundleVersionOfPins is the bundle version of a rendering with the given content hash and direct pins.
func bundleVersionOfPins(contentHash string, pins []catalog.HelperPin) (string, error) {
	deps := make([]gate.BundleDep, len(pins))
	for i, p := range pins {
		deps[i] = gate.BundleDep{Hash: p.Hash, Version: p.BundleVersion}
	}
	return gate.BundleVersionOf(contentHash, deps)
}
