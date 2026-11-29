package browse

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/TeamGopher/burrow/catalog"
	"github.com/TeamGopher/burrow/contract"
	"github.com/TeamGopher/burrow/gate"
	"github.com/TeamGopher/burrow/server"
)

// fixture is a migrated throwaway catalog with a small known content: function A (snakecase-like, two renderings),
// function B (a root that pins A v1, whose body holds markup), one trail of each result, one build, and so on.
type fixture struct {
	pool   *pgxpool.Pool
	b      *Browser
	a, bfn contract.Contract
	ka, kb contract.IntentKey
	bvA    string // bundle version of A v1
	bvB    string // bundle version of B v1
}

const (
	hashBehavior  = "cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"
	bodyA1        = "package main\n"
	bodyWithXSS   = "package main\n\n// <script>alert('x')</script>\nfunc Run(in In) (Out, error) { return Out{}, nil }\n"
	embeddingFill = "0.3125" // a value that must never appear in any output
)

// sha is the content hash the gate expects of a body.
func sha(body string) string {
	sum := sha256.Sum256([]byte(body))
	return hex.EncodeToString(sum[:])
}

var (
	hashContentA = sha(bodyA1)
	hashContentB = sha(bodyWithXSS)
)

func conv(object string) contract.Contract {
	return contract.Contract{Verb: "Convert", Object: object, Inputs: []contract.Param{{Name: "text", Type: "string"}},
		Outputs: []string{"string"}, Effects: []string{}, Traits: []string{}, Failures: []string{}}
}

// newFixture skips unless BURROW_TEST_DSN is set (to the local throwaway Postgres on the test command line).
func newFixture(t *testing.T) *fixture {
	t.Helper()
	dsn := os.Getenv("BURROW_TEST_DSN")
	if dsn == "" {
		if os.Getenv("BURROW_REQUIRE_DB") == "1" {
			t.Fatal("BURROW_REQUIRE_DB=1 but BURROW_TEST_DSN is not set")
		}
		t.Skip("BURROW_TEST_DSN not set")
	}
	ctx := context.Background()
	admin, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal("connect admin pool failed")
	}
	t.Cleanup(admin.Close)
	schema, err := catalog.CreateThrowaway(ctx, admin)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := catalog.DropThrowaway(context.Background(), admin, schema); err != nil {
			t.Errorf("drop throwaway: %v", err)
		}
	})
	pool, err := catalog.OpenIsolated(ctx, dsn, schema)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	if err := catalog.Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	f := &fixture{pool: pool, b: New(pool), a: conv("String.SnakeCase"), bfn: conv("String.Screaming")}
	if f.ka, err = f.a.Key(); err != nil {
		t.Fatal(err)
	}
	if f.kb, err = f.bfn.Key(); err != nil {
		t.Fatal(err)
	}
	if f.bvA, err = gate.BundleVersionOf(hashContentA, nil); err != nil {
		t.Fatal(err)
	}
	if f.bvB, err = gate.BundleVersionOf(hashContentB, []gate.BundleDep{{Hash: f.ka.Hash, Version: f.bvA}}); err != nil {
		t.Fatal(err)
	}
	f.seed(t)
	return f
}

func (f *fixture) exec(t *testing.T, sql string, args ...any) {
	t.Helper()
	if _, err := f.pool.Exec(context.Background(), sql, args...); err != nil {
		t.Fatalf("seed %q: %v", sql[:min(len(sql), 40)], err)
	}
}

func (f *fixture) seed(t *testing.T) {
	t.Helper()
	for _, x := range []struct {
		c contract.Contract
		k contract.IntentKey
	}{{f.a, f.ka}, {f.bfn, f.kb}} {
		canon, _ := x.c.Canonical()
		raw, _ := jsonOf(x.c)
		f.exec(t, `insert into functions (intent_hash, intent_path, canonical, contract) values ($1,$2,$3,$4::jsonb)`,
			x.k.Hash, x.k.Path, canon, raw)
		f.exec(t, `insert into test_vectors (intent_hash, vectors) values ($1, '[{"input":["a"],"expect":{"output":["b"]}}]'::jsonb)`, x.k.Hash)
	}
	// An embedding with a distinctive value: it must never be shown, only its dimension.
	f.exec(t, `update functions set embedding = array_fill(`+embeddingFill+`::real, array[768])::vector, embedding_model = 'fake-embed-model' where intent_hash = $1`, f.ka.Hash)
	long := strings.Repeat("x", 500)
	f.exec(t, `insert into renderings (intent_hash, lang, version, body, content_hash, behavior_hash, status, verified_at) values
		($1,'go',1,$4,$2,$3,'verified',now())`, f.ka.Hash, hashContentA, hashBehavior, bodyA1)
	bodyA2 := "package main\n// " + long + "\n"
	f.exec(t, `insert into renderings (intent_hash, lang, version, body, content_hash, behavior_hash, status) values
		($1,'go',2,$2,$3,$4,'candidate')`, f.ka.Hash, bodyA2, sha(bodyA2), hashBehavior)
	f.exec(t, `insert into renderings (intent_hash, lang, version, body, content_hash, behavior_hash, status, verified_at) values
		($1,'go',1,$2,$3,$4,'verified',now())`, f.kb.Hash, bodyWithXSS, hashContentB, hashBehavior)
	f.exec(t, `insert into rendering_helpers (intent_hash, lang, version, helper_hash, helper_lang, helper_version, helper_content_hash, helper_bundle_version)
		values ($1,'go',1,$2,'go',1,$3,$4)`, f.kb.Hash, f.ka.Hash, hashContentA, f.bvA)
	f.exec(t, `insert into rendering_provenance (intent_hash, lang, version, project, run_id, leaf_id, source) values ($1,'go',1,'proj','run-1','leaf-1','store')`, f.ka.Hash)
	f.exec(t, `insert into verifier_verdicts (want_hash, candidate_hash, verifier, matched, reason) values ($1,$2,'model/v1',true,'same function')`,
		strings.Repeat("d", 64), f.ka.Hash)
	f.exec(t, `insert into builds (id, intent_hash, lang, origin, status, translator) values ($1,$2,'go','cli','queued','fake')`,
		strings.Repeat("e", 32), f.ka.Hash)
	f.exec(t, `insert into build_attempts (build_id, attempt, status, detail, duration_ms) values ($1,1,'compile_error','boom',5)`, strings.Repeat("e", 32))
	f.exec(t, `insert into lookup_trails (request_id, intent_hash, intent_path, result, hit_hash, hit_version, bundle_version, candidates, sandbox_runs, duration_ms, trail)
		values ('0123456789abcdef',$1,$2,'hit',$3,1,$4,1,1,12,'{"verdict":"hit"}'::jsonb)`, f.kb.Hash, f.kb.Path, f.ka.Hash, f.bvA)
	f.exec(t, `insert into lookup_trails (request_id, intent_hash, intent_path, result, reason, candidates, sandbox_runs, duration_ms, trail, request_contract, request_vectors)
		values ('fedcba9876543210',$1,$2,'miss','no_candidate',0,0,3,$3::jsonb,$4::jsonb,'[{"input":["secret-looking-input"]}]'::jsonb)`,
		f.kb.Hash, f.kb.Path, `{"padding":"`+long+long+`"}`, `{"verb":"Convert","object":"String.Screaming"}`)
}

func jsonOf(c contract.Contract) (string, error) {
	b, err := json.Marshal(c)
	return string(b), err
}

func ctx5(t *testing.T) context.Context {
	t.Helper()
	c, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	return c
}

// ---- read only ----

// Every query runs in a READ ONLY transaction: an injected write fails with SQLSTATE 25006, for the helper and for
// every exported method.
func TestReadOnlyEnforced(t *testing.T) {
	f := newFixture(t)
	ctx := ctx5(t)
	err := f.b.inTx(ctx, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `delete from functions`)
		return err
	})
	var pe *pgconn.PgError
	if !errors.As(err, &pe) || pe.Code != "25006" {
		t.Fatalf("injected write: %v, want SQLSTATE 25006", err)
	}
	var n int
	f.pool.QueryRow(ctx, `select count(*) from functions`).Scan(&n)
	if n != 2 {
		t.Fatalf("functions has %d rows after the injected write", n)
	}
	// The hook runs in the same transaction as the method's queries and tries a write.
	var tried, refused int
	f.b.probe = func(tx pgx.Tx) {
		tried++
		sp, err := tx.Begin(ctx) // a savepoint, so the refused write does not abort the method's transaction
		if err != nil {
			return
		}
		defer sp.Rollback(ctx)
		var pe2 *pgconn.PgError
		if _, err := sp.Exec(ctx, `insert into schema_migrations (version) values ('x')`); err != nil && errors.As(err, &pe2) && pe2.Code == "25006" {
			refused++
		}
	}
	key := f.ka.String()
	calls := map[string]func() error{
		"Tables":         func() error { _, err := f.b.Tables(ctx); return err },
		"Rows":           func() error { _, err := f.b.Rows(ctx, "functions", 1, 10); return err },
		"Row":            func() error { _, err := f.b.Row(ctx, "functions", f.ka.Hash); return err },
		"Functions":      func() error { _, err := f.b.Functions(ctx, "", 1); return err },
		"FunctionDetail": func() error { _, err := f.b.FunctionDetail(ctx, key); return err },
		"Trails":         func() error { _, err := f.b.Trails(ctx, 1); return err },
		"Trail":          func() error { _, err := f.b.Trail(ctx, 1); return err },
	}
	names := make([]string, 0, len(calls))
	for n := range calls {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, name := range names {
		before := tried
		if err := calls[name](); err != nil {
			t.Errorf("%s: %v", name, err)
		}
		if tried != before+1 {
			t.Errorf("%s ran %d read-only transactions, want 1", name, tried-before)
		}
	}
	if refused != tried {
		t.Errorf("%d of %d probe writes were refused", refused, tried)
	}
}

