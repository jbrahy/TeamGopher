package browse

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/TeamGopher/burrow/contract"
	"github.com/TeamGopher/burrow/gate"
)

// FunctionRow is one function in the list: its key and the status counts of its renderings.
type FunctionRow struct {
	Key       string
	Hash      string
	Path      string
	Verb      string
	Object    string
	Langs     []string
	Verified  int
	Candidate int
	Retired   int
}

// FunctionPage is one page of functions in intent path, then hash, order.
type FunctionPage struct {
	Search   string
	Page     int
	PageSize int
	Total    int64
	HasNext  bool
	Rows     []FunctionRow
}

// likeEscape escapes the characters LIKE treats as wildcards, for use with ESCAPE '\'.
func likeEscape(s string) string {
	return strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(s)
}

// Functions lists functions whose intent path, verb or object contains search (case-insensitive, wildcards are
// literal) or whose hash starts with it; an empty search lists all. Page is 1 based; the page size is
// DefaultPageSize.
func (b *Browser) Functions(ctx context.Context, search string, page int) (FunctionPage, error) {
	if len(search) > maxSearchLen {
		return FunctionPage{}, fmt.Errorf("%w: search is longer than %d bytes", ErrBadRequest, maxSearchLen)
	}
	page, size := clampPage(page, DefaultPageSize)
	out := FunctionPage{Search: search, Page: page, PageSize: size}
	esc := likeEscape(search)
	const where = ` where $1 = '' or f.intent_path ilike '%' || $2 || '%' escape '\'
		or f.contract->>'verb' ilike '%' || $2 || '%' escape '\'
		or f.contract->>'object' ilike '%' || $2 || '%' escape '\'
		or f.intent_hash::text like lower($2) || '%' escape '\'`
	err := b.inTx(ctx, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `select count(*) from functions f`+where, search, esc).Scan(&out.Total); err != nil {
			return fmt.Errorf("count functions: %w", err)
		}
		rows, err := tx.Query(ctx, `select f.intent_hash::text, f.intent_path, coalesce(f.contract->>'verb',''), coalesce(f.contract->>'object',''),
			coalesce(array(select distinct r.lang from renderings r where r.intent_hash = f.intent_hash order by 1), '{}'),
			(select count(*) from renderings r where r.intent_hash = f.intent_hash and r.status = 'verified'),
			(select count(*) from renderings r where r.intent_hash = f.intent_hash and r.status = 'candidate'),
			(select count(*) from renderings r where r.intent_hash = f.intent_hash and r.status = 'retired')
			from functions f`+where+` order by f.intent_path, f.intent_hash limit $3 offset $4`, search, esc, size+1, (page-1)*size)
		if err != nil {
			return fmt.Errorf("select functions: %w", err)
		}
		defer rows.Close()
		for rows.Next() {
			var r FunctionRow
			if err := rows.Scan(&r.Hash, &r.Path, &r.Verb, &r.Object, &r.Langs, &r.Verified, &r.Candidate, &r.Retired); err != nil {
				return fmt.Errorf("scan function: %w", err)
			}
			if len(out.Rows) == size {
				out.HasNext = true
				break
			}
			r.Key = contract.IntentKey{Path: r.Path, Hash: r.Hash}.String()
			out.Rows = append(out.Rows, r)
		}
		return rows.Err()
	})
	return out, err
}

// Suite is the stored test suite of a function, vectors as stored JSON text.
type Suite struct {
	Present          bool
	Vectors          string
	VectorsTruncated bool
	Source           string
	Proposer         string
	ConfirmedAt      *time.Time
	ConfirmedBy      string
	CreatedAt        time.Time
}

// Pin is one direct helper pin of a rendering.
type Pin struct {
	Key           string
	Hash          string
	Version       int
	ContentHash   string
	BundleVersion string
}

// Provenance is one provenance row of a rendering.
type Provenance struct {
	Project, RunID, LeafID, Source string
	RecordedAt                     time.Time
}

// Rendering is one stored rendering with its body as stored.
type Rendering struct {
	Lang          string
	Version       int
	Status        string
	Body          string
	BodyTruncated bool
	ContentHash   string
	BehaviorHash  string
	VerifiedAt    *time.Time
	CreatedAt     time.Time
	BundleVersion string // Go renderings only
	Pins          []Pin
	Provenance    []Provenance
}

// Node is one function of the bundle tree of the served Go rendering, as `burrow bundle` prints it.
type Node struct {
	Depth         int
	Key           string
	Version       int
	BundleVersion string
}

// FunctionDetail is everything stored about one function.
type FunctionDetail struct {
	Key           string
	Hash          string
	Path          string
	Contract      string // the stored JSON
	CreatedAt     time.Time
	Embedding     string // "none" or the dimension and model, never the vector
	Suite         Suite
	Renderings    []Rendering
	Tree          []Node
	TreeTruncated bool
	PinnedBy      int
}

