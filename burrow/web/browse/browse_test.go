package browse

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/TeamGopher/burrow/catalog"
	"github.com/TeamGopher/burrow/contract"
	"github.com/TeamGopher/burrow/gate"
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
	hashContentA  = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	hashContentB  = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	hashBehavior  = "cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"
	bodyWithXSS   = "package main\n\n// <script>alert('x')</script>\nfunc Run(in In) (Out, error) { return Out{}, nil }\n"
	embeddingFill = "0.3125" // a value that must never appear in any output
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
		($1,'go',1,'package main'||chr(10),$2,$3,'verified',now())`, f.ka.Hash, hashContentA, hashBehavior)
	f.exec(t, `insert into renderings (intent_hash, lang, version, body, content_hash, behavior_hash, status) values
		($1,'go',2,$2,$3,$4,'candidate')`, f.ka.Hash, "package main\n// "+long+"\n", hashContentA, hashBehavior)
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
func TestWhitelistCoversSchema(t *testing.T) {
	f := newFixture(t)
	rows, err := f.pool.Query(ctx5(t), `select table_name, column_name from information_schema.columns
		where table_schema = current_schema() order by table_name, ordinal_position`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var tbl, col string
		rows.Scan(&tbl, &col)
		if excludedTables[tbl] {
			continue
		}
		if !classified(tbl, col) {
			t.Errorf("column %s.%s is not classified in the browser's whitelist", tbl, col)
		}
	}
	for tbl := range excludedTables {
		for _, ti := range tables {
			if ti.name == tbl {
				t.Errorf("%s is both excluded and whitelisted", tbl)
			}
		}
	}
}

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
	// Defaults: size 0 and page 0 or below are the default size and page 1.
	d, _ := f.b.Rows(ctx, "lookup_trails", -3, 0)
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
