package browse

import (
	"context"
	"fmt"
	"net/url"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
)

type kind int

const (
	kText kind = iota
	kJSON
	kDims // vector_dims of the embedding: the vector itself is never read
)

type column struct {
	name string // shown name
	sql  string // expression selected, built only from constants
	kind kind
}

type pkCol struct {
	name string
	typ  string // cast applied to the bound id part: text, bpchar, int, bigint
}

type tableDef struct {
	name string
	cols []column
	pk   []pkCol
}

func cols(names ...string) []column {
	out := make([]column, len(names))
	for i, n := range names {
		out[i] = column{name: n, sql: `"` + n + `"`}
	}
	return out
}

func jsonCol(c []column, names ...string) []column {
	for i := range c {
		for _, n := range names {
			if c[i].name == n {
				c[i].kind = kJSON
			}
		}
	}
	return c
}

// tables is the whitelist, sorted by name. It holds every catalog table except the ones in excludedTables.
// Nothing in the catalog holds a token, a password or another credential; the one column that must not be read is
// functions.embedding, which is replaced by its dimension. schema_migrations shows version names only.
var tables = []tableDef{
	{name: "build_attempts", cols: cols("build_id", "attempt", "status", "rendering_version", "detail", "duration_ms", "created_at"),
		pk: []pkCol{{"build_id", "bpchar"}, {"attempt", "int"}}},
	{name: "builds", cols: cols("id", "intent_hash", "lang", "origin", "status", "translator", "reference_version", "version",
		"error_class", "created_at", "started_at", "finished_at", "kind", "vectors_source", "vectors_proposed", "vectors_accepted",
		"correlation", "prov_project", "prov_run_id", "prov_leaf_id"), pk: []pkCol{{"id", "bpchar"}}},
	{name: "functions", cols: append(jsonCol(cols("intent_hash", "intent_path", "canonical", "contract"), "contract"),
		column{name: "embedding_dims", sql: `vector_dims("embedding")`, kind: kDims}, column{name: "embedding_model", sql: `"embedding_model"`},
		column{name: "created_at", sql: `"created_at"`}), pk: []pkCol{{"intent_hash", "bpchar"}}},
	{name: "lookup_trails", cols: jsonCol(cols("id", "request_id", "created_at", "intent_hash", "intent_path", "result", "reason", "hit_hash",
		"hit_version", "bundle_version", "pinned", "candidates", "sandbox_runs", "duration_ms", "trail", "request_contract", "request_vectors"),
		"trail", "request_contract", "request_vectors"), pk: []pkCol{{"id", "bigint"}}},
	{name: "rendering_helpers", cols: cols("intent_hash", "lang", "version", "helper_hash", "helper_lang", "helper_version",
		"helper_content_hash", "helper_bundle_version", "created_at"),
		pk: []pkCol{{"intent_hash", "bpchar"}, {"lang", "text"}, {"version", "int"}, {"helper_hash", "bpchar"}}},
	{name: "rendering_provenance", cols: cols("intent_hash", "lang", "version", "project", "run_id", "leaf_id", "source", "recorded_at"),
		pk: []pkCol{{"intent_hash", "bpchar"}, {"lang", "text"}, {"version", "int"}, {"project", "text"}, {"run_id", "text"}, {"leaf_id", "text"}}},
	{name: "renderings", cols: cols("intent_hash", "lang", "version", "body", "content_hash", "behavior_hash", "status", "verified_at", "created_at"),
		pk: []pkCol{{"intent_hash", "bpchar"}, {"lang", "text"}, {"version", "int"}}},
	{name: "schema_migrations", cols: cols("version"), pk: []pkCol{{"version", "text"}}},
	{name: "test_vectors", cols: jsonCol(cols("intent_hash", "vectors", "created_at", "source", "proposer", "confirmed_at", "confirmed_by"), "vectors"),
		pk: []pkCol{{"intent_hash", "bpchar"}}},
	{name: "verifier_verdicts", cols: cols("want_hash", "candidate_hash", "verifier", "matched", "reason", "created_at"),
		pk: []pkCol{{"want_hash", "bpchar"}, {"candidate_hash", "bpchar"}, {"verifier", "text"}}},
}

