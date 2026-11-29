package browse

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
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
	if !validText(search) {
		return FunctionPage{}, fmt.Errorf("%w: search is not valid text", ErrBadRequest)
	}
	page, size, err := checkPage(page, DefaultPageSize)
	if err != nil {
		return FunctionPage{}, err
	}
	out := FunctionPage{Search: search, Page: page, PageSize: size}
	esc := likeEscape(search)
	const where = ` where $1 = '' or f.intent_path ilike '%' || $2 || '%' escape '\'
		or f.contract->>'verb' ilike '%' || $2 || '%' escape '\'
		or f.contract->>'object' ilike '%' || $2 || '%' escape '\'
		or f.intent_hash::text like lower($2) || '%' escape '\'`
	err = b.inTx(ctx, func(tx pgx.Tx) error {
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
	BodyOmitted   bool // the body was not read: the page's total size limit was reached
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
	Key               string
	Hash              string
	Path              string
	Contract          string // the stored JSON, cut at RowCellLimit bytes
	ContractTruncated bool
	CreatedAt         time.Time
	Embedding         string // "none" or the dimension and model, never the vector
	Suite             Suite
	Renderings        []Rendering
	MoreRenderings    bool // there are more than MaxRenderings; the first ones (by language, version) are shown
	// Tree is what `burrow bundle` prints for the served Go rendering; TreeState says whether there is one, whether
	// its closure is fully served, and whether the closure fails its integrity check (TreeNote has the reason).
	Tree      []Node
	TreeState string
	TreeNote  string
	// TreeTruncated is set when the closure holds more code than the page reads: the tree is listed but its
	// integrity was not checked.
	TreeTruncated bool
	PinnedBy      int

	closureBytesRead int // bytes of code read for the integrity check; tests assert it stays within the budget
}

// Tree states.
const (
	TreeServed           = "served"             // a served rendering whose closure is served and intact
	TreeNone             = "none"               // no served Go rendering
	TreeClosureNotServed = "closure_not_served" // a helper is not served; the tree is shown as stored
	TreeCorrupt          = "corrupt"            // the closure fails an integrity check
)

var keySuffixRE = regexp.MustCompile(`^[0-9a-f]{12,64}$`)

const (
	maxTreeDepth = 5 // gate.MaxDepth + 1, so an over-deep closure is visible
	// MaxRenderings is how many renderings a function detail lists.
	MaxRenderings = 50
)

// FunctionDetail returns the function named by key ("<intent path>@<12 to 64 hex>"), or ErrNotFound.
func (b *Browser) FunctionDetail(ctx context.Context, key string) (FunctionDetail, error) {
	at := strings.LastIndexByte(key, '@')
	if at < 1 || len(key) > 600 || !validText(key) || !keySuffixRE.MatchString(key[at+1:]) {
		return FunctionDetail{}, ErrNotFound
	}
	path, suffix := key[:at], key[at+1:]
	var d FunctionDetail
	err := b.inTx(ctx, func(tx pgx.Tx) error {
		var dims *int
		var model *string
		var contractCut *bool
		rows, err := tx.Query(ctx, `select intent_hash::text, intent_path, left(contract::text, $3), octet_length(contract::text) > $3, created_at, embedding_model, vector_dims(embedding)
			from functions where intent_path = $1 and intent_hash::text like $2 || '%' limit 2`, path, suffix, RowCellLimit)
		if err != nil {
			return fmt.Errorf("select function: %w", err)
		}
		n := 0
		for rows.Next() {
			n++
			if n == 1 {
				if err := rows.Scan(&d.Hash, &d.Path, &d.Contract, &contractCut, &d.CreatedAt, &model, &dims); err != nil {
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
		var cut bool
		d.Contract, cut = capText(d.Contract, RowCellLimit)
		d.ContractTruncated = cut || (contractCut != nil && *contractCut)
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
	err := tx.QueryRow(ctx, `select left(vectors::text, $2), octet_length(vectors::text) > $2, source, proposer, confirmed_at, confirmed_by, created_at
		from test_vectors where intent_hash = $1`, d.Hash, RowCellLimit).
		Scan(&vectors, &trunc, &d.Suite.Source, &proposer, &d.Suite.ConfirmedAt, &by, &d.Suite.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("select suite: %w", err)
	}
	var cut bool
	vectors, cut = capText(vectors, RowCellLimit)
	d.Suite.Present, d.Suite.Vectors, d.Suite.VectorsTruncated = true, vectors, trunc || cut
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
	rows, err := tx.Query(ctx, `select lang, version,
		       case when sum(least(octet_length(body), $2)) over (order by lang, version) <= $4 then left(body, $2) else '' end,
		       octet_length(body) > $2,
		       sum(least(octet_length(body), $2)) over (order by lang, version) > $4,
		       status, content_hash::text, behavior_hash::text, verified_at, created_at
		from renderings where intent_hash = $1 order by lang, version limit $3`, d.Hash, RowCellLimit, MaxRenderings+1, maxRenderingBytes)
	if err != nil {
		return fmt.Errorf("select renderings: %w", err)
	}
	for rows.Next() {
		var r Rendering
		if err := rows.Scan(&r.Lang, &r.Version, &r.Body, &r.BodyTruncated, &r.BodyOmitted, &r.Status, &r.ContentHash, &r.BehaviorHash, &r.VerifiedAt, &r.CreatedAt); err != nil {
			rows.Close()
			return fmt.Errorf("scan rendering: %w", err)
		}
		var cut bool
		r.Body, cut = capText(r.Body, RowCellLimit)
		r.BodyTruncated = (r.BodyTruncated || cut) && !r.BodyOmitted
		d.Renderings = append(d.Renderings, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	if len(d.Renderings) > MaxRenderings {
		d.MoreRenderings = true
		d.Renderings = d.Renderings[:MaxRenderings]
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

// maxClosureRows is how many functions a closure may hold before the tree is flagged; a variable so a test can
// lower it.
var maxClosureRows = 64

// Byte budgets per FunctionDetail call, variables so tests can lower them. maxRenderingBytes bounds the bodies read
// for the renderings list (each counted at most RowCellLimit); a rendering past it is listed without its body.
// maxClosureBytes bounds the bodies read for the bundle tree's integrity check; past it the tree is flagged truncated
// and not checked. Counted bytes are those in the database; a body of many-byte characters can come back larger than
// counted by at most a factor of four before it is cut, which keeps the worst case within 4 times the budget.
var (
	maxRenderingBytes = 8 << 20
	maxClosureBytes   = 8 << 20
)

// closureSQL is catalog.ClosureOf's walk, run inside the browser's own read-only transaction so it shares the
// snapshot of the other queries: every rendering reachable from ($1, $2) through the pins, each (function, version)
// once at its longest depth, with whether its suite is trusted and whether it is the lowest verified version.
const closureSQL = `with recursive walk(h, v, depth) as (
		     select helper_hash, helper_version, 1 from rendering_helpers
		      where intent_hash = $1 and lang = 'go' and version = $2
		     union all
		     select p.helper_hash, p.helper_version, w.depth + 1
		       from walk w join rendering_helpers p on p.intent_hash = w.h and p.lang = 'go' and p.version = w.v
		      where w.depth < $3
		 ), deepest as (select h, v, max(depth) as depth from walk group by h, v)
		 select r.intent_hash::text, r.version,
		        case when sum(octet_length(r.body)) over (order by d.depth, r.intent_hash, r.version) <= $5 then r.body else '' end,
		        sum(octet_length(r.body)) over (order by d.depth, r.intent_hash, r.version) > $5, r.content_hash::text, r.behavior_hash::text, r.status, f.contract::text, d.depth,
		        ` + servedExpr + `,
		        coalesce(r.version = (select min(m.version) from renderings m
		                              where m.intent_hash = r.intent_hash and m.lang = r.lang and m.status = 'verified'), false)
		 from deepest d
		 join renderings r on r.intent_hash = d.h and r.lang = 'go' and r.version = d.v
		 join functions f on f.intent_hash = r.intent_hash
		 order by d.depth, r.intent_hash, r.version
		 limit $4`

// servedExpr is catalog's servedSQL for alias r: a suite the gate may serve under (caller's, or confirmed).
const servedExpr = `exists (select 1 from test_vectors t where t.intent_hash = r.intent_hash
		                    and (t.source = 'caller' or t.confirmed_at is not null))`

type closureRow struct {
	hash, body, content, behavior, status string
	omitted                               bool
	c                                     contract.Contract
	version, depth                        int
	trusted, lowest                       bool
	pins                                  []Pin
}

// loadTree fills the bundle tree of the served Go rendering as `burrow bundle` does: the root is the lowest
// verified Go rendering under a trusted suite (none: TreeNone), then its closure, each (function, version) once at
// its longest depth in depth, hash, version order. A closure with a function that is not served is shown with
// TreeClosureNotServed; one that fails the gate's integrity checks is shown with TreeCorrupt and the reason.
func loadTree(ctx context.Context, tx pgx.Tx, d *FunctionDetail) error {
	var version int
	var body, content string
	var verifiedAt *time.Time
	var rootOmitted bool
	err := tx.QueryRow(ctx, `select version, case when octet_length(body) <= $2 then body else '' end, octet_length(body) > $2,
		       content_hash::text, verified_at from renderings r
		where r.intent_hash = $1 and r.lang = 'go' and r.status = 'verified' and `+servedExpr+`
		order by version asc limit 1`, d.Hash, maxClosureBytes).Scan(&version, &body, &rootOmitted, &content, &verifiedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		d.TreeState = TreeNone
		return nil
	}
	if err != nil {
		return fmt.Errorf("select served rendering: %w", err)
	}
	if verifiedAt == nil {
		// GateSource.Served refuses this too: a verified rendering always has a verified_at.
		d.TreeState, d.TreeNote = TreeCorrupt, "the served rendering has no verified_at"
		return nil
	}
	rootPins, err := loadPins(ctx, tx, d.Hash, "go", version)
	if err != nil {
		return err
	}
	d.Tree = []Node{{Depth: 0, Key: d.Key, Version: version, BundleVersion: bundleVersion(content, rootPins)}}
	d.TreeState = TreeServed
	if len(rootPins) == 0 {
		return nil
	}
	rows, err := tx.Query(ctx, closureSQL, d.Hash, version, maxTreeDepth, maxClosureRows+1, maxClosureBytes)
	if err != nil {
		return fmt.Errorf("select closure: %w", err)
	}
	var cl []closureRow
	for rows.Next() {
		var r closureRow
		var raw string
		if err := rows.Scan(&r.hash, &r.version, &r.body, &r.omitted, &r.content, &r.behavior, &r.status, &raw, &r.depth, &r.trusted, &r.lowest); err != nil {
			rows.Close()
			return fmt.Errorf("scan closure row: %w", err)
		}
		if err := json.Unmarshal([]byte(raw), &r.c); err != nil {
			rows.Close()
			d.TreeState, d.TreeNote = TreeCorrupt, "a stored contract does not decode"
			return nil
		}
		cl = append(cl, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for i := range cl {
		if cl[i].pins, err = loadPins(ctx, tx, cl[i].hash, "go", cl[i].version); err != nil {
			return err
		}
		path := contract.IntentPath(cl[i].c.Verb, cl[i].c.Object)
		d.Tree = append(d.Tree, Node{Depth: cl[i].depth, Key: contract.IntentKey{Path: path, Hash: cl[i].hash}.String(),
			Version: cl[i].version, BundleVersion: bundleVersion(cl[i].content, cl[i].pins)})
	}
	if len(cl) > maxClosureRows {
		d.TreeState, d.TreeNote = TreeCorrupt, fmt.Sprintf("the closure has more than %d functions", maxClosureRows)
		d.Tree = d.Tree[:maxClosureRows+1]
		return nil
	}
	for _, r := range cl {
		if r.status != "verified" || !r.trusted || !r.lowest {
			d.TreeState = TreeClosureNotServed
			return nil
		}
	}
	omitted := rootOmitted
	d.closureBytesRead = len(body)
	for _, r := range cl {
		omitted = omitted || r.omitted
		d.closureBytesRead += len(r.body)
	}
	if omitted {
		// The integrity check hashes every body; past the budget they were not read, so it cannot run.
		d.TreeTruncated = true
		d.TreeNote = fmt.Sprintf("the closure holds more than %d bytes of code: its integrity was not checked", maxClosureBytes)
		return nil
	}
	if err := checkClosure(d.Hash, body, content, rootPins, cl); err != nil {
		d.TreeState, d.TreeNote = TreeCorrupt, err.Error()
	}
	return nil
}

// checkClosure is server.GateSource.Served's integrity pass followed by gate.CheckClosure, over rows read in this
// transaction. TestTreeStates compares its verdict with GateSource.Served and gate.CheckClosure. The bodies are read
// because CheckClosure hashes them itself.
func checkClosure(rootHash, rootBody, rootContent string, rootPins []Pin, cl []closureRow) error {
	byHash := make(map[string]closureRow, len(cl))
	for _, r := range cl {
		k, err := r.c.Key()
		if err != nil || k.Hash != r.hash {
			return fmt.Errorf("helper %s has a contract that is not its intent key", r.hash[:12])
		}
		byHash[r.hash] = r
	}
	direct := map[string]bool{}
	edge := map[string]Pin{}
	note := func(p Pin) error {
		p.Key = ""
		if old, ok := edge[p.Hash]; ok && old != p {
			return fmt.Errorf("edges to helper %s disagree", p.Hash[:12])
		}
		edge[p.Hash] = p
		return nil
	}
	var directHashes []string
	for _, p := range rootPins {
		direct[p.Hash] = true
		directHashes = append(directHashes, p.Hash)
		if err := note(p); err != nil {
			return err
		}
	}
	for _, r := range cl {
		for _, p := range r.pins {
			if err := note(p); err != nil {
				return err
			}
		}
	}
	for h, p := range edge {
		r, ok := byHash[h]
		if !ok || r.version != p.Version || r.content != p.ContentHash {
			return fmt.Errorf("an edge to helper %s does not match its rendering", h[:12])
		}
	}
	helpers := make([]gate.Helper, 0, len(cl))
	for _, r := range cl {
		h := gate.Helper{Key: contract.IntentKey{Path: contract.IntentPath(r.c.Verb, r.c.Object), Hash: r.hash}, Contract: r.c,
			Version: r.version, Body: r.body, ContentHash: r.content, BehaviorHash: r.behavior, Pin: edge[r.hash].BundleVersion, Direct: direct[r.hash]}
		for _, p := range r.pins {
			h.Requires = append(h.Requires, p.Hash)
		}
		helpers = append(helpers, h)
	}
	if _, err := gate.CheckClosure(rootHash, rootBody, rootContent, directHashes, helpers); err != nil {
		return err
	}
	return nil
}
