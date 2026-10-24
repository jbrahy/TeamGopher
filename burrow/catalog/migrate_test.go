package catalog

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"os"
	"sort"
	"testing"
	"time"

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
