package catalog

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

func randomSchemaName(t *testing.T) string {
	t.Helper()
	buf := make([]byte, 8)
	if _, err := rand.Read(buf); err != nil {
		t.Fatal(err)
	}
	return testSchemaPrefix + hex.EncodeToString(buf)
}

// mkSchema creates schema name and registers a cleanup that drops it if the
// sweep did not.
func mkSchema(t *testing.T, pool *pgxpool.Pool, name string, stmts ...string) {
	t.Helper()
	ctx := context.Background()
	id := pgx.Identifier{name}.Sanitize()
	if _, err := pool.Exec(ctx, "CREATE SCHEMA "+id); err != nil {
		t.Fatalf("create schema failed: %v", err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), "DROP SCHEMA IF EXISTS "+id+" CASCADE") })
	for _, s := range stmts {
		if _, err := pool.Exec(ctx, strings.ReplaceAll(s, "$S", id)); err != nil {
			t.Fatalf("setup %q failed: %v", s, err)
		}
	}
}

func schemaExists(t *testing.T, pool *pgxpool.Pool, name string) bool {
	t.Helper()
	var ok bool
	if err := pool.QueryRow(context.Background(),
		`select exists (select 1 from pg_namespace where nspname = $1)`, name).Scan(&ok); err != nil {
		t.Fatal(err)
	}
	return ok
}

const migTable = `CREATE TABLE $S.schema_migrations (version text primary key, applied_at timestamptz not null default now())`

func TestSweepTestSchemas(t *testing.T) {
	pool := newTestPool(t)
	ctx := context.Background()

	fresh, aged := randomSchemaName(t), randomSchemaName(t)
	noTableRel, noTableEmpty := randomSchemaName(t), randomSchemaName(t)
	emptyMig := randomSchemaName(t)
	mkSchema(t, pool, fresh, migTable, `INSERT INTO $S.schema_migrations (version) VALUES ('0001')`)
	mkSchema(t, pool, aged, migTable,
		`INSERT INTO $S.schema_migrations (version, applied_at) VALUES ('0001', now() - interval '3 days'), ('0002', now())`)
	mkSchema(t, pool, noTableRel, `CREATE TABLE $S.t (x int)`)
	mkSchema(t, pool, noTableEmpty)
	mkSchema(t, pool, emptyMig, migTable)

	keepNames := []string{
		"burrow_test_xyz",
		randomSchemaName(t) + "x",
		"x" + randomSchemaName(t),
		strings.ToUpper(randomSchemaName(t)),
		"burrow_other_" + strings.TrimPrefix(randomSchemaName(t), testSchemaPrefix),
	}
	for _, n := range keepNames {
		mkSchema(t, pool, n, migTable, `INSERT INTO $S.schema_migrations (version, applied_at) VALUES ('0001', now() - interval '30 days')`)
	}

	dropped, err := SweepTestSchemas(ctx, pool, 24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{aged, noTableEmpty} {
		if !slices.Contains(dropped, want) || schemaExists(t, pool, want) {
			t.Errorf("%s not dropped (returned %v)", want, slices.Contains(dropped, want))
		}
	}
	keep := append([]string{fresh, noTableRel, emptyMig, "public", "information_schema"}, keepNames...)
	for _, n := range keep {
		if slices.Contains(dropped, n) || !schemaExists(t, pool, n) {
			t.Errorf("%s was dropped or reported", n)
		}
	}
	for _, d := range dropped {
		if !sweepNameRE.MatchString(d) {
			t.Errorf("dropped non-matching name %q", d)
		}
	}
	again, err := SweepTestSchemas(ctx, pool, 24*time.Hour)
	if err != nil || slices.Contains(again, aged) {
		t.Fatalf("second sweep %v %v", again, err)
	}
}

func TestSweepTestSchemasRefusesShortThreshold(t *testing.T) {
	pool := newTestPool(t)
	name := randomSchemaName(t)
	mkSchema(t, pool, name, migTable, `INSERT INTO $S.schema_migrations (version, applied_at) VALUES ('0001', now() - interval '3 days')`)
	for _, d := range []time.Duration{30 * time.Minute, 0, -time.Hour, time.Hour - time.Nanosecond} {
		if got, err := SweepTestSchemas(context.Background(), pool, d); err == nil || got != nil {
			t.Errorf("%v: got %v, %v; want an error", d, got, err)
		}
	}
	if !schemaExists(t, pool, name) {
		t.Fatal("schema dropped by a refused sweep")
	}
}
