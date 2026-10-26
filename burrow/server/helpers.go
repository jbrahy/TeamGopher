package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/TeamGopher/burrow/catalog"
	"github.com/TeamGopher/burrow/contract"
	"github.com/TeamGopher/burrow/gate"
	"github.com/TeamGopher/burrow/plugin/gocode"
	"github.com/TeamGopher/burrow/plugin/langs"
	"github.com/TeamGopher/burrow/verify"
)

// ErrHelperPinStale marks a store whose helper pin is not the served bundle version of that helper. Callers map it to
// a conflict (409): look the helper up again and retry.
var ErrHelperPinStale = errors.New("helper pin is not the served version")

// HelperRef is one declared helper of a store request.
type HelperRef struct {
	Burrow string `json:"burrow"`
	Pin    string `json:"pin"`
}

// resolvedBundle is a store's checked closure.
type resolvedBundle struct {
	Pins    []catalog.HelperPin   // direct, sorted by hash
	Sources []gocode.HelperSource // the whole closure for GenerateBundle
	Version string                // the root's bundle version
	Refs    []HelperRef           // the declared pins, sorted by bundle id
}

// fn is one function of a store's closure as the catalog serves it.
type fn struct {
	hash, body, contentHash, behaviorHash string
	contract                              contract.Contract
	version                               int
	pins                                  []catalog.HelperPin // its own direct pins
	direct                                bool
	pin                                   string // the bundle version a parent's edge (or the request) stores for it
	servable                              bool
}

func invalidHelpers(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalid, fmt.Sprintf(format, args...))
}

func short(hash string) string {
	if len(hash) > 12 {
		return hash[:12]
	}
	return hash
}

// zeroVersion lets ParsePin check an id alone.
const zeroVersion = "bv1-0000000000000000000000000000000000000000000000000000000000000000"