// excludedTables are objects of the catalog schema the browser does not show: miss_log is a view over
// lookup_trails, whose rows are shown there.
var excludedTables = map[string]bool{"miss_log": true}

// hiddenColumns are catalog columns the browser does not show, with the reason: schema_migrations is shown as
// version names only.
var hiddenColumns = map[string]bool{"schema_migrations.applied_at": true}

// classified reports whether column col of catalog table tbl is shown, either as itself or (embedding) as its dimension.
func classified(tbl, col string) bool {
	if hiddenColumns[tbl+"."+col] {
		return true
	}
	for _, t := range tables {
		if t.name != tbl {
			continue
		}
		if tbl == "functions" && col == "embedding" {
			return true
		}
		for _, c := range t.cols {
			if c.name == col {
				return true
			}
		}
	}
	return false
}

func lookupTable(name string) (*tableDef, error) {
	for i := range tables {
		if tables[i].name == name {
			return &tables[i], nil
		}
	}
	return nil, ErrUnknownTable
}

// jsonFlags marks the columns that hold JSON, so a page can pretty-print them.
func (t *tableDef) jsonFlags() []bool {
	out := make([]bool, len(t.cols))
	for i, c := range t.cols {
		out[i] = c.kind == kJSON
	}
	return out
}

func (t *tableDef) columnNames() []string {
	out := make([]string, len(t.cols))
	for i, c := range t.cols {
		out[i] = c.name
	}
	return out
}

// selectList is the select list for the table: per column a prefix of at most limit characters (so at most 4 times
// limit bytes come back) and whether the value is longer than limit bytes. scanCells cuts the prefix to limit bytes.
// The limit is bound as parameter $limitParam; the expressions are constants of this package.
func (t *tableDef) selectList(limitParam int) string {
	var parts []string
	for _, c := range t.cols {
		expr := c.sql + "::text"
		parts = append(parts, fmt.Sprintf("left(%s, $%d)", expr, limitParam), fmt.Sprintf("octet_length(%s) > $%d", expr, limitParam))
	}
	return strings.Join(parts, ", ")
}

// makeCells turns the scanned prefixes and flags into cells cut at limit bytes.
func makeCells(vals []*string, flags []*bool, limit int) []Cell {
	cells := make([]Cell, len(vals))
	for i := range cells {
		if vals[i] == nil {
			cells[i].Null = true
			continue
		}
		v, cut := capText(*vals[i], limit)
		cells[i] = Cell{Value: v, Truncated: cut || (flags[i] != nil && *flags[i])}
	}
	return cells
}

// pkOrder orders by the table's own columns, qualified: an unqualified name would resolve to an output column of
// the same name, which the select list casts to text.
func (t *tableDef) pkOrder() string {
	parts := make([]string, len(t.pk))
	for i, p := range t.pk {
		parts[i] = `"` + t.name + `"."` + p.name + `"`
	}
	return strings.Join(parts, ", ")
}

func (t *tableDef) pkText() string {
	parts := make([]string, len(t.pk))
	for i, p := range t.pk {
		parts[i] = `"` + p.name + `"::text`
	}
	return strings.Join(parts, ", ")
}

// rowID joins the primary key parts with "|". Each part is query-escaped (so "|", "%", "+" and spaces never collide
// with the separator), "~" is escaped too, and an empty part is written as a bare "~", so every part, a single empty
// one included, has a non-empty spelling that fits in a URL path segment.
func rowID(parts []string) string {
	esc := make([]string, len(parts))
	for i, p := range parts {
		if p == "" {
			esc[i] = "~"
			continue
		}
		esc[i] = strings.ReplaceAll(url.QueryEscape(p), "~", "%7E")
	}
	return strings.Join(esc, "|")
}

// splitID is the inverse of rowID (an empty part, written "~", round-trips); it returns nil when the id does not have n parts or
// holds text Postgres would refuse.
func splitID(id string, n int) []string {
	parts := strings.Split(id, "|")
	if len(parts) != n {
		return nil
	}
	for i, p := range parts {
		if p == "" {
			return nil // "~" is the only spelling of an empty part
		}
		if p == "~" {
			parts[i] = ""
			continue
		}
		u, err := url.QueryUnescape(p)
		if err != nil || !validText(u) {
			return nil
		}
		parts[i] = u
	}
	return parts
}

