package catalog

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/TeamGopher/burrow/contract"
)

// HelperPin is one direct pin of a rendering.
type HelperPin struct {
	Hash          string
	Version       int
	ContentHash   string
	BundleVersion string
}

// ClosureRow is one rendering of a closure with what servability needs.
type ClosureRow struct {
	Hash, Body, ContentHash, BehaviorHash, Status string
	Contract                                      contract.Contract
	Version, Depth                                int
	Trusted, Lowest                               bool        // suite trusted; lowest verified version of its function
	Pins                                          []HelperPin // its own direct pins
}

var (
	// ErrHelperChanged is returned by PutRendering when a pinned helper is no longer the served rendering it was.
	ErrHelperChanged = errors.New("a helper changed during verification")
	// ErrHelperCycle is returned by PutRendering when the pins would close a cycle between functions.
	ErrHelperCycle = errors.New("helper cycle")
	// ErrPinnedHelper is returned when retiring a rendering that a live rendering pins.
	ErrPinnedHelper = errors.New("rendering is pinned as a helper")
)

// MaxClosureDepth is gate.MaxDepth, repeated because gate imports this package; a gate test keeps them equal.
// ClosureOf walks one level further so an over-deep closure is visible.
const MaxClosureDepth = 4

// pinSelectSQL reads the direct pins of one rendering, sorted by helper hash.
const pinSelectSQL = `select helper_hash, helper_version, helper_content_hash, helper_bundle_version
	from rendering_helpers where intent_hash = $1 and lang = $2 and version = $3 order by helper_hash`

type queryer interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// pinsOf returns the direct pins of one rendering, or nil when it has none.
func pinsOf(ctx context.Context, q queryer, hash, lang string, version int) ([]HelperPin, error) {
	rows, err := q.Query(ctx, pinSelectSQL, hash, lang, version)
	if err != nil {
		return nil, fmt.Errorf("select helper pins: %w", err)
	}
	defer rows.Close()
	var pins []HelperPin
	for rows.Next() {
		var p HelperPin
		if err := rows.Scan(&p.Hash, &p.Version, &p.ContentHash, &p.BundleVersion); err != nil {
			return nil, fmt.Errorf("scan helper pin: %w", err)
		}
		pins = append(pins, p)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read helper pins: %w", err)
	}
	return pins, nil
}

var bundleVersionRE = regexp.MustCompile(`^bv1-[0-9a-f]{64}$`)

// validatePins checks the pins of a rendering of hash in lang and returns them sorted by hash.
func validatePins(hash, lang string, pins []HelperPin) ([]HelperPin, error) {
	if len(pins) == 0 {
		return nil, nil
	}
	if lang != "go" {
		return nil, errors.New("helpers require lang go")
	}
	out := append([]HelperPin(nil), pins...)
	sort.Slice(out, func(i, j int) bool { return out[i].Hash < out[j].Hash })
	for i, p := range out {
		switch {
		case !hexHashRE.MatchString(p.Hash):
			return nil, fmt.Errorf("helper %d: hash must be 64 lowercase hex characters", i)
		case p.Hash == hash:
			return nil, errors.New("a function cannot be its own helper")
		case i > 0 && p.Hash == out[i-1].Hash:
			return nil, fmt.Errorf("helper %s is pinned twice", p.Hash[:12])
		case p.Version < 1:
			return nil, fmt.Errorf("helper %s: version must be positive", p.Hash[:12])
		case !hexHashRE.MatchString(p.ContentHash):
			return nil, fmt.Errorf("helper %s: content hash must be 64 lowercase hex characters", p.Hash[:12])
		case !bundleVersionRE.MatchString(p.BundleVersion):
			return nil, fmt.Errorf("helper %s: bundle version is malformed", p.Hash[:12])
		}
	}
	return out, nil
}