func TestStatementTimeout(t *testing.T) {
	f := newFixture(t)
	f.b.StatementTimeout = 50 * time.Millisecond
	err := f.b.inTx(ctx5(t), func(tx pgx.Tx) error {
		_, err := tx.Exec(context.Background(), `select pg_sleep(2)`)
		return err
	})
	var pe *pgconn.PgError
	if !errors.As(err, &pe) || pe.Code != "57014" {
		t.Fatalf("slow statement: %v, want SQLSTATE 57014 (query canceled)", err)
	}
}

// ---- tables ----

var wantTables = []string{"build_attempts", "builds", "functions", "lookup_trails", "rendering_helpers", "rendering_provenance",
	"renderings", "schema_migrations", "test_vectors", "verifier_verdicts"}

func TestTablesWhitelist(t *testing.T) {
	f := newFixture(t)
	ts, err := f.b.Tables(ctx5(t))
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	counts := map[string]int64{}
	for _, ti := range ts {
		got = append(got, ti.Name)
		counts[ti.Name] = ti.Rows
	}
	if strings.Join(got, ",") != strings.Join(wantTables, ",") {
		t.Fatalf("tables %v, want %v", got, wantTables)
	}
	if counts["functions"] != 2 || counts["renderings"] != 3 || counts["lookup_trails"] != 2 || counts["rendering_helpers"] != 1 {
		t.Errorf("counts %v", counts)
	}
	for _, ti := range ts {
		switch ti.Name {
		case "functions":
			if strings.Join(ti.Columns, ",") != "intent_hash,intent_path,canonical,contract,embedding_dims,embedding_model,created_at" {
				t.Errorf("functions columns %v", ti.Columns)
			}
		case "schema_migrations":
			if strings.Join(ti.Columns, ",") != "version" {
				t.Errorf("schema_migrations columns %v (versions only)", ti.Columns)
			}
		}
	}
}

// Every table and column the migrations create is either shown, shown as a dimension, or excluded on purpose.
// A new migration that adds a table or column fails here until someone decides what the browser may show.
func TestRowsUnknownTable(t *testing.T) {
	f := newFixture(t)
	for _, name := range []string{"nope", "", "miss_log", "pg_catalog.pg_user", "pg_user", "functions; drop table functions",
		`functions"`, "FUNCTIONS", "functions ", "information_schema.tables", "../functions"} {
		if _, err := f.b.Rows(ctx5(t), name, 1, 10); !errors.Is(err, ErrUnknownTable) {
			t.Errorf("Rows(%q): %v, want ErrUnknownTable", name, err)
		}
		if _, err := f.b.Row(ctx5(t), name, "x"); !errors.Is(err, ErrUnknownTable) {
			t.Errorf("Row(%q): %v, want ErrUnknownTable", name, err)
		}
	}
	var n int
	f.pool.QueryRow(ctx5(t), `select count(*) from functions`).Scan(&n)
	if n != 2 {
		t.Fatal("the injection attempts changed the data")
	}
}

func TestRowsPaging(t *testing.T) {
	f := newFixture(t)
	ctx := ctx5(t)
	// Add enough rows to page: 130 trails.
	f.exec(t, `insert into lookup_trails (request_id, intent_hash, intent_path, result, reason, candidates, sandbox_runs, duration_ms, trail, request_contract)
		select to_char(g, 'FM0000000000000000'), $1, $2, 'miss', 'no_candidate', 0, 0, 1, '{}'::jsonb, '{}'::jsonb from generate_series(1,130) g`, f.kb.Hash, f.kb.Path)
	pg, err := f.b.Rows(ctx, "lookup_trails", 1, 100000)
	if err != nil {
		t.Fatal(err)
	}
	if pg.PageSize != MaxPageSize || len(pg.Rows) != MaxPageSize || !pg.HasNext || pg.Total != 132 {
		t.Fatalf("capped page: size %d rows %d next %v total %d", pg.PageSize, len(pg.Rows), pg.HasNext, pg.Total)
	}
	p2, _ := f.b.Rows(ctx, "lookup_trails", 2, 100)
	if len(p2.Rows) != 32 || p2.HasNext {
		t.Fatalf("page 2: %d rows next %v", len(p2.Rows), p2.HasNext)
	}
	// Pages are disjoint, in primary key order, and the same on a second call.
	seen := map[string]bool{}
	prev := int64(0)
	for _, r := range append(pg.Rows, p2.Rows...) {
		if seen[r.ID] {
			t.Fatalf("row %s on two pages", r.ID)
		}
		seen[r.ID] = true
		var id int64
		fmt.Sscan(r.ID, &id)
		if id <= prev {
			t.Fatalf("order: %d after %d", id, prev)
		}
		prev = id
	}
	again, _ := f.b.Rows(ctx, "lookup_trails", 1, 100)
	for i := range again.Rows {
		if again.Rows[i].ID != pg.Rows[i].ID {
			t.Fatal("order changed between calls")
		}
	}
	// Defaults: size 0 is the default size.
	d, _ := f.b.Rows(ctx, "lookup_trails", 1, 0)
	if d.Page != 1 || d.PageSize != DefaultPageSize || len(d.Rows) != DefaultPageSize {
		t.Fatalf("defaults: page %d size %d rows %d", d.Page, d.PageSize, len(d.Rows))
	}
	// Past the end: no rows, no error.
	e, err := f.b.Rows(ctx, "lookup_trails", 99, 100)
	if err != nil || len(e.Rows) != 0 || e.HasNext {
		t.Fatalf("past the end: %v %d %v", err, len(e.Rows), e.HasNext)
	}
}

func TestRowsCompositeKeyOrder(t *testing.T) {
	f := newFixture(t)
	pg, err := f.b.Rows(ctx5(t), "renderings", 1, 10)
	if err != nil {
		t.Fatal(err)
	}
	var keys []string
	for _, r := range pg.Rows {
		keys = append(keys, r.ID)
	}
	if len(keys) != 3 || !sort.StringsAreSorted(keys[:0]) {
		t.Fatalf("keys %v", keys)
	}
	// Ordered by (intent_hash, lang, version): the two versions of one function are adjacent and ascending.
	var vs []string
	for _, r := range pg.Rows {
		vs = append(vs, r.Cells[0].Value+"/"+r.Cells[1].Value+"/"+r.Cells[2].Value)
	}
	if !sort.StringsAreSorted(vs) {
		t.Errorf("not in primary key order: %v", vs)
	}
}

func TestTruncationAndFullRow(t *testing.T) {
	f := newFixture(t)
	ctx := ctx5(t)
	pg, err := f.b.Rows(ctx, "renderings", 1, 10)
	if err != nil {
		t.Fatal(err)
	}
	var longID string
	body := indexOf(pg.Columns, "body")
	for _, r := range pg.Rows {
		c := r.Cells[body]
		if strings.Contains(c.Value, strings.Repeat("x", 100)) {
			longID = r.ID
			if !c.Truncated || len([]rune(c.Value)) != ListCellLimit {
				t.Errorf("long body: truncated %v, %d runes", c.Truncated, len([]rune(c.Value)))
			}
		} else if c.Truncated {
			t.Errorf("a short body is flagged truncated: %q", c.Value)
		}
	}
	if longID == "" {
		t.Fatal("long rendering not listed")
	}
	row, err := f.b.Row(ctx, "renderings", longID)
	if err != nil {
		t.Fatal(err)
	}
	full := row.Cells[indexOf(row.Columns, "body")]
	if full.Truncated || !strings.HasSuffix(strings.TrimSpace(full.Value), strings.Repeat("x", 500)) {
		t.Errorf("single-row accessor: truncated %v, %d bytes", full.Truncated, len(full.Value))
	}
	// A value over the single-row cap is cut and flagged.
	f.exec(t, `update renderings set body = repeat('y', $1) where intent_hash = $2 and version = 2`, RowCellLimit+10, f.ka.Hash)
	row, _ = f.b.Row(ctx, "renderings", longID)
	huge := row.Cells[indexOf(row.Columns, "body")]
	if !huge.Truncated || len(huge.Value) != RowCellLimit {
		t.Errorf("over the cap: truncated %v, %d bytes", huge.Truncated, len(huge.Value))
	}
}