var keySuffixRE = regexp.MustCompile(`^[0-9a-f]{12,64}$`)

const (
	maxTreeDepth = 5 // gate.MaxDepth + 1, so an over-deep closure is visible
	maxTreeNodes = 64
)

// FunctionDetail returns the function named by key ("<intent path>@<12 to 64 hex>"), or ErrNotFound.
func (b *Browser) FunctionDetail(ctx context.Context, key string) (FunctionDetail, error) {
	at := strings.LastIndexByte(key, '@')
	if at < 1 || len(key) > 600 || !keySuffixRE.MatchString(key[at+1:]) {
		return FunctionDetail{}, ErrNotFound
	}
	path, suffix := key[:at], key[at+1:]
	var d FunctionDetail
	err := b.inTx(ctx, func(tx pgx.Tx) error {
		var dims *int
		var model *string
		rows, err := tx.Query(ctx, `select intent_hash::text, intent_path, left(contract::text, $3), created_at, embedding_model, vector_dims(embedding)
			from functions where intent_path = $1 and intent_hash::text like $2 || '%' limit 2`, path, suffix, RowCellLimit)
		if err != nil {
			return fmt.Errorf("select function: %w", err)
		}
		n := 0
		for rows.Next() {
			n++
			if n == 1 {
				if err := rows.Scan(&d.Hash, &d.Path, &d.Contract, &d.CreatedAt, &model, &dims); err != nil {
					rows.Close()
					return fmt.Errorf("scan function: %w", err)
				}
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		if n != 1 {
			return ErrNotFound
		}
		d.Key = contract.IntentKey{Path: d.Path, Hash: d.Hash}.String()
		d.Embedding = "none"
		if dims != nil {
			d.Embedding = fmt.Sprintf("%d dimensions", *dims)
			if model != nil {
				d.Embedding += " (" + *model + ")"
			}
		}
		if err := loadSuite(ctx, tx, &d); err != nil {
			return err
		}
		if err := loadRenderings(ctx, tx, &d); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `select count(*) from rendering_helpers h
			join renderings r on r.intent_hash = h.intent_hash and r.lang = h.lang and r.version = h.version
			where h.helper_hash = $1 and r.status <> 'retired'`, d.Hash).Scan(&d.PinnedBy); err != nil {
			return fmt.Errorf("count pinners: %w", err)
		}
		return loadTree(ctx, tx, &d)
	})
	return d, err
}

func loadSuite(ctx context.Context, tx pgx.Tx, d *FunctionDetail) error {
	var proposer, by *string
	var vectors string
	var trunc bool
	err := tx.QueryRow(ctx, `select left(vectors::text, $2), length(vectors::text) > $2, source, proposer, confirmed_at, confirmed_by, created_at
		from test_vectors where intent_hash = $1`, d.Hash, RowCellLimit).
		Scan(&vectors, &trunc, &d.Suite.Source, &proposer, &d.Suite.ConfirmedAt, &by, &d.Suite.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("select suite: %w", err)
	}
	d.Suite.Present, d.Suite.Vectors, d.Suite.VectorsTruncated = true, vectors, trunc
	if proposer != nil {
		d.Suite.Proposer = *proposer
	}
	if by != nil {
		d.Suite.ConfirmedBy = *by
	}
	return nil
}

func loadPins(ctx context.Context, tx pgx.Tx, hash, lang string, version int) ([]Pin, error) {
	rows, err := tx.Query(ctx, `select p.helper_hash::text, f.intent_path, p.helper_version, p.helper_content_hash::text, p.helper_bundle_version
		from rendering_helpers p join functions f on f.intent_hash = p.helper_hash
		where p.intent_hash = $1 and p.lang = $2 and p.version = $3 order by p.helper_hash`, hash, lang, version)
	if err != nil {
		return nil, fmt.Errorf("select pins: %w", err)
	}
	defer rows.Close()
	var out []Pin
	for rows.Next() {
		var p Pin
		var path string
		if err := rows.Scan(&p.Hash, &path, &p.Version, &p.ContentHash, &p.BundleVersion); err != nil {
			return nil, fmt.Errorf("scan pin: %w", err)
		}
		p.Key = contract.IntentKey{Path: path, Hash: p.Hash}.String()
		out = append(out, p)
	}
	return out, rows.Err()
}

// bundleVersion is the bundle version of a Go rendering with its content hash and direct pins; "" when the stored
// values do not form one.
func bundleVersion(contentHash string, pins []Pin) string {
	deps := make([]gate.BundleDep, len(pins))
	for i, p := range pins {
		deps[i] = gate.BundleDep{Hash: p.Hash, Version: p.BundleVersion}
	}
	v, err := gate.BundleVersionOf(contentHash, deps)
	if err != nil {
		return ""
	}
	return v
}

func loadRenderings(ctx context.Context, tx pgx.Tx, d *FunctionDetail) error {
	rows, err := tx.Query(ctx, `select lang, version, left(body, $2), length(body) > $2, status, content_hash::text, behavior_hash::text, verified_at, created_at
		from renderings where intent_hash = $1 order by lang, version`, d.Hash, RowCellLimit)
	if err != nil {
		return fmt.Errorf("select renderings: %w", err)
	}
	for rows.Next() {
		var r Rendering
		if err := rows.Scan(&r.Lang, &r.Version, &r.Body, &r.BodyTruncated, &r.Status, &r.ContentHash, &r.BehaviorHash, &r.VerifiedAt, &r.CreatedAt); err != nil {
			rows.Close()
			return fmt.Errorf("scan rendering: %w", err)
		}
		d.Renderings = append(d.Renderings, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for i := range d.Renderings {
		r := &d.Renderings[i]
		if r.Pins, err = loadPins(ctx, tx, d.Hash, r.Lang, r.Version); err != nil {
			return err
		}
		if r.Lang == "go" {
			r.BundleVersion = bundleVersion(r.ContentHash, r.Pins)
		}
		prov, err := tx.Query(ctx, `select project, run_id, leaf_id, source, recorded_at from rendering_provenance
			where intent_hash = $1 and lang = $2 and version = $3 order by recorded_at desc, project, run_id, leaf_id`, d.Hash, r.Lang, r.Version)
		if err != nil {
			return fmt.Errorf("select provenance: %w", err)
		}
		for prov.Next() {
			var p Provenance
			if err := prov.Scan(&p.Project, &p.RunID, &p.LeafID, &p.Source, &p.RecordedAt); err != nil {
				prov.Close()
				return fmt.Errorf("scan provenance: %w", err)
			}
			r.Provenance = append(r.Provenance, p)
		}
		prov.Close()
		if err := prov.Err(); err != nil {
			return err
		}
	}
	return nil
}

// loadTree fills the bundle tree of the lowest verified Go rendering: the root at depth 0, then each helper once at
// its longest depth, in hash order, as `burrow bundle` prints it. It walks at most maxTreeDepth levels and
// maxTreeNodes functions.
func loadTree(ctx context.Context, tx pgx.Tx, d *FunctionDetail) error {
	var root *Rendering
	for i := range d.Renderings {
		r := &d.Renderings[i]
		if r.Lang == "go" && r.Status == "verified" {
			root = r // renderings are in version order: the first is the lowest
			break
		}
	}
	if root == nil {
		return nil
	}
	d.Tree = []Node{{Depth: 0, Key: d.Key, Version: root.Version, BundleVersion: root.BundleVersion}}
	type ref struct {
		hash    string
		version int
	}
	depth := map[string]int{}
	version := map[string]int{}
	paths := map[string]string{}
	frontier := []ref{{d.Hash, root.Version}}
	pinsOf := map[ref][]Pin{{d.Hash, root.Version}: root.Pins}
	for level := 1; level <= maxTreeDepth && len(frontier) > 0; level++ {
		var next []ref
		for _, f := range frontier {
			pins, ok := pinsOf[f]
			if !ok {
				var err error
				if pins, err = loadPins(ctx, tx, f.hash, "go", f.version); err != nil {
					return err
				}
				pinsOf[f] = pins
			}
			for _, p := range pins {
				if p.Hash == d.Hash {
					continue
				}
				if _, seen := version[p.Hash]; !seen && len(version) >= maxTreeNodes {
					d.TreeTruncated = true
					continue
				}
				depth[p.Hash], version[p.Hash] = level, p.Version
				paths[p.Hash] = p.Key
				next = append(next, ref{p.Hash, p.Version})
			}
		}
		frontier = next
	}
	if len(frontier) > 0 {
		d.TreeTruncated = true
	}
	hashes := make([]string, 0, len(version))
	for h := range version {
		hashes = append(hashes, h)
	}
	sort.Slice(hashes, func(i, j int) bool {
		if depth[hashes[i]] != depth[hashes[j]] {
			return depth[hashes[i]] < depth[hashes[j]]
		}
		return hashes[i] < hashes[j]
	})
	for _, h := range hashes {
		var content string
		err := tx.QueryRow(ctx, `select content_hash::text from renderings where intent_hash = $1 and lang = 'go' and version = $2`, h, version[h]).Scan(&content)
		if errors.Is(err, pgx.ErrNoRows) {
			continue
		}
		if err != nil {
			return fmt.Errorf("select helper rendering: %w", err)
		}
		pins, ok := pinsOf[ref{h, version[h]}]
		if !ok {
			if pins, err = loadPins(ctx, tx, h, "go", version[h]); err != nil {
				return err
			}
		}
		d.Tree = append(d.Tree, Node{Depth: depth[h], Key: paths[h], Version: version[h], BundleVersion: bundleVersion(content, pins)})
	}
	return nil
}