// resolveHelpers checks refs against body and resolves them against the catalog, all read-only: ParsePin each,
// CheckHelperImports, no self pin, one version per function across the closure, a served closure, each pin equal to
// the helper's served bundle version (computed with gate.CheckClosure over its stored closure), no function-level
// cycle, and the caps. A request fault is ErrInvalid; a pin that is not served is ErrHelperPinStale.
func (s *Service) resolveHelpers(ctx context.Context, root contract.IntentKey, body []byte, refs []HelperRef) (resolvedBundle, error) {
	if len(refs) > gate.MaxDirectHelpers {
		return resolvedBundle{}, invalidHelpers("helpers has more than %d entries", gate.MaxDirectHelpers)
	}
	hashes := make([]string, len(refs))
	seen := map[string]bool{}
	for i, r := range refs {
		if _, err := gate.ParsePin(r.Burrow, zeroVersion); err != nil {
			return resolvedBundle{}, invalidHelpers("helpers[%d].burrow is malformed", i)
		}
		if _, err := gate.ParsePin(r.Burrow, r.Pin); err != nil {
			return resolvedBundle{}, invalidHelpers("helpers[%d].pin is malformed", i)
		}
		hashes[i] = r.Burrow[strings.LastIndexByte(r.Burrow, '@')+1:]
		if seen[hashes[i]] {
			return resolvedBundle{}, invalidHelpers("helpers[%d] is repeated", i)
		}
		seen[hashes[i]] = true
		if hashes[i] == root.Hash {
			return resolvedBundle{}, invalidHelpers("a function cannot be its own helper")
		}
	}
	if _, err := gocode.CheckHelperImports(body, hashes); err != nil {
		return resolvedBundle{}, fmt.Errorf("%w: body: %w", ErrInvalid, err)
	}
	stale := func(hash string) error {
		return fmt.Errorf("%w: helper %s is not the served version; look it up again", ErrHelperPinStale, short(hash))
	}

	// Gather every function of the closure once. A function reached at two rendering versions, or with two different
	// pins stored for it, is a version conflict.
	fns := map[string]*fn{}
	closures := make(map[string][]catalog.ClosureRow, len(refs))
	add := func(f *fn) error {
		if old := fns[f.hash]; old != nil {
			if old.version != f.version {
				return invalidHelpers("helper version conflict: %s is pinned at two versions", short(f.hash))
			}
			old.direct = old.direct || f.direct
			if old.pin == "" {
				old.pin = f.pin
			}
			return nil
		}
		fns[f.hash] = f
		return nil
	}
	order := make([]int, len(refs))
	for i := range order {
		order[i] = i
	}
	sort.Slice(order, func(a, b int) bool { return hashes[order[a]] < hashes[order[b]] })
	served := map[string]catalog.Rendering{}
	treePin := map[string]map[string]string{} // direct hash -> child hash -> the bundle version an edge in its tree stores
	for _, i := range order {
		h := hashes[i]
		r, err := s.Catalog.VerifiedBody(ctx, h, langs.Default)
		if errors.Is(err, catalog.ErrNotFound) {
			return resolvedBundle{}, stale(h)
		}
		if err != nil {
			return resolvedBundle{}, fmt.Errorf("store load helper: %w", err)
		}
		c, err := s.Catalog.Get(ctx, h)
		if err != nil {
			return resolvedBundle{}, fmt.Errorf("store load helper contract: %w", err)
		}
		if key, err := c.Key(); err != nil || gate.BundleID(key) != refs[i].Burrow {
			return resolvedBundle{}, invalidHelpers("helpers[%d].burrow is malformed", i)
		}
		rows, err := s.Catalog.ClosureOf(ctx, h, r.Version)
		if err != nil {
			return resolvedBundle{}, fmt.Errorf("store load helper closure: %w", err)
		}
		served[h], closures[h] = r, rows
		treePin[h] = map[string]string{}
		for _, p := range r.Helpers {
			treePin[h][p.Hash] = p.BundleVersion
		}
		for _, row := range rows {
			for _, p := range row.Pins {
				treePin[h][p.Hash] = p.BundleVersion
			}
		}
		if err := add(&fn{hash: h, body: r.Body, contentHash: r.ContentHash, behaviorHash: r.BehaviorHash, contract: c,
			version: r.Version, pins: r.Helpers, direct: true, pin: refs[i].Pin, servable: true}); err != nil {
			return resolvedBundle{}, err
		}
		for _, row := range rows {
			if err := add(&fn{hash: row.Hash, body: row.Body, contentHash: row.ContentHash, behaviorHash: row.BehaviorHash,
				contract: row.Contract, version: row.Version, pins: row.Pins, pin: edgePin(rows, r.Helpers, row.Hash),
				servable: row.Status == "verified" && row.Trusted && row.Lowest}); err != nil {
				return resolvedBundle{}, err
			}
		}
	}
	if fns[root.Hash] != nil {
		return resolvedBundle{}, invalidHelpers("helper cycle: the root function is reachable from its helpers")
	}
	for _, i := range order {
		h := hashes[i]
		for _, row := range closures[h] {
			if !fns[row.Hash].servable {
				return resolvedBundle{}, stale(row.Hash)
			}
		}
	}

	// Each pin must be the helper's served bundle version, computed over the helper's own stored closure.
	build := func(rows []catalog.ClosureRow, direct map[string]bool, edges map[string]string) []gate.Helper {
		out := make([]gate.Helper, 0, len(rows))
		for _, row := range rows {
			f := fns[row.Hash]
			h := gate.Helper{Key: contract.IntentKey{Path: contract.IntentPath(f.contract.Verb, f.contract.Object), Hash: f.hash},
				Contract: f.contract, Version: f.version, Body: f.body, ContentHash: f.contentHash, BehaviorHash: f.behaviorHash,
				Pin: f.pin, Direct: direct[f.hash]}
			if p, ok := edges[f.hash]; ok {
				h.Pin = p
			}
			for _, p := range f.pins {
				h.Requires = append(h.Requires, p.Hash)
			}
			out = append(out, h)
		}
		return out
	}
	for _, i := range order {
		h := hashes[i]
		r := served[h]
		var own []string
		directOfH := map[string]bool{}
		for _, p := range r.Helpers {
			own = append(own, p.Hash)
			directOfH[p.Hash] = true
		}
		v, err := gate.CheckClosure(h, r.Body, r.ContentHash, own, build(closures[h], directOfH, treePin[h]))
		if err != nil {
			// the stored closure does not hold together: catalog corruption, not a request fault
			return resolvedBundle{}, fmt.Errorf("store helper %s: %w: %v", short(h), gate.ErrCorruptRendering, err)
		}
		if v != refs[i].Pin {
			return resolvedBundle{}, stale(h)
		}
	}

	// The root: the union closure, the function-level cycle rule and the caps.
	union := make([]catalog.ClosureRow, 0, len(fns))
	directSet := map[string]bool{}
	for _, h := range hashes {
		directSet[h] = true
	}
	var all []string
	for h := range fns {
		all = append(all, h)
	}
	sort.Strings(all)
	for _, h := range all {
		union = append(union, catalog.ClosureRow{Hash: h})
	}
	sortedDirect := append([]string(nil), hashes...)
	sort.Strings(sortedDirect)
	helpers := build(union, directSet, nil)
	version, err := gate.CheckClosure(root.Hash, string(body), sha256Hex(body), sortedDirect, helpers)
	if err != nil {
		return resolvedBundle{}, invalidHelpers("%s", err)
	}
	if reaches, err := s.Catalog.ReachesFunction(ctx, sortedDirect, root.Hash); err != nil {
		return resolvedBundle{}, fmt.Errorf("store check helper cycle: %w", err)
	} else if reaches {
		return resolvedBundle{}, invalidHelpers("helper cycle: the root function is reachable from its helpers")
	}

	out := resolvedBundle{Version: version, Refs: append([]HelperRef(nil), refs...)}
	sort.Slice(out.Refs, func(a, b int) bool { return out.Refs[a].Burrow < out.Refs[b].Burrow })
	for _, h := range all {
		f := fns[h]
		out.Sources = append(out.Sources, gocode.HelperSource{Hash: h, Contract: f.contract, Body: []byte(f.body)})
	}
	for _, i := range order {
		f := fns[hashes[i]]
		out.Pins = append(out.Pins, catalog.HelperPin{Hash: f.hash, Version: f.version, ContentHash: f.contentHash, BundleVersion: refs[i].Pin})
	}
	return out, nil
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// edgePin returns the bundle version a parent's edge stores for child, searching the direct helper's own pins and the
// pins of the closure rows; empty when no edge names it.
func edgePin(rows []catalog.ClosureRow, direct []catalog.HelperPin, child string) string {
	for _, p := range direct {
		if p.Hash == child {
			return p.BundleVersion
		}
	}
	for _, r := range rows {
		for _, p := range r.Pins {
			if p.Hash == child {
				return p.BundleVersion
			}
		}
	}
	return ""
}

// withPins fills info.Helpers (the direct pins as bundle ids and bundle versions, sorted by id) and info.BundleVersion
// from the pins of the stored rendering r. A rendering without pins is left as it is.
func (s *Service) withPins(ctx context.Context, info *RenderingInfo, r catalog.Rendering) error {
	if len(r.Helpers) == 0 {
		return nil
	}
	deps := make([]gate.BundleDep, 0, len(r.Helpers))
	for _, p := range r.Helpers {
		c, err := s.Catalog.Get(ctx, p.Hash)
		if errors.Is(err, catalog.ErrNotFound) {
			// a pin whose function is gone: catalog corruption, never a not-found for the root
			return fmt.Errorf("helper %s of %s: %w: its function is missing", short(p.Hash), short(r.IntentHash), gate.ErrCorruptRendering)
		}
		if err != nil {
			return fmt.Errorf("load helper contract %s: %w", short(p.Hash), err)
		}
		k, err := c.Key()
		if err != nil {
			return fmt.Errorf("derive helper key %s: %w", short(p.Hash), err)
		}
		info.Helpers = append(info.Helpers, HelperRef{Burrow: gate.BundleID(k), Pin: p.BundleVersion})
		deps = append(deps, gate.BundleDep{Hash: p.Hash, Version: p.BundleVersion})
	}
	sort.Slice(info.Helpers, func(i, j int) bool { return info.Helpers[i].Burrow < info.Helpers[j].Burrow })
	v, err := gate.BundleVersionOf(r.ContentHash, deps)
	if err != nil {
		return fmt.Errorf("bundle version of %s: %w", short(r.IntentHash), err)
	}
	info.BundleVersion = v
	return nil
}

// renderingInfo describes a stored rendering, with its helper pins.
func (s *Service) renderingInfo(ctx context.Context, r catalog.Rendering) (*RenderingInfo, error) {
	info := renderingInfo(r)
	if err := s.withPins(ctx, info, r); err != nil {
		return nil, err
	}
	return info, nil
}

// ParseHelpers parses a helpers array as a store request carries it: absent, null and [] are no helpers; otherwise at
// most the closure's direct cap of objects with exactly the string fields burrow and pin, names exact and each once.
// What the ids and pins mean is resolveHelpers' to check.
func ParseHelpers(raw []byte) ([]HelperRef, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, nil
	}
	var entries []json.RawMessage
	if err := json.Unmarshal(raw, &entries); err != nil {
		return nil, errors.New("helpers must be an array of objects with burrow and pin")
	}
	if len(entries) > gate.MaxDirectHelpers {
		return nil, fmt.Errorf("helpers has more than %d entries", gate.MaxDirectHelpers)
	}
	var out []HelperRef
	for i, e := range entries {
		var f map[string]json.RawMessage
		if err := json.Unmarshal(e, &f); err != nil || f == nil {
			return nil, fmt.Errorf("helpers[%d] must be an object with burrow and pin", i)
		}
		if err := checkTopKeys(e, []string{"burrow", "pin"}); err != nil {
			return nil, fmt.Errorf("helpers[%d]: %v", i, err)
		}
		var ref HelperRef
		for _, fld := range []struct {
			name string
			dst  *string
		}{{"burrow", &ref.Burrow}, {"pin", &ref.Pin}} {
			v, ok := f[fld.name]
			if !ok || json.Unmarshal(v, fld.dst) != nil {
				return nil, fmt.Errorf("helpers[%d].%s is malformed", i, fld.name)
			}
		}
		out = append(out, ref)
	}
	return out, nil
}

// HelperOptions resolves refs for a Go body of the function root exactly as Store does (all read-only) and returns
// the verify options that build and store the bundle, with the bundle version the stored rendering will have.
func (s *Service) HelperOptions(ctx context.Context, root contract.IntentKey, body []byte, refs []HelperRef) (verify.Options, string, error) {
	b, err := s.resolveHelpers(ctx, root, body, refs)
	if err != nil {
		return verify.Options{}, "", err
	}
	return verify.Options{Helpers: b.Sources, Pins: b.Pins}, b.Version, nil
}