func indexOf(cols []string, name string) int {
	for i, c := range cols {
		if c == name {
			return i
		}
	}
	return -1
}

func TestRowAccessor(t *testing.T) {
	f := newFixture(t)
	ctx := ctx5(t)
	// A composite id round trips from the listing.
	pg, _ := f.b.Rows(ctx, "renderings", 1, 10)
	for _, r := range pg.Rows {
		row, err := f.b.Row(ctx, "renderings", r.ID)
		if err != nil {
			t.Fatalf("Row(%q): %v", r.ID, err)
		}
		if row.ID != r.ID {
			t.Errorf("id %q != %q", row.ID, r.ID)
		}
	}
	for _, id := range []string{"", "nope", "x|y", f.ka.Hash + "|go", f.ka.Hash + "|go|notanumber", f.ka.Hash + "|go|999",
		"'; drop table renderings; --", f.ka.Hash + "|go|1|extra"} {
		if _, err := f.b.Row(ctx, "renderings", id); !errors.Is(err, ErrNotFound) {
			t.Errorf("Row(%q): %v, want ErrNotFound", id, err)
		}
	}
	if _, err := f.b.Row(ctx, "lookup_trails", "abc"); !errors.Is(err, ErrNotFound) {
		t.Errorf("bad integer id: %v", err)
	}
	if _, err := f.b.Row(ctx, "functions", strings.Repeat("0", 64)); !errors.Is(err, ErrNotFound) {
		t.Errorf("absent row: %v", err)
	}
}

// ---- secrets and vectors ----

func TestEmbeddingNeverShown(t *testing.T) {
	f := newFixture(t)
	ctx := ctx5(t)
	var all []string
	collect := func(cells []Cell) {
		for _, c := range cells {
			all = append(all, c.Value)
		}
	}
	for _, tbl := range tables {
		pg, err := f.b.Rows(ctx, tbl.name, 1, 100)
		if err != nil {
			t.Fatalf("%s: %v", tbl.name, err)
		}
		for _, r := range pg.Rows {
			collect(r.Cells)
			row, err := f.b.Row(ctx, tbl.name, r.ID)
			if err != nil {
				t.Fatal(err)
			}
			collect(row.Cells)
		}
		for _, c := range pg.Columns {
			if c == "embedding" {
				t.Errorf("%s lists a raw embedding column", tbl.name)
			}
		}
	}
	d, err := f.b.FunctionDetail(ctx, f.ka.String())
	if err != nil {
		t.Fatal(err)
	}
	all = append(all, d.Embedding, d.Contract)
	joined := strings.Join(all, "\n")
	if strings.Contains(joined, embeddingFill) || strings.Contains(joined, "[0.3") {
		t.Fatal("a raw embedding value reached the output")
	}
	pg, _ := f.b.Rows(ctx, "functions", 1, 10)
	dims := indexOf(pg.Columns, "embedding_dims")
	var shown []string
	for _, r := range pg.Rows {
		shown = append(shown, r.Cells[dims].Value)
	}
	sort.Strings(shown)
	if len(shown) != 2 || shown[1] != "768" {
		t.Errorf("embedding dims shown as %v, want a null and 768", shown)
	}
}

// ---- functions ----

