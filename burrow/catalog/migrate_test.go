package catalog

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"os"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

const testSchemaPrefix = "burrow_test_"

// newTestPool returns a pool whose search_path is a fresh throwaway schema
// (plus public), dropped at cleanup. It skips when BURROW_TEST_DSN is unset.
func newTestPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv("BURROW_TEST_DSN")
	if dsn == "" {
		t.Skip("BURROW_TEST_DSN not set")
	}
	ctx := context.Background()

	buf := make([]byte, 8)
	if _, err := rand.Read(buf); err != nil {
		t.Fatalf("random schema suffix: %v", err)
	}
	schema := testSchemaPrefix + hex.EncodeToString(buf)

	admin, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("connect admin pool failed: %v", err)
	}
	if err := admin.Ping(ctx); err != nil {
		admin.Close()
		t.Fatalf("ping admin pool failed: %v", err)
	}
	if _, err := admin.Exec(ctx, "CREATE SCHEMA "+schema+"; COMMENT ON SCHEMA "+schema+" IS 'burrow_test_created="+time.Now().UTC().Format(time.RFC3339)+"'"); err != nil {
		admin.Close()
		t.Fatalf("create test schema failed: %v", err)
	}
	t.Cleanup(func() {
		if _, err := admin.Exec(context.Background(), "DROP SCHEMA "+schema+" CASCADE"); err != nil {
			t.Errorf("drop test schema failed: %v", err)
		}
		admin.Close()
	})

	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal("parse dsn failed")
	}
	cfg.ConnConfig.RuntimeParams["search_path"] = schema + ",public"
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal("connect test pool failed")
	}
	t.Cleanup(pool.Close)
	var got string
	if err := pool.QueryRow(ctx, "SELECT current_schema()").Scan(&got); err != nil {
		t.Fatalf("select current_schema failed: %v", err)
	}
	if got != schema {
		t.Fatalf("current_schema = %q, want %q", got, schema)
	}
	return pool
}

func TestMigrationFilesSorted(t *testing.T) {
	names, err := migrationFiles()
	if err != nil {
		t.Fatal(err)
	}
	if len(names) == 0 {
		t.Fatal("no embedded migrations")
	}
	if !sort.StringsAreSorted(names) {
		t.Fatalf("migrations not sorted: %v", names)
	}
}

func TestMigrateFreshSchema(t *testing.T) {
	pool := newTestPool(t)
	ctx := context.Background()

	n, err := migrate(ctx, pool)
	if err != nil {
		t.Fatalf("migrate: %v", err)
	}
	if n == 0 {
		t.Fatal("fresh schema applied zero migrations")
	}

	cases := []struct {
		name  string
		query string
	}{
		{"functions table", `select count(*) from pg_tables where schemaname = current_schema() and tablename = 'functions'`},
		{"schema_migrations table", `select count(*) from pg_tables where schemaname = current_schema() and tablename = 'schema_migrations'`},
		{"intent_path index", `select count(*) from pg_indexes where schemaname = current_schema() and indexname = 'functions_intent_path_idx'`},
		{"embedding index", `select count(*) from pg_indexes where schemaname = current_schema() and indexname = 'functions_embedding_idx'`},
		{"version recorded", `select count(*) from schema_migrations where version = '0001_init.sql'`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var got int
			if err := pool.QueryRow(ctx, c.query).Scan(&got); err != nil {
				t.Fatal(err)
			}
			if got != 1 {
				t.Fatalf("count = %d, want 1", got)
			}
		})
	}
}

func TestMigrateTwiceIsNoop(t *testing.T) {
	pool := newTestPool(t)
	ctx := context.Background()

	if err := Migrate(ctx, pool); err != nil {
		t.Fatalf("first migrate: %v", err)
	}
	n, err := migrate(ctx, pool)
	if err != nil {
		t.Fatalf("second migrate: %v", err)
	}
	if n != 0 {
		t.Fatalf("second run applied %d files, want 0", n)
	}
}