// checkPinsInTx locks and verifies every pin and the function-level cycle rule inside tx, which must hold the
// helpers advisory lock. A pin must name the lowest verified Go rendering of its function under a trusted suite,
// with the pinned content hash.
func checkPinsInTx(ctx context.Context, tx pgx.Tx, root string, pins []HelperPin) error {
	for _, p := range pins {
		// Share lock on the function row, which a retire holds exclusively (lockFunction) while it checks for pins
		// and updates, so the two cannot interleave. pins are sorted by hash, so concurrent stores lock in one order.
		var locked int
		if err := tx.QueryRow(ctx, `select 1 from functions where intent_hash = $1 for share`, p.Hash).Scan(&locked); errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("helper %s: %w", p.Hash[:12], ErrHelperChanged)
		} else if err != nil {
			return fmt.Errorf("lock helper function %s: %w", p.Hash[:12], err)
		}
		var content string
		err := tx.QueryRow(ctx,
			`select r.content_hash from renderings r
			 where r.intent_hash = $1 and r.lang = 'go' and r.version = $2 and r.status = 'verified'
			   and `+fmt.Sprintf(servedSQL, "r")+`
			   and r.version = (select min(m.version) from renderings m
			                    where m.intent_hash = r.intent_hash and m.lang = r.lang and m.status = 'verified')
			 for share of r`, p.Hash, p.Version).Scan(&content)
		if errors.Is(err, pgx.ErrNoRows) || err == nil && content != p.ContentHash {
			return fmt.Errorf("helper %s: %w", p.Hash[:12], ErrHelperChanged)
		}
		if err != nil {
			return fmt.Errorf("lock helper %s: %w", p.Hash[:12], err)
		}
	}
	from := make([]string, len(pins))
	for i, p := range pins {
		from[i] = p.Hash
	}
	reaches, err := reachesFunction(ctx, tx, from, root)
	if err != nil {
		return err
	}
	if reaches {
		return fmt.Errorf("%s: %w", root[:12], ErrHelperCycle)
	}
	return nil
}

func insertPins(ctx context.Context, tx pgx.Tx, hash, lang string, version int, pins []HelperPin) error {
	for _, p := range pins {
		if _, err := tx.Exec(ctx,
			`insert into rendering_helpers (intent_hash, lang, version, helper_hash, helper_lang, helper_version,
			                                helper_content_hash, helper_bundle_version)
			 values ($1, $2, $3, $4, 'go', $5, $6, $7)`,
			hash, lang, version, p.Hash, p.Version, p.ContentHash, p.BundleVersion); err != nil {
			return fmt.Errorf("insert helper pin: %w", err)
		}
	}
	return nil
}

// closureSQL walks the pins from $1 (hash) and $2 (version) to depth $3.
const closureTemplate = `with recursive walk(h, v, depth) as (
		     select helper_hash, helper_version, 1 from rendering_helpers
		      where intent_hash = $1 and lang = 'go' and version = $2
		     union all
		     select p.helper_hash, p.helper_version, w.depth + 1
		       from walk w join rendering_helpers p on p.intent_hash = w.h and p.lang = 'go' and p.version = w.v
		      where w.depth < $3
		 ), deepest as (select h, v, max(depth) as depth from walk group by h, v)
		 select r.intent_hash, r.version, r.body, r.content_hash, r.behavior_hash, r.status, f.contract, d.depth,
		        __served__,
		        coalesce(r.version = (select min(m.version) from renderings m
		                              where m.intent_hash = r.intent_hash and m.lang = r.lang and m.status = 'verified'), false)
		 from deepest d
		 join renderings r on r.intent_hash = d.h and r.lang = 'go' and r.version = d.v
		 join functions f on f.intent_hash = r.intent_hash
		 order by d.depth, r.intent_hash, r.version`

var closureSQL = strings.ReplaceAll(closureTemplate, "__served__", fmt.Sprintf(servedSQL, "r"))