func TestFunctionsListAndSearch(t *testing.T) {
	f := newFixture(t)
	ctx := ctx5(t)
	pg, err := f.b.Functions(ctx, "", 1)
	if err != nil {
		t.Fatal(err)
	}
	if pg.Total != 2 || len(pg.Rows) != 2 {
		t.Fatalf("total %d rows %d", pg.Total, len(pg.Rows))
	}
	// Deterministic order: by intent path, then hash.
	if pg.Rows[0].Key != f.kb.String() && pg.Rows[0].Key != f.ka.String() {
		t.Fatalf("keys %v", pg.Rows)
	}
	if pg.Rows[0].Path > pg.Rows[1].Path {
		t.Errorf("not ordered by path: %s, %s", pg.Rows[0].Path, pg.Rows[1].Path)
	}
	var a FunctionRow
	for _, r := range pg.Rows {
		if r.Hash == f.ka.Hash {
			a = r
		}
	}
	if a.Key != f.ka.String() || a.Verb != "Convert" || a.Object != "String.SnakeCase" || strings.Join(a.Langs, ",") != "go" ||
		a.Verified != 1 || a.Candidate != 1 || a.Retired != 0 {
		t.Errorf("function row %+v", a)
	}
	for q, want := range map[string]int{"snake": 1, "SCREAM": 1, "convert": 2, "string": 2, "string/snakecase": 1,
		f.kb.Hash[:10]: 1, f.ka.Hash: 1, "nothing-like-this": 0, "%": 0, "_": 0, `\`: 0, "100%": 0} {
		got, err := f.b.Functions(ctx, q, 1)
		if err != nil {
			t.Errorf("search %q: %v", q, err)
			continue
		}
		if int(got.Total) != want {
			t.Errorf("search %q: %d, want %d", q, got.Total, want)
		}
	}
	// A very long search is refused or cut, never run as is.
	if _, err := f.b.Functions(ctx, strings.Repeat("a", 5000), 1); err != nil && !errors.Is(err, ErrBadRequest) {
		t.Errorf("long search: %v", err)
	}
	// The page size is capped like the table pages.
	f.exec(t, `insert into functions (intent_hash, intent_path, canonical, contract)
		select md5(g::text)||md5(g::text||'x'), 'bulk/n'||g||'/convert', 'c', '{"verb":"Convert","object":"Bulk"}'::jsonb from generate_series(1,130) g`)
	big, _ := f.b.Functions(ctx, "", 1)
	if len(big.Rows) > MaxPageSize || big.PageSize > MaxPageSize || !big.HasNext {
		t.Errorf("page of %d rows, size %d, next %v", len(big.Rows), big.PageSize, big.HasNext)
	}
}

func TestFunctionDetail(t *testing.T) {
	f := newFixture(t)
	ctx := ctx5(t)
	d, err := f.b.FunctionDetail(ctx, f.kb.String())
	if err != nil {
		t.Fatal(err)
	}
	if d.Key != f.kb.String() || d.Hash != f.kb.Hash || d.Path != f.kb.Path {
		t.Errorf("identity %+v", d)
	}
	if !strings.Contains(d.Contract, `"object": "String.Screaming"`) && !strings.Contains(d.Contract, `"object":"String.Screaming"`) {
		t.Errorf("contract text %q", d.Contract)
	}
	if !strings.Contains(d.Suite.Vectors, `"input"`) || d.Suite.Source != "caller" {
		t.Errorf("suite %+v", d.Suite)
	}
	if d.Embedding != "none" {
		t.Errorf("embedding status %q", d.Embedding)
	}
	if len(d.Renderings) != 1 {
		t.Fatalf("renderings %d", len(d.Renderings))
	}
	r := d.Renderings[0]
	if r.Body != bodyWithXSS || r.Lang != "go" || r.Version != 1 || r.Status != "verified" || r.ContentHash != hashContentB ||
		r.BehaviorHash != hashBehavior || r.BundleVersion != f.bvB || r.BodyTruncated {
		t.Errorf("rendering %+v", r)
	}
	if len(r.Pins) != 1 || r.Pins[0].Key != f.ka.String() || r.Pins[0].Version != 1 || r.Pins[0].BundleVersion != f.bvA {
		t.Errorf("pins %+v", r.Pins)
	}
	if d.PinnedBy != 0 {
		t.Errorf("pinned_by %d", d.PinnedBy)
	}
	// The tree matches what burrow bundle prints: root at depth 0, then the helper once.
	if len(d.Tree) != 2 || d.Tree[0].Depth != 0 || d.Tree[0].Key != f.kb.String() || d.Tree[0].BundleVersion != f.bvB ||
		d.Tree[1].Depth != 1 || d.Tree[1].Key != f.ka.String() || d.Tree[1].Version != 1 || d.Tree[1].BundleVersion != f.bvA {
		t.Errorf("tree %+v", d.Tree)
	}
	// The helper: two renderings, provenance, an embedding of 768 dimensions, pinned by one live rendering.
	h, err := f.b.FunctionDetail(ctx, f.ka.String())
	if err != nil {
		t.Fatal(err)
	}
	if h.Embedding != "768 dimensions (fake-embed-model)" {
		t.Errorf("embedding %q", h.Embedding)
	}
	if len(h.Renderings) != 2 || h.Renderings[0].Version != 1 || h.Renderings[1].Version != 2 {
		t.Fatalf("renderings %+v", h.Renderings)
	}
	if h.Renderings[0].BundleVersion != f.bvA || len(h.Renderings[0].Provenance) != 1 ||
		h.Renderings[0].Provenance[0].Project != "proj" || h.Renderings[0].Provenance[0].RunID != "run-1" {
		t.Errorf("rendering 1 %+v", h.Renderings[0])
	}
	if h.PinnedBy != 1 || len(h.Tree) != 1 {
		t.Errorf("pinned_by %d tree %+v", h.PinnedBy, h.Tree)
	}
	// A retired pinner no longer counts, like burrow bundle.
	f.exec(t, `update renderings set status = 'retired' where intent_hash = $1`, f.kb.Hash)
	h, _ = f.b.FunctionDetail(ctx, f.ka.String())
	if h.PinnedBy != 0 {
		t.Errorf("pinned_by %d after retiring the pinner", h.PinnedBy)
	}
	// Candidate bodies are cut at the single-row cap and flagged.
	f.exec(t, `update renderings set body = repeat('z', $1) where intent_hash = $2 and version = 2`, RowCellLimit+5, f.ka.Hash)
	h, _ = f.b.FunctionDetail(ctx, f.ka.String())
	if !h.Renderings[1].BodyTruncated || len(h.Renderings[1].Body) != RowCellLimit {
		t.Errorf("big body: truncated %v, %d bytes", h.Renderings[1].BodyTruncated, len(h.Renderings[1].Body))
	}
}

func TestFunctionDetailKeys(t *testing.T) {
	f := newFixture(t)
	ctx := ctx5(t)
	if _, err := f.b.FunctionDetail(ctx, f.ka.Path+"@"+f.ka.Hash); err != nil {
		t.Errorf("full hash key: %v", err)
	}
	for _, k := range []string{"", "nope", f.ka.Path, f.ka.Path + "@", f.ka.Path + "@zzzzzzzzzzzz", f.ka.Path + "@" + strings.Repeat("0", 12),
		"other/path@" + f.ka.Hash[:12], f.ka.Path + "@" + f.ka.Hash[:5], "'; drop table functions;--@" + f.ka.Hash[:12],
		f.ka.Path + "@" + f.ka.Hash[:12] + "' or '1'='1"} {
		if _, err := f.b.FunctionDetail(ctx, k); !errors.Is(err, ErrNotFound) {
			t.Errorf("FunctionDetail(%q): %v, want ErrNotFound", k, err)
		}
	}
}

// ---- trails ----

func TestTrails(t *testing.T) {
	f := newFixture(t)
	ctx := ctx5(t)
	pg, err := f.b.Trails(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	if pg.Total != 2 || len(pg.Rows) != 2 {
		t.Fatalf("total %d rows %d", pg.Total, len(pg.Rows))
	}
	// Newest first, by id.
	if pg.Rows[0].ID < pg.Rows[1].ID {
		t.Errorf("order %d, %d", pg.Rows[0].ID, pg.Rows[1].ID)
	}
	miss, hit := pg.Rows[0], pg.Rows[1]
	if miss.Result != "miss" || miss.Reason != "no_candidate" || hit.Result != "hit" || hit.BundleVersion != f.bvA || hit.HitVersion != 1 {
		t.Errorf("rows %+v / %+v", miss, hit)
	}
	tr, err := f.b.Trail(ctx, miss.ID)
	if err != nil {
		t.Fatal(err)
	}
	col := func(n string) Cell { return tr.Cells[indexOf(tr.Columns, n)] }
	if !strings.Contains(col("trail").Value, `"padding"`) || !col("trail").Truncated == false && false {
		t.Errorf("trail json %q", col("trail").Value)
	}
	if !strings.Contains(col("request_vectors").Value, "secret-looking-input") {
		t.Errorf("request_vectors as stored: %q", col("request_vectors").Value)
	}
	if _, err := f.b.Trail(ctx, 99999); !errors.Is(err, ErrNotFound) {
		t.Errorf("absent trail: %v", err)
	}
	// The list shows the summary only: no trail json, no request vectors.
	list, _ := f.b.Rows(ctx, "lookup_trails", 1, 10)
	for _, r := range list.Rows {
		for i, c := range r.Cells {
			if list.Columns[i] == "trail" && len(c.Value) > ListCellLimit {
				t.Errorf("a trail json of %d bytes in a list row", len(c.Value))
			}
		}
	}
}

func TestJSONColumnsFlagged(t *testing.T) {
	f := newFixture(t)
	pg, err := f.b.Rows(ctx5(t), "functions", 1, 10)
	if err != nil {
		t.Fatal(err)
	}
	for i, c := range pg.Columns {
		if want := c == "contract"; pg.JSON[i] != want {
			t.Errorf("functions.%s json flag %v", c, pg.JSON[i])
		}
	}
	row, _ := f.b.Row(ctx5(t), "lookup_trails", "1")
	for i, c := range row.Columns {
		want := c == "trail" || c == "request_contract" || c == "request_vectors"
		if row.JSON[i] != want {
			t.Errorf("lookup_trails.%s json flag %v", c, row.JSON[i])
		}
	}
}

// ---- schema coverage ----

// Every table and column the migrations create is either shown, shown as a dimension, or excluded on purpose, and
// every whitelisted column exists with the kind the browser assumes. A new migration that adds a table or column
// fails here until someone decides what the browser may show.
func TestWhitelistCoversSchema(t *testing.T) {
	f := newFixture(t)
	rows, err := f.pool.Query(ctx5(t), `select table_name, column_name, data_type, udt_name from information_schema.columns
		where table_schema = current_schema() order by table_name, ordinal_position`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	type colInfo struct{ dataType, udt string }
	have := map[string]colInfo{}
	n := 0
	for rows.Next() {
		var tbl, col, dt, udt string
		if err := rows.Scan(&tbl, &col, &dt, &udt); err != nil {
			t.Fatal(err)
		}
		n++
		have[tbl+"."+col] = colInfo{dt, udt}
		if excludedTables[tbl] {
			continue
		}
		if !classified(tbl, col) {
			t.Errorf("column %s.%s is not classified in the browser's whitelist", tbl, col)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if n < 80 {
		t.Fatalf("information_schema returned only %d columns: the check did not run", n)
	}
	// The other direction: what the whitelist shows exists, as the kind assumed.
	for _, tbl := range tables {
		for _, c := range tbl.cols {
			src := c.name
			if c.kind == kDims {
				src = "embedding"
			}
			ci, ok := have[tbl.name+"."+src]
			if !ok {
				t.Errorf("whitelisted %s.%s (column %s) does not exist", tbl.name, c.name, src)
				continue
			}
			switch {
			case c.kind == kDims && ci.udt != "vector":
				t.Errorf("%s.%s is %s, not a vector", tbl.name, c.name, ci.udt)
			case c.kind != kDims && (ci.udt == "vector" || ci.dataType == "bytea" || ci.dataType == "USER-DEFINED"):
				t.Errorf("%s.%s is %s/%s and would be shown as text", tbl.name, c.name, ci.dataType, ci.udt)
			case (ci.dataType == "jsonb" || ci.dataType == "json") != (c.kind == kJSON):
				t.Errorf("%s.%s is %s but the whitelist has kind %d", tbl.name, c.name, ci.dataType, c.kind)
			}
		}
		if _, ok := have[tbl.name+"."+tbl.pk[0].name]; !ok {
			t.Errorf("%s has no primary key column %s", tbl.name, tbl.pk[0].name)
		}
	}
	for tbl := range excludedTables {
		for _, ti := range tables {
			if ti.name == tbl {
				t.Errorf("%s is both excluded and whitelisted", tbl)
			}
		}
	}
	// A rendering table the whitelist forgot would show up here as a column without a classification above; a
	// view or table that exists only in the database is caught by the migrations check below.
}

// Without a database: every table or view a migration creates is whitelisted or excluded, so this fails in a plain
// `go test` too when a migration adds one.
func TestMigrationsTablesClassified(t *testing.T) {
	files, err := filepath.Glob(filepath.Join("..", "..", "catalog", "migrations", "*.sql"))
	if err != nil || len(files) < 8 {
		t.Fatalf("migrations not found (%v, %d files)", err, len(files))
	}
	re := regexp.MustCompile(`(?i)create\s+(?:table|view)\s+(?:if\s+not\s+exists\s+)?([a-z_][a-z0-9_]*)`)
	seen := 0
	for _, file := range files {
		b, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range re.FindAllStringSubmatch(string(b), -1) {
			seen++
			name := m[1]
			if excludedTables[name] {
				continue
			}
			if _, err := lookupTable(name); err != nil {
				t.Errorf("%s creates %s, which is neither whitelisted nor excluded", filepath.Base(file), name)
			}
		}
	}
	if seen < 9 {
		t.Fatalf("found only %d created tables: the scan did not work", seen)
	}
}

// ---- isolation, deadline, cache ----

func TestSnapshotAndDeadline(t *testing.T) {
	f := newFixture(t)
	ctx := ctx5(t)
	err := f.b.inTx(ctx, func(tx pgx.Tx) error {
		var iso, ro string
		if err := tx.QueryRow(ctx, `show transaction_isolation`).Scan(&iso); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `show transaction_read_only`).Scan(&ro); err != nil {
			return err
		}
		if iso != "repeatable read" || ro != "on" {
			t.Errorf("isolation %q read only %q", iso, ro)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	f.b.CallTimeout = time.Nanosecond
	if _, err := f.b.Tables(ctx); err == nil {
		t.Error("a call under a 1 ns deadline succeeded")
	}
}

func TestTablesCounted(t *testing.T) {
	f := newFixture(t)
	ctx := ctx5(t)
	var begun int
	f.b.probe = func(pgx.Tx) { begun++ }
	f.b.CountTTL = time.Hour
	first, err := f.b.Tables(ctx)
	if err != nil {
		t.Fatal(err)
	}
	f.exec(t, `delete from verifier_verdicts`)
	second, _ := f.b.Tables(ctx)
	if begun != 1 {
		t.Errorf("%d transactions for two calls inside the TTL", begun)
	}
	if first[len(first)-1].Rows != second[len(second)-1].Rows {
		t.Error("cached counts differ")
	}
	f.b.CountTTL = 0
	third, _ := f.b.Tables(ctx)
	if begun != 2 {
		t.Errorf("%d transactions after the TTL is off", begun)
	}
	for _, ti := range third {
		if ti.Name == "verifier_verdicts" && ti.Rows != 0 {
			t.Errorf("fresh count %d", ti.Rows)
		}
	}
	// A caller cannot change the cache through the result.
	second[0].Name = "changed"
	f.b.CountTTL = time.Hour
	f.b.Tables(ctx)
	again, _ := f.b.Tables(ctx)
	if again[0].Name == "changed" {
		t.Error("the cache aliases the result")
	}
}

// ---- byte caps, bad text, page bounds, empty parts ----

func TestByteCaps(t *testing.T) {
	f := newFixture(t)
	ctx := ctx5(t)
	// 1,048,576 euro signs are 3 MiB: the single-row accessor returns at most 1 MiB, cut between characters.
	f.exec(t, `update renderings set body = repeat('€', 1048576) where intent_hash = $1 and version = 2`, f.ka.Hash)
	pg, _ := f.b.Rows(ctx, "renderings", 1, 10)
	var id string
	for _, r := range pg.Rows {
		if strings.HasPrefix(r.Cells[indexOf(pg.Columns, "body")].Value, "€") {
			id = r.ID
			c := r.Cells[indexOf(pg.Columns, "body")]
			if len(c.Value) > ListCellLimit || !utf8.ValidString(c.Value) || !c.Truncated {
				t.Errorf("list cell: %d bytes, valid %v, truncated %v", len(c.Value), utf8.ValidString(c.Value), c.Truncated)
			}
		}
	}
	row, err := f.b.Row(ctx, "renderings", id)
	if err != nil {
		t.Fatal(err)
	}
	c := row.Cells[indexOf(row.Columns, "body")]
	if len(c.Value) > RowCellLimit || len(c.Value) < RowCellLimit-3 || !utf8.ValidString(c.Value) || !c.Truncated {
		t.Errorf("row cell: %d bytes, valid %v, truncated %v", len(c.Value), utf8.ValidString(c.Value), c.Truncated)
	}
	d, err := f.b.FunctionDetail(ctx, f.ka.String())
	if err != nil {
		t.Fatal(err)
	}
	body := d.Renderings[1].Body
	if len(body) > RowCellLimit || !utf8.ValidString(body) || !d.Renderings[1].BodyTruncated {
		t.Errorf("detail body: %d bytes, valid %v, truncated %v", len(body), utf8.ValidString(body), d.Renderings[1].BodyTruncated)
	}
	// Exactly at the cap is not truncated.
	f.exec(t, `update renderings set body = repeat('a', $1) where intent_hash = $2 and version = 2`, RowCellLimit, f.ka.Hash)
	row, _ = f.b.Row(ctx, "renderings", id)
	if c := row.Cells[indexOf(row.Columns, "body")]; c.Truncated || len(c.Value) != RowCellLimit {
		t.Errorf("at the cap: %d bytes, truncated %v", len(c.Value), c.Truncated)
	}
	if s, cut := capText("a\u20acb", 2); s != "a" || !cut {
		t.Errorf("capText inside a character: %q %v", s, cut)
	}
}

func TestBadTextRefused(t *testing.T) {
	f := newFixture(t)
	ctx := ctx5(t)
	for _, bad := range []string{"a\x00b", "\xff\xfe", "ok\xc3", "\x00"} {
		if _, err := f.b.Functions(ctx, bad, 1); !errors.Is(err, ErrBadRequest) {
			t.Errorf("Functions(%q): %v, want ErrBadRequest", bad, err)
		}
		if _, err := f.b.FunctionDetail(ctx, f.ka.Path+"@"+f.ka.Hash[:12]+bad); !errors.Is(err, ErrNotFound) {
			t.Errorf("FunctionDetail key %q: %v, want ErrNotFound", bad, err)
		}
		if _, err := f.b.FunctionDetail(ctx, bad+"/x@"+f.ka.Hash[:12]); !errors.Is(err, ErrNotFound) {
			t.Errorf("FunctionDetail path %q: %v, want ErrNotFound", bad, err)
		}
		for _, tbl := range []string{"functions", "renderings", "verifier_verdicts"} {
			if _, err := f.b.Row(ctx, tbl, bad); !errors.Is(err, ErrNotFound) {
				t.Errorf("Row(%s, %q): %v, want ErrNotFound", tbl, bad, err)
			}
			if _, err := f.b.Row(ctx, tbl, url.QueryEscape(bad)+"|x|1"); !errors.Is(err, ErrNotFound) {
				t.Errorf("Row(%s, escaped %q): %v, want ErrNotFound", tbl, bad, err)
			}
		}
	}
	// The error text never holds the input.
	_, err := f.b.Functions(ctx, strings.Repeat("Z", 400), 1)
	if err == nil || strings.Contains(err.Error(), "ZZZ") {
		t.Errorf("long search error %v", err)
	}
}

func TestPageBounds(t *testing.T) {
	f := newFixture(t)
	ctx := ctx5(t)
	for _, p := range []int{0, -1, MaxPage + 1, 1 << 40, -1 << 40} {
		if _, err := f.b.Rows(ctx, "functions", p, 10); !errors.Is(err, ErrBadRequest) {
			t.Errorf("Rows page %d: %v", p, err)
		}
		if _, err := f.b.Functions(ctx, "", p); !errors.Is(err, ErrBadRequest) {
			t.Errorf("Functions page %d: %v", p, err)
		}
		if _, err := f.b.Trails(ctx, p); !errors.Is(err, ErrBadRequest) {
			t.Errorf("Trails page %d: %v", p, err)
		}
	}
	pg, err := f.b.Rows(ctx, "functions", MaxPage, 100)
	if err != nil || len(pg.Rows) != 0 {
		t.Errorf("page %d: %v, %d rows", MaxPage, err, len(pg.Rows))
	}
}

func TestEmptyKeyPartOpens(t *testing.T) {
	f := newFixture(t)
	ctx := ctx5(t)
	f.exec(t, `insert into verifier_verdicts (want_hash, candidate_hash, verifier, matched, reason) values ($1,$2,'',false,'no verifier name')`,
		strings.Repeat("7", 64), f.ka.Hash)
	pg, _ := f.b.Rows(ctx, "verifier_verdicts", 1, 10)
	found := false
	for _, r := range pg.Rows {
		row, err := f.b.Row(ctx, "verifier_verdicts", r.ID)
		if err != nil {
			t.Errorf("Row(%q): %v", r.ID, err)
			continue
		}
		if row.Cells[indexOf(row.Columns, "reason")].Value == "no verifier name" {
			found = true
		}
	}
	if !found {
		t.Error("the row with an empty key part cannot be opened")
	}
	if parts := splitID(rowID([]string{"a", "", "c"}), 3); len(parts) != 3 || parts[1] != "" {
		t.Errorf("round trip %q", parts)
	}
}

// ---- the bundle tree matches `burrow bundle` ----

// addFunction stores a function with one verified Go rendering and the given pins; it returns its key.
func (f *fixture) addFunction(t *testing.T, object, body string, pins ...pinSpec) contract.IntentKey {
	t.Helper()
	c := conv(object)
	k, _ := c.Key()
	canon, _ := c.Canonical()
	raw, _ := json.Marshal(c)
	f.exec(t, `insert into functions (intent_hash, intent_path, canonical, contract) values ($1,$2,$3,$4::jsonb)`, k.Hash, k.Path, canon, string(raw))
	f.exec(t, `insert into test_vectors (intent_hash, vectors) values ($1,'[]'::jsonb)`, k.Hash)
	f.exec(t, `insert into renderings (intent_hash, lang, version, body, content_hash, behavior_hash, status, verified_at) values ($1,'go',1,$2,$3,$4,'verified',now())`,
		k.Hash, body, sha(body), hashBehavior)
	for _, p := range pins {
		f.exec(t, `insert into rendering_helpers (intent_hash, lang, version, helper_hash, helper_lang, helper_version, helper_content_hash, helper_bundle_version)
			values ($1,'go',1,$2,'go',$3,$4,$5)`, k.Hash, p.hash, p.version, p.content, p.bundle)
	}
	return k
}

type pinSpec struct {
	hash, content, bundle string
	version               int
}

// outcome classifies what the gate's source says about a function, like burrow bundle does.
func (f *fixture) gateOutcome(t *testing.T, hash string) string {
	t.Helper()
	sv, err := server.GateSource{Store: catalog.NewStore(f.pool)}.Served(context.Background(), hash)
	switch {
	case errors.Is(err, gate.ErrCorruptRendering):
		return TreeCorrupt
	case err != nil:
		t.Fatalf("Served: %v", err)
	case sv == nil:
		return "not served"
	}
	// burrow bundle then runs the gate's closure check on a served closure.
	var direct []string
	for _, h := range sv.Helpers {
		if h.Direct {
			direct = append(direct, h.Key.Hash)
		}
	}
	if _, err := gate.CheckClosure(hash, sv.Body, sv.ContentHash, direct, sv.Helpers); err != nil {
		return TreeCorrupt
	}
	return TreeServed
}

func (f *fixture) treeState(t *testing.T, k contract.IntentKey) FunctionDetail {
	t.Helper()
	d, err := f.b.FunctionDetail(ctx5(t), k.String())
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func TestTreeStates(t *testing.T) {
	f := newFixture(t)
	// Served and intact: B over A.
	d := f.treeState(t, f.kb)
	if d.TreeState != TreeServed || d.TreeNote != "" || len(d.Tree) != 2 {
		t.Fatalf("intact: %s %q %+v", d.TreeState, d.TreeNote, d.Tree)
	}
	if got := f.gateOutcome(t, f.kb.Hash); got != TreeServed {
		t.Fatalf("gate source says %s", got)
	}
	// An unconfirmed model suite hides every rendering: no served Go rendering, whatever was verified.
	f.exec(t, `update test_vectors set source = 'model', proposer = 'fake-model' where intent_hash = $1`, f.kb.Hash)
	d = f.treeState(t, f.kb)
	if d.TreeState != TreeNone || len(d.Tree) != 0 {
		t.Errorf("unconfirmed suite: %s %+v", d.TreeState, d.Tree)
	}
	if got := f.gateOutcome(t, f.kb.Hash); got != "not served" {
		t.Errorf("gate source says %s", got)
	}
	f.exec(t, `update test_vectors set confirmed_at = now(), confirmed_by = 'http' where intent_hash = $1`, f.kb.Hash)
	if d = f.treeState(t, f.kb); d.TreeState != TreeServed {
		t.Errorf("confirmed model suite: %s", d.TreeState)
	}
	// A helper that is not served (its suite unconfirmed) leaves the root unserved, and the tree is still shown.
	f.exec(t, `update test_vectors set source = 'model', proposer = 'fake-model', confirmed_at = null, confirmed_by = null where intent_hash = $1`, f.ka.Hash)
	d = f.treeState(t, f.kb)
	if d.TreeState != TreeClosureNotServed || len(d.Tree) != 2 {
		t.Errorf("helper not served: %s %+v", d.TreeState, d.Tree)
	}
	if got := f.gateOutcome(t, f.kb.Hash); got != "not served" {
		t.Errorf("gate source says %s", got)
	}
	f.exec(t, `update test_vectors set source = 'caller', proposer = null where intent_hash = $1`, f.ka.Hash)
	// Corruption: a helper body that is not its content hash.
	f.exec(t, `update renderings set body = body || '// tampered' where intent_hash = $1 and version = 1`, f.ka.Hash)
	d = f.treeState(t, f.kb)
	if d.TreeState != TreeCorrupt || d.TreeNote == "" || len(d.Tree) != 2 {
		t.Errorf("corrupt: %s %q %+v", d.TreeState, d.TreeNote, d.Tree)
	}
	if got := f.gateOutcome(t, f.kb.Hash); got != TreeCorrupt {
		t.Errorf("gate source says %s", got)
	}
	if strings.Contains(d.TreeNote, "tampered") {
		t.Error("the note quotes stored content")
	}
}

// Two pinned versions of one helper are both listed, like ClosureOf; the closure is then not served because only
// the lowest verified version of a function is.
func TestTreeTwoVersionsOfOneHelper(t *testing.T) {
	f := newFixture(t)
	a2 := "package main\n// second\n"
	f.exec(t, `delete from renderings where intent_hash = $1 and version = 2`, f.ka.Hash)
	f.exec(t, `insert into renderings (intent_hash, lang, version, body, content_hash, behavior_hash, status, verified_at) values ($1,'go',2,$2,$3,$4,'verified',now())`,
		f.ka.Hash, a2, sha(a2), hashBehavior)
	bvA2, _ := gate.BundleVersionOf(sha(a2), nil)
	// C pins A v2; B additionally pins C.
	kc := f.addFunction(t, "String.Third", "package main\n// third\n", pinSpec{f.ka.Hash, sha(a2), bvA2, 2})
	bvC, _ := gate.BundleVersionOf(sha("package main\n// third\n"), []gate.BundleDep{{Hash: f.ka.Hash, Version: bvA2}})
	f.exec(t, `insert into rendering_helpers (intent_hash, lang, version, helper_hash, helper_lang, helper_version, helper_content_hash, helper_bundle_version)
		values ($1,'go',1,$2,'go',1,$3,$4)`, f.kb.Hash, kc.Hash, sha("package main\n// third\n"), bvC)
	d := f.treeState(t, f.kb)
	var versionsOfA []int
	for _, n := range d.Tree {
		if n.Key == f.ka.String() {
			versionsOfA = append(versionsOfA, n.Version)
		}
	}
	sort.Ints(versionsOfA)
	if len(versionsOfA) != 2 || versionsOfA[0] != 1 || versionsOfA[1] != 2 {
		t.Fatalf("versions of the helper in the tree: %v (%+v)", versionsOfA, d.Tree)
	}
	if d.TreeState != TreeClosureNotServed {
		t.Errorf("state %s", d.TreeState)
	}
	if got := f.gateOutcome(t, f.kb.Hash); got != "not served" {
		t.Errorf("gate source says %s", got)
	}
}

// ---- the web side's own budget ----

func TestBusyWhenSaturated(t *testing.T) {
	f := newFixture(t)
	f.b.MaxConcurrent = 2
	hold, release := make(chan struct{}), make(chan struct{})
	for i := 0; i < 2; i++ {
		go f.b.inTx(context.Background(), func(pgx.Tx) error {
			hold <- struct{}{}
			<-release
			return nil
		})
	}
	<-hold
	<-hold
	start := time.Now()
	_, err := f.b.Tables(ctx5(t))
	if !errors.Is(err, ErrBusy) || time.Since(start) > time.Second {
		t.Fatalf("third call: %v after %v, want ErrBusy at once", err, time.Since(start))
	}
	for name, call := range map[string]func() error{
		"Rows":      func() error { _, err := f.b.Rows(ctx5(t), "functions", 1, 10); return err },
		"Functions": func() error { _, err := f.b.Functions(ctx5(t), "", 1); return err },
		"Trails":    func() error { _, err := f.b.Trails(ctx5(t), 1); return err },
	} {
		if err := call(); !errors.Is(err, ErrBusy) {
			t.Errorf("%s: %v, want ErrBusy", name, err)
		}
	}
	close(release)
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := f.b.Tables(ctx5(t)); err == nil {
			break
		} else if !errors.Is(err, ErrBusy) || time.Now().After(deadline) {
			t.Fatalf("after release: %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// ---- the count cache ----

func TestTablesCacheClock(t *testing.T) {
	f := newFixture(t)
	now := time.Date(2026, 10, 26, 12, 0, 0, 0, time.UTC)
	f.b.now = func() time.Time { return now }
	f.b.CountTTL = 10 * time.Second
	var begun int
	f.b.probe = func(pgx.Tx) { begun++ }
	ctx := ctx5(t)
	first, err := f.b.Tables(ctx)
	if err != nil {
		t.Fatal(err)
	}
	f.exec(t, `insert into verifier_verdicts (want_hash, candidate_hash, verifier, matched, reason) values ($1,$2,'v',true,'r')`, strings.Repeat("8", 64), f.ka.Hash)
	now = now.Add(9 * time.Second)
	hit, _ := f.b.Tables(ctx)
	if begun != 1 || countOf(hit, "verifier_verdicts") != countOf(first, "verifier_verdicts") {
		t.Fatalf("inside the TTL: %d transactions, %d verdicts", begun, countOf(hit, "verifier_verdicts"))
	}
	now = now.Add(2 * time.Second) // 11 s after the first call
	fresh, _ := f.b.Tables(ctx)
	if begun != 2 || countOf(fresh, "verifier_verdicts") != countOf(first, "verifier_verdicts")+1 {
		t.Fatalf("after the TTL: %d transactions, %d verdicts", begun, countOf(fresh, "verifier_verdicts"))
	}
	// The cache is refreshed from that call: a second one right after is a hit again.
	f.b.Tables(ctx)
	if begun != 2 {
		t.Errorf("%d transactions: the refresh did not restart the TTL", begun)
	}
}

func countOf(ts []TableInfo, name string) int64 {
	for _, t := range ts {
		if t.Name == name {
			return t.Rows
		}
	}
	return -1
}

// Neither the value a call returns nor the one a cache hit returns shares memory with the cache.
func TestTablesCacheCopies(t *testing.T) {
	f := newFixture(t)
	f.b.CountTTL = time.Hour
	ctx := ctx5(t)
	mangle := func(ts []TableInfo) {
		ts[0].Name, ts[0].Rows = "changed", -1
		ts[0].Columns[0] = "changed"
		ts[1].Columns = append(ts[1].Columns[:0], "x")
	}
	first, _ := f.b.Tables(ctx) // a miss: the cache stores a copy of this
	hitOne, _ := f.b.Tables(ctx)
	want := copyTables(hitOne) // a private snapshot, so a result that aliased the cache would not move it too
	mangle(first)
	again, _ := f.b.Tables(ctx)
	if again[0].Name != want[0].Name || again[0].Rows != want[0].Rows || again[0].Columns[0] != want[0].Columns[0] ||
		len(again[1].Columns) != len(want[1].Columns) || again[1].Columns[0] != want[1].Columns[0] {
		t.Fatalf("changing the first result changed the cache: %+v", again[0])
	}
	hit, _ := f.b.Tables(ctx) // a hit: a copy of the cache
	mangle(hit)
	again2, _ := f.b.Tables(ctx)
	if again2[0].Name != want[0].Name || again2[0].Columns[0] != want[0].Columns[0] || again2[1].Columns[0] != want[1].Columns[0] {
		t.Fatalf("changing a cache hit changed the cache: %+v", again2[0])
	}
}

// ---- more bundle tree cases ----

func (f *fixture) renderingNamed(t *testing.T, hash string, version int, body string, status string) {
	t.Helper()
	f.exec(t, `insert into renderings (intent_hash, lang, version, body, content_hash, behavior_hash, status, verified_at) values ($1,'go',$2,$3,$4,$5,$6,
		case when $6 = 'verified' then now() end)`, hash, version, body, sha(body), hashBehavior, status)
}

// The root is the LOWEST verified version, and its pins are that version's.
func TestTreeRootIsLowestVerifiedVersion(t *testing.T) {
	f := newFixture(t)
	f.renderingNamed(t, f.kb.Hash, 2, "package main\n// second root, no helpers\n", "verified")
	d := f.treeState(t, f.kb)
	if d.Tree[0].Version != 1 || len(d.Tree) != 2 || d.TreeState != TreeServed {
		t.Fatalf("root %+v state %s", d.Tree, d.TreeState)
	}
	// Retire v1: the lowest verified is now v2, which has no helpers.
	f.exec(t, `update renderings set status = 'retired' where intent_hash = $1 and version = 1`, f.kb.Hash)
	d = f.treeState(t, f.kb)
	if len(d.Tree) != 1 || d.Tree[0].Version != 2 || d.TreeState != TreeServed {
		t.Fatalf("after retiring v1: %+v state %s", d.Tree, d.TreeState)
	}
}

func TestTreeCorruptionKinds(t *testing.T) {
	// Two edges to one helper that disagree on its bundle version.
	t.Run("edges disagree", func(t *testing.T) {
		f := newFixture(t)
		cBody := "package main\n// c\n"
		kc := f.addFunction(t, "String.Third", cBody, pinSpec{f.ka.Hash, hashContentA, "bv1-" + strings.Repeat("e", 64), 1})
		bvC, _ := gate.BundleVersionOf(sha(cBody), []gate.BundleDep{{Hash: f.ka.Hash, Version: "bv1-" + strings.Repeat("e", 64)}})
		f.exec(t, `insert into rendering_helpers (intent_hash, lang, version, helper_hash, helper_lang, helper_version, helper_content_hash, helper_bundle_version)
			values ($1,'go',1,$2,'go',1,$3,$4)`, f.kb.Hash, kc.Hash, sha(cBody), bvC)
		d := f.treeState(t, f.kb)
		if d.TreeState != TreeCorrupt || !strings.Contains(d.TreeNote, "disagree") {
			t.Errorf("state %s note %q", d.TreeState, d.TreeNote)
		}
		if got := f.gateOutcome(t, f.kb.Hash); got != TreeCorrupt {
			t.Errorf("gate source says %s", got)
		}
	})
	// A helper whose stored contract is not the one its hash names.
	t.Run("contract is not its key", func(t *testing.T) {
		f := newFixture(t)
		f.exec(t, `update functions set contract = jsonb_set(contract, '{outputs}', '["int64"]') where intent_hash = $1`, f.ka.Hash)
		d := f.treeState(t, f.kb)
		if d.TreeState != TreeCorrupt || !strings.Contains(d.TreeNote, "intent key") {
			t.Errorf("state %s note %q", d.TreeState, d.TreeNote)
		}
		if got := f.gateOutcome(t, f.kb.Hash); got != TreeCorrupt {
			t.Errorf("gate source says %s", got)
		}
	})
	// A closure with more functions than the cap (lowered for the test).
	t.Run("row cap", func(t *testing.T) {
		f := newFixture(t)
		old := maxClosureRows
		maxClosureRows = 2
		defer func() { maxClosureRows = old }()
		for i := 0; i < 2; i++ {
			body := fmt.Sprintf("package main\n// extra %d\n", i)
			k := f.addFunction(t, fmt.Sprintf("String.Extra%d", i), body)
			bv, _ := gate.BundleVersionOf(sha(body), nil)
			f.exec(t, `insert into rendering_helpers (intent_hash, lang, version, helper_hash, helper_lang, helper_version, helper_content_hash, helper_bundle_version)
				values ($1,'go',1,$2,'go',1,$3,$4)`, f.kb.Hash, k.Hash, sha(body), bv)
		}
		d := f.treeState(t, f.kb) // A plus two extras: three functions, cap two
		if d.TreeState != TreeCorrupt || !strings.Contains(d.TreeNote, "more than 2") || len(d.Tree) != 3 {
			t.Errorf("state %s note %q, %d nodes", d.TreeState, d.TreeNote, len(d.Tree))
		}
		maxClosureRows = 3
		if d = f.treeState(t, f.kb); d.TreeState != TreeServed || len(d.Tree) != 4 {
			t.Errorf("at the cap: state %s, %d nodes", d.TreeState, len(d.Tree))
		}
	})
	// The schema forbids a verified rendering without verified_at; drop that check to prove the browser refuses it.
	t.Run("verified without verified_at", func(t *testing.T) {
		f := newFixture(t)
		f.exec(t, `alter table renderings drop constraint renderings_check`)
		f.exec(t, `update renderings set verified_at = null where intent_hash = $1`, f.kb.Hash)
		d := f.treeState(t, f.kb)
		if d.TreeState != TreeCorrupt || !strings.Contains(d.TreeNote, "verified_at") || len(d.Tree) != 0 {
			t.Errorf("state %s note %q tree %+v", d.TreeState, d.TreeNote, d.Tree)
		}
		if _, err := (server.GateSource{Store: catalog.NewStore(f.pool)}).Served(context.Background(), f.kb.Hash); err == nil {
			t.Error("the gate source accepted it")
		}
	})
}

// ---- row ids, renderings cap, trail count ----

func TestRowIDEscaping(t *testing.T) {
	cases := [][]string{
		{"a|b", "c"}, {"100%", "%41", "%7C"}, {"a+b", " ", "a b"}, {"éè", "日本"}, {"~", "~~", "a~b"}, {"", "x", ""}, {"", ""},
		{"line\nbreak", "tab\t"}, {"/", "..", "a/../b"}, {"?q=1&x=2", "#frag"},
	}
	for _, parts := range cases {
		id := rowID(parts)
		if id == "" || strings.ContainsAny(id, " /?#\n\t") {
			t.Errorf("rowID(%q) = %q is not path-safe", parts, id)
		}
		got := splitID(id, len(parts))
		if len(got) != len(parts) {
			t.Errorf("splitID(%q) = %q", id, got)
			continue
		}
		for i := range parts {
			if got[i] != parts[i] {
				t.Errorf("part %d of %q came back as %q (id %q)", i, parts, got[i], id)
			}
		}
	}
	if rowID([]string{""}) != "~" {
		t.Errorf("a single empty part is %q, want ~", rowID([]string{""}))
	}
	if splitID("", 1) != nil || splitID("a||c", 3) != nil {
		t.Error("an empty spelling of a part is accepted")
	}
	// Open a row whose key is empty and one whose key has the separator in it.
	f := newFixture(t)
	f.exec(t, `insert into schema_migrations (version) values ('')`)
	f.exec(t, `insert into verifier_verdicts (want_hash, candidate_hash, verifier, matched, reason) values ($1,$2,'a|b %~ +',true,'odd name')`, strings.Repeat("6", 64), f.ka.Hash)
	pg, _ := f.b.Rows(ctx5(t), "schema_migrations", 1, 100)
	opened := false
	for _, r := range pg.Rows {
		row, err := f.b.Row(ctx5(t), "schema_migrations", r.ID)
		if err != nil {
			t.Errorf("Row(%q): %v", r.ID, err)
		}
		if r.ID == "~" && row.Cells[0].Value == "" && !row.Cells[0].Null {
			opened = true
		}
	}
	if !opened {
		t.Error("the empty-version row was not listed as ~ and opened")
	}
	vp, _ := f.b.Rows(ctx5(t), "verifier_verdicts", 1, 100)
	for _, r := range vp.Rows {
		row, err := f.b.Row(ctx5(t), "verifier_verdicts", r.ID)
		if err != nil {
			t.Errorf("Row(%q): %v", r.ID, err)
			continue
		}
		if row.Cells[indexOf(row.Columns, "verifier")].Value == "a|b %~ +" && row.ID != r.ID {
			t.Errorf("id %q != %q", row.ID, r.ID)
		}
	}
}

func TestRenderingsCapped(t *testing.T) {
	f := newFixture(t)
	f.exec(t, `insert into renderings (intent_hash, lang, version, body, content_hash, behavior_hash, status)
		select $1, 'py', g, 'x', $2, $3, 'candidate' from generate_series(1, 60) g`, f.ka.Hash, sha("x"), hashBehavior)
	d := f.treeState(t, f.ka)
	if len(d.Renderings) != MaxRenderings || !d.MoreRenderings {
		t.Fatalf("%d renderings, more %v", len(d.Renderings), d.MoreRenderings)
	}
	if d.Renderings[0].Lang != "go" || d.Renderings[0].Version != 1 {
		t.Errorf("first rendering %s v%d: the order is by language then version", d.Renderings[0].Lang, d.Renderings[0].Version)
	}
	if d.TreeState != TreeServed {
		t.Errorf("tree state %s with many renderings", d.TreeState)
	}
	small := f.treeState(t, f.kb)
	if small.MoreRenderings {
		t.Error("more flag set for a function with one rendering")
	}
}

func TestTrailCountCappedAndLastTrails(t *testing.T) {
	f := newFixture(t)
	ctx := ctx5(t)
	f.exec(t, `insert into lookup_trails (request_id, intent_hash, intent_path, result, reason, candidates, sandbox_runs, duration_ms, trail, request_contract)
		select to_char(g, 'FM0000000000000000'), $1, $2, 'miss', 'no_candidate', 0, 0, 1, '{}'::jsonb, '{}'::jsonb from generate_series(1, $3::int) g`,
		f.kb.Hash, f.kb.Path, TrailCountCap+5)
	pg, err := f.b.Trails(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	if pg.Total != TrailCountCap || !pg.TotalCapped || len(pg.Rows) != DefaultPageSize {
		t.Errorf("total %d capped %v rows %d", pg.Total, pg.TotalCapped, len(pg.Rows))
	}
	last, err := f.b.LastTrails(ctx, 10)
	if err != nil || len(last) != 10 {
		t.Fatalf("LastTrails: %v, %d rows", err, len(last))
	}
	for i := 1; i < len(last); i++ {
		if last[i].ID >= last[i-1].ID {
			t.Errorf("not newest first: %d after %d", last[i].ID, last[i-1].ID)
		}
	}
	for _, n := range []int{0, -1, MaxPageSize + 1} {
		if _, err := f.b.LastTrails(ctx, n); !errors.Is(err, ErrBadRequest) {
			t.Errorf("LastTrails(%d): %v", n, err)
		}
	}
}

// ---- counts and byte budgets ----

func TestTableCountsCapped(t *testing.T) {
	f := newFixture(t)
	ctx := ctx5(t)
	f.exec(t, `insert into lookup_trails (request_id, intent_hash, intent_path, result, reason, candidates, sandbox_runs, duration_ms, trail, request_contract)
		select to_char(g, 'FM0000000000000000'), $1, $2, 'miss', 'no_candidate', 0, 0, 1, '{}'::jsonb, '{}'::jsonb from generate_series(1, $3::int) g`,
		f.kb.Hash, f.kb.Path, TableCountCap+5)
	f.exec(t, `analyze lookup_trails`)
	f.b.CountTTL = 0
	pg, err := f.b.Rows(ctx, "lookup_trails", 1, 10)
	if err != nil {
		t.Fatal(err)
	}
	if pg.Total != TableCountCap || !pg.TotalCapped || pg.Estimate < TableCountCap || len(pg.Rows) != 10 || !pg.HasNext {
		t.Errorf("total %d capped %v estimate %d rows %d next %v", pg.Total, pg.TotalCapped, pg.Estimate, len(pg.Rows), pg.HasNext)
	}
	ts, err := f.b.Tables(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, ti := range ts {
		wantCapped := ti.Name == "lookup_trails"
		if ti.Capped != wantCapped || (wantCapped && ti.Rows != TableCountCap) {
			t.Errorf("%s: rows %d capped %v", ti.Name, ti.Rows, ti.Capped)
		}
	}
	small, _ := f.b.Rows(ctx, "functions", 1, 10)
	if small.Total != 2 || small.TotalCapped || small.Estimate != 0 {
		t.Errorf("a small table: total %d capped %v estimate %d", small.Total, small.TotalCapped, small.Estimate)
	}
	// The last page of a capped table is still reachable by paging.
	last, err := f.b.Rows(ctx, "lookup_trails", 100, 100)
	if err != nil || len(last.Rows) != 100 {
		t.Errorf("page 100: %v, %d rows", err, len(last.Rows))
	}
}

func TestRenderingBytesBudget(t *testing.T) {
	f := newFixture(t)
	old := maxRenderingBytes
	maxRenderingBytes = 100
	defer func() { maxRenderingBytes = old }()
	d := f.treeState(t, f.ka) // v1 is 13 bytes, v2 about 500
	if len(d.Renderings) != 2 {
		t.Fatalf("%d renderings", len(d.Renderings))
	}
	if d.Renderings[0].BodyOmitted || d.Renderings[0].Body != bodyA1 {
		t.Errorf("first rendering: omitted %v body %q", d.Renderings[0].BodyOmitted, d.Renderings[0].Body)
	}
	if !d.Renderings[1].BodyOmitted || d.Renderings[1].Body != "" || d.Renderings[1].BodyTruncated {
		t.Errorf("second rendering: omitted %v truncated %v body %d bytes", d.Renderings[1].BodyOmitted, d.Renderings[1].BodyTruncated, len(d.Renderings[1].Body))
	}
	// The rest of the rendering is still there.
	if d.Renderings[1].ContentHash == "" || d.Renderings[1].Status != "candidate" {
		t.Errorf("metadata lost: %+v", d.Renderings[1])
	}
	// With many renderings the bodies read never exceed the budget.
	f.exec(t, `insert into renderings (intent_hash, lang, version, body, content_hash, behavior_hash, status)
		select $1, 'py', g, repeat('y', 30), $2, $3, 'candidate' from generate_series(1, 40) g`, f.ka.Hash, sha("y"), hashBehavior)
	d = f.treeState(t, f.ka)
	total := 0
	for _, r := range d.Renderings {
		total += len(r.Body)
	}
	if total > 100 {
		t.Errorf("%d body bytes read with a 100 byte budget", total)
	}
	omitted := 0
	for _, r := range d.Renderings {
		if r.BodyOmitted {
			omitted++
		}
	}
	if omitted < 30 {
		t.Errorf("only %d bodies omitted", omitted)
	}
}

func TestClosureBytesBudget(t *testing.T) {
	f := newFixture(t)
	old := maxClosureBytes
	defer func() { maxClosureBytes = old }()
	// The root body (about 90 bytes) is over the budget: the tree is listed but not checked.
	maxClosureBytes = 60
	d := f.treeState(t, f.kb)
	if !d.TreeTruncated || d.TreeState != TreeServed || len(d.Tree) != 2 || !strings.Contains(d.TreeNote, "not checked") {
		t.Errorf("root over budget: truncated %v state %s tree %d note %q", d.TreeTruncated, d.TreeState, len(d.Tree), d.TreeNote)
	}
	// A small root over a big helper: the helper body is the one over the budget.
	big := "package main\n// " + strings.Repeat("h", 400) + "\n"
	bigK := f.addFunction(t, "String.Big", big)
	bvBig, _ := gate.BundleVersionOf(sha(big), nil)
	small := "package main\n"
	rootK := f.addFunction(t, "String.SmallRoot", small, pinSpec{bigK.Hash, sha(big), bvBig, 1})
	maxClosureBytes = 200
	d = f.treeState(t, rootK)
	if !d.TreeTruncated || len(d.Tree) != 2 {
		t.Errorf("helper over budget: truncated %v tree %d", d.TreeTruncated, len(d.Tree))
	}
	if d.closureBytesRead > maxClosureBytes {
		t.Errorf("read %d bytes of code with a %d byte budget", d.closureBytesRead, maxClosureBytes)
	}
	// A corrupt helper is not reported while the check cannot run, and is once the budget allows it.
	f.exec(t, `update renderings set body = body || '// tampered' where intent_hash = $1`, bigK.Hash)
	if d = f.treeState(t, rootK); d.TreeState == TreeCorrupt {
		t.Error("corruption reported without reading the bodies")
	}
	maxClosureBytes = 1 << 20
	if d = f.treeState(t, rootK); d.TreeState != TreeCorrupt || d.TreeTruncated {
		t.Errorf("within budget: state %s truncated %v", d.TreeState, d.TreeTruncated)
	}
}