// TableInfo is one whitelisted table: its shown columns and row count.
type TableInfo struct {
	Name    string
	Columns []string
	Rows    int64 // at most TableCountCap
	Capped  bool  // there are TableCountCap rows or more
}

// countCapped counts the rows of whitelisted table t up to TableCountCap and reports whether it stopped there.
func countCapped(ctx context.Context, tx pgx.Tx, t *tableDef) (n int64, capped bool, err error) {
	err = tx.QueryRow(ctx, `select count(*) from (select 1 from "`+t.name+`" limit $1) c`, TableCountCap+1).Scan(&n)
	if err != nil {
		return 0, false, fmt.Errorf("count %s: %w", t.name, err)
	}
	if n > TableCountCap {
		return TableCountCap, true, nil
	}
	return n, false, nil
}

// estimateRows is the planner's row estimate for whitelisted table t (0 when it has never been analyzed).
func estimateRows(ctx context.Context, tx pgx.Tx, t *tableDef) int64 {
	var n int64
	if err := tx.QueryRow(ctx, `select coalesce((select reltuples::bigint from pg_class where oid = to_regclass($1)), 0)`, t.name).Scan(&n); err != nil || n < 0 {
		return 0
	}
	return n
}

// Tables returns the whitelisted tables with their columns and exact row counts, sorted by name. The counts are
// reused for CountTTL, so a page that lists them does not run a count on every table at every view.
func (b *Browser) Tables(ctx context.Context) ([]TableInfo, error) {
	b.mu.Lock()
	if b.counts != nil && b.CountTTL > 0 && b.clock().Sub(b.countsAt) < b.CountTTL {
		out := copyTables(b.counts)
		b.mu.Unlock()
		return out, nil
	}
	b.mu.Unlock()
	var out []TableInfo
	err := b.inTx(ctx, func(tx pgx.Tx) error {
		for i := range tables {
			t := &tables[i]
			n, capped, err := countCapped(ctx, tx, t)
			if err != nil {
				return err
			}
			out = append(out, TableInfo{Name: t.name, Columns: t.columnNames(), Rows: n, Capped: capped})
		}
		return nil
	})
	if err == nil {
		b.mu.Lock()
		b.counts, b.countsAt = copyTables(out), b.clock()
		b.mu.Unlock()
	}
	return out, err
}

// copyTables copies the slice and each Columns slice, so neither the cache nor a caller can change the other's.
func copyTables(in []TableInfo) []TableInfo {
	out := make([]TableInfo, len(in))
	for i, t := range in {
		out[i] = TableInfo{Name: t.Name, Columns: append([]string(nil), t.Columns...), Rows: t.Rows, Capped: t.Capped}
	}
	return out
}

// RowView is one listed row: its id for Row and its cells in column order.
type RowView struct {
	ID    string
	Cells []Cell
}

// Page is one page of raw rows in primary key order.
type Page struct {
	Table    string
	Columns  []string
	JSON     []bool // JSON[i]: column i holds JSON
	Page     int
	PageSize int
	Total    int64 // at most TableCountCap
	// TotalCapped is set when the table has TableCountCap rows or more; Estimate is then the planner's estimate (0
	// when unknown).
	TotalCapped bool
	Estimate    int64
	HasNext     bool
	Rows        []RowView
}

func scanCells(rows pgx.Rows, n, limit int) ([]Cell, error) {
	vals := make([]*string, n)
	flags := make([]*bool, n)
	dest := make([]any, 0, 2*n)
	for i := 0; i < n; i++ {
		dest = append(dest, &vals[i], &flags[i])
	}
	if err := rows.Scan(dest...); err != nil {
		return nil, err
	}
	return makeCells(vals, flags, limit), nil
}