// ClosureOf returns every rendering reachable from (hash, "go", version) through rendering_helpers, each once, with
// depth (the longest path from the root, 1 for direct). It walks at most MaxDepth+1 levels so an over-deep closure
// is visible to the caller.
func (s *Store) ClosureOf(ctx context.Context, hash string, version int) ([]ClosureRow, error) {
	if err := validateHash(hash); err != nil {
		return nil, fmt.Errorf("closure of: %w", err)
	}
	rows, err := s.pool.Query(ctx, closureSQL, hash, version, MaxClosureDepth+1)
	if err != nil {
		return nil, fmt.Errorf("select closure: %w", err)
	}
	defer rows.Close()
	var out []ClosureRow
	for rows.Next() {
		var c ClosureRow
		var raw []byte
		if err := rows.Scan(&c.Hash, &c.Version, &c.Body, &c.ContentHash, &c.BehaviorHash, &c.Status, &raw, &c.Depth,
			&c.Trusted, &c.Lowest); err != nil {
			return nil, fmt.Errorf("scan closure row: %w", err)
		}
		if err := json.Unmarshal(raw, &c.Contract); err != nil {
			return nil, fmt.Errorf("decode stored contract: %w", err)
		}
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read closure: %w", err)
	}
	rows.Close()
	for i := range out {
		if out[i].Pins, err = pinsOf(ctx, s.pool, out[i].Hash, "go", out[i].Version); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// ReachesFunction reports whether function target is reachable from any of the given functions (or is one of them)
// through the pins of any non-retired rendering: the function-level cycle rule.
func (s *Store) ReachesFunction(ctx context.Context, from []string, target string) (bool, error) {
	return reachesFunction(ctx, s.pool, from, target)
}

// reachSQL walks the pins of non-retired renderings from the functions $1 and asks whether $2 is reached.
const reachSQL = `with recursive reach(h) as (
		     select unnest($1::text[]::bpchar[])
		     union
		     select p.helper_hash from reach
		       join rendering_helpers p on p.intent_hash = reach.h
		       join renderings r on r.intent_hash = p.intent_hash and r.lang = p.lang and r.version = p.version
		      where r.status <> 'retired'
		 )
		 select exists (select 1 from reach where h = $2::bpchar)`

func reachesFunction(ctx context.Context, q queryer, from []string, target string) (bool, error) {
	if err := validateHash(target); err != nil {
		return false, fmt.Errorf("reaches function: %w", err)
	}
	for _, h := range from {
		if err := validateHash(h); err != nil {
			return false, fmt.Errorf("reaches function: %w", err)
		}
	}
	var reaches bool
	err := q.QueryRow(ctx, reachSQL, from, target).Scan(&reaches)
	if err != nil {
		return false, fmt.Errorf("select reachability: %w", err)
	}
	return reaches, nil
}

// PinnedBy counts non-retired renderings that pin a rendering of hash.
func (s *Store) PinnedBy(ctx context.Context, hash string) (int, error) {
	if err := validateHash(hash); err != nil {
		return 0, fmt.Errorf("pinned by: %w", err)
	}
	var n int
	err := s.pool.QueryRow(ctx,
		`select count(*) from rendering_helpers h
		 join renderings r on r.intent_hash = h.intent_hash and r.lang = h.lang and r.version = h.version
		 where h.helper_hash = $1 and r.status <> 'retired'`, hash).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("count pinners: %w", err)
	}
	return n, nil
}

// pinnedAmong reports whether a non-retired rendering pins a verified or candidate rendering of hash, the ones a
// retire would change.
func pinnedAmong(ctx context.Context, tx pgx.Tx, hash string) (bool, error) {
	var pinned bool
	err := tx.QueryRow(ctx,
		`select exists (
		     select 1 from rendering_helpers h
		     join renderings p on p.intent_hash = h.intent_hash and p.lang = h.lang and p.version = h.version
		     join renderings t on t.intent_hash = h.helper_hash and t.lang = h.helper_lang and t.version = h.helper_version
		     where t.intent_hash = $1 and t.status in ('verified','candidate') and p.status <> 'retired')`, hash).Scan(&pinned)
	if err != nil {
		return false, fmt.Errorf("select pinned renderings: %w", err)
	}
	return pinned, nil
}