func TestMigration0007Applies(t *testing.T) {
	pool := newTestPool(t)
	ctx := context.Background()
	// Apply 0001 to 0006 only, then store a build row the way 0006 left the table.
	if _, err := pool.Exec(ctx, `create table if not exists schema_migrations (
		version text primary key,
		applied_at timestamptz not null default now())`); err != nil {
		t.Fatal(err)
	}
	names, err := migrationFiles()
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range names {
		if name >= "0007" {
			break
		}
		if ok, err := applyOne(ctx, pool, name); err != nil || !ok {
			t.Fatalf("apply %s: %v %v", name, ok, err)
		}
	}
	s := NewStore(pool)
	key, _, err := s.Put(ctx, loadFixture(t, "retry_a.json"))
	if err != nil {
		t.Fatal(err)
	}
	id := strings.Repeat("ab", 16)
	if _, err := pool.Exec(ctx,
		`insert into builds (id, intent_hash, lang, origin, status, translator, kind)
		 values ($1, $2, 'go', 'cli', 'queued', 'gen', 'generate')`, id, key.Hash); err != nil {
		t.Fatal(err)
	}

	if n, err := migrate(ctx, pool); err != nil || n != 1 {
		t.Fatalf("migrate 0007: n=%d err=%v", n, err)
	}
	cases := []struct {
		name  string
		query string
	}{
		{"lookup_trails", `select count(*) from pg_tables where schemaname = current_schema() and tablename = 'lookup_trails'`},
		{"rendering_provenance", `select count(*) from pg_tables where schemaname = current_schema() and tablename = 'rendering_provenance'`},
		{"miss_log view", `select count(*) from pg_views where schemaname = current_schema() and viewname = 'miss_log'`},
		{"miss index", `select count(*) from pg_indexes where schemaname = current_schema() and indexname = 'lookup_trails_miss_idx'`},
		{"provenance index", `select count(*) from pg_indexes where schemaname = current_schema() and indexname = 'rendering_provenance_recent_idx'`},
		{"recorded", `select count(*) from schema_migrations where version = '0007_lookup_gate.sql'`},
	}
	for _, c := range cases {
		var got int
		if err := pool.QueryRow(ctx, c.query).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if got != 1 {
			t.Fatalf("%s: count = %d, want 1", c.name, got)
		}
	}
	for _, col := range []string{"prov_project", "prov_run_id", "prov_leaf_id"} {
		var got int
		if err := pool.QueryRow(ctx,
			`select count(*) from information_schema.columns where table_schema = current_schema()
			 and table_name = 'builds' and column_name = $1 and data_type = 'text' and is_nullable = 'YES'`, col).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if got != 1 {
			t.Fatalf("column %s: count = %d, want 1", col, got)
		}
	}
	b, err := s.GetBuild(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if b.Provenance != nil || b.Kind != "generate" || b.Status != "queued" {
		t.Fatalf("existing build after 0007: %+v", b)
	}
	if n, err := migrate(ctx, pool); err != nil || n != 0 {
		t.Fatalf("second migrate: n=%d err=%v", n, err)
	}
}

// 0007 sets a 5 s lock_timeout, so an open transaction holding builds fails the migration fast instead of queueing
// every build behind the ALTER TABLE.
func TestMigration0007LockTimeout(t *testing.T) {
	pool := newTestPool(t)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `create table if not exists schema_migrations (
		version text primary key,
		applied_at timestamptz not null default now())`); err != nil {
		t.Fatal(err)
	}
	names, err := migrationFiles()
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range names {
		if name >= "0007" {
			break
		}
		if ok, err := applyOne(ctx, pool, name); err != nil || !ok {
			t.Fatalf("apply %s: %v %v", name, ok, err)
		}
	}
	blocker, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = blocker.Rollback(ctx) }()
	if _, err := blocker.Exec(ctx, `select count(*) from builds`); err != nil {
		t.Fatal(err)
	}
	mctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	start := time.Now()
	_, err = migrate(mctx, pool)
	var pe *pgconn.PgError
	if !errors.As(err, &pe) || pe.Code != "55P03" {
		t.Fatalf("migrate with builds held: err %v, want lock_not_available (55P03)", err)
	}
	if d := time.Since(start); d > 15*time.Second {
		t.Fatalf("migrate took %v", d)
	}
	_ = blocker.Rollback(ctx)
	var n int
	if err := pool.QueryRow(ctx, `select count(*) from schema_migrations where version = '0007_lookup_gate.sql'`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("0007 recorded after a failed migrate: n=%d err=%v", n, err)
	}
}

func TestMigration0003EmbeddingModel(t *testing.T) {
	pool := newTestPool(t)
	ctx := context.Background()
	if err := Migrate(ctx, pool); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	if err := Migrate(ctx, pool); err != nil {
		t.Fatalf("second migrate: %v", err)
	}
	cases := []struct {
		name  string
		query string
	}{
		{"column", `select count(*) from information_schema.columns where table_schema = current_schema() and table_name = 'functions' and column_name = 'embedding_model' and data_type = 'text' and is_nullable = 'YES'`},
		{"index", `select count(*) from pg_indexes where schemaname = current_schema() and indexname = 'functions_embedding_model_idx'`},
		{"recorded", `select count(*) from schema_migrations where version = '0003_embedding_model.sql'`},
	}
	for _, c := range cases {
		var got int
		if err := pool.QueryRow(ctx, c.query).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if got != 1 {
			t.Fatalf("%s: count = %d, want 1", c.name, got)
		}
	}
}