// Rows returns page (1 based) of the raw rows of a whitelisted table in primary key order, size capped at
// MaxPageSize. Long values are cut at ListCellLimit characters and flagged; Row returns them whole.
func (b *Browser) Rows(ctx context.Context, table string, page, size int) (Page, error) {
	t, err := lookupTable(table)
	if err != nil {
		return Page{}, err
	}
	page, size, err = checkPage(page, size)
	if err != nil {
		return Page{}, err
	}
	out := Page{Table: t.name, Columns: t.columnNames(), JSON: t.jsonFlags(), Page: page, PageSize: size}
	err = b.inTx(ctx, func(tx pgx.Tx) error {
		var err error
		if out.Total, out.TotalCapped, err = countCapped(ctx, tx, t); err != nil {
			return err
		}
		if out.TotalCapped {
			out.Estimate = estimateRows(ctx, tx, t)
		}
		q := `select ` + t.pkText() + `, ` + t.selectList(1) + ` from "` + t.name + `" order by ` + t.pkOrder() +
			` limit $2 offset $3`
		rows, err := tx.Query(ctx, q, ListCellLimit, size+1, (page-1)*size)
		if err != nil {
			return fmt.Errorf("select %s: %w", t.name, err)
		}
		defer rows.Close()
		for rows.Next() {
			ids := make([]string, len(t.pk))
			dest := make([]any, 0, len(t.pk)+2*len(t.cols))
			for i := range ids {
				dest = append(dest, &ids[i])
			}
			vals := make([]*string, len(t.cols))
			flags := make([]*bool, len(t.cols))
			for i := range vals {
				dest = append(dest, &vals[i], &flags[i])
			}
			if err := rows.Scan(dest...); err != nil {
				return fmt.Errorf("scan %s: %w", t.name, err)
			}
			if len(out.Rows) == size {
				out.HasNext = true
				break
			}
			out.Rows = append(out.Rows, RowView{ID: rowID(ids), Cells: makeCells(vals, flags, ListCellLimit)})
		}
		return rows.Err()
	})
	return out, err
}

// RowDetail is one row with its values cut only at RowCellLimit bytes.
type RowDetail struct {
	Table   string
	ID      string
	Columns []string
	JSON    []bool // JSON[i]: column i holds JSON
	Cells   []Cell
}

// Row returns one row of a whitelisted table by the id Rows gave it. An id that does not match is ErrNotFound.
func (b *Browser) Row(ctx context.Context, table, id string) (RowDetail, error) {
	t, err := lookupTable(table)
	if err != nil {
		return RowDetail{}, err
	}
	parts := splitID(id, len(t.pk))
	if parts == nil {
		return RowDetail{}, ErrNotFound
	}
	args := []any{RowCellLimit}
	conds := make([]string, len(t.pk))
	for i, p := range t.pk {
		var v any = parts[i]
		switch p.typ {
		case "int":
			n, err := strconv.ParseInt(parts[i], 10, 32)
			if err != nil {
				return RowDetail{}, ErrNotFound
			}
			v = int32(n)
		case "bigint":
			n, err := strconv.ParseInt(parts[i], 10, 64)
			if err != nil {
				return RowDetail{}, ErrNotFound
			}
			v = n
		}
		args = append(args, v)
		conds[i] = fmt.Sprintf(`"%s" = $%d::%s`, p.name, i+2, p.typ)
	}
	out := RowDetail{Table: t.name, ID: rowID(parts), Columns: t.columnNames(), JSON: t.jsonFlags()}
	err = b.inTx(ctx, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `select `+t.selectList(1)+` from "`+t.name+`" where `+strings.Join(conds, " and "), args...)
		if err != nil {
			return fmt.Errorf("select %s row: %w", t.name, err)
		}
		defer rows.Close()
		if !rows.Next() {
			if err := rows.Err(); err != nil {
				return err
			}
			return ErrNotFound
		}
		out.Cells, err = scanCells(rows, len(t.cols), RowCellLimit)
		return err
	})
	return out, err
}

// TableSpec is one whitelisted table and the columns the pages show for it (the shown names, so functions has
// embedding_dims and not embedding). It needs no database: the UI uses it to check that every table and column has a
// plain-language description.
type TableSpec struct {
	Name    string
	Columns []string
}

// Whitelist returns the whitelisted tables with their shown columns, sorted by table name.
func Whitelist() []TableSpec {
	out := make([]TableSpec, len(tables))
	for i := range tables {
		out[i] = TableSpec{Name: tables[i].name, Columns: tables[i].columnNames()}
	}
	return out
}
