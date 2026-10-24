package server

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/TeamGopher/burrow/catalog"
)

// newTestStore returns a migrated store in a throwaway schema, dropped at
// cleanup. It skips when BURROW_TEST_DSN is unset.
func newTestStore(t *testing.T) *catalog.Store {
	t.Helper()
	st, _ := newTestStorePool(t)
	return st
}

// newTestStorePool is newTestStore that also returns the store's pool.
func newTestStorePool(t *testing.T) (*catalog.Store, *pgxpool.Pool) {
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
	schema := "burrow_test_" + hex.EncodeToString(buf)

	admin, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal("connect admin pool failed")
	}
	if err := admin.Ping(ctx); err != nil {
		admin.Close()
		t.Fatal("ping admin pool failed")
	}
	if _, err := admin.Exec(ctx, "CREATE SCHEMA "+schema+"; COMMENT ON SCHEMA "+schema+" IS 'burrow_test_created="+time.Now().UTC().Format(time.RFC3339)+"'"); err != nil {
		admin.Close()
		t.Fatal("create test schema failed")
	}
	t.Cleanup(func() {
		if _, err := admin.Exec(context.Background(), "DROP SCHEMA "+schema+" CASCADE"); err != nil {
			t.Errorf("drop test schema failed")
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
	if err := catalog.Migrate(ctx, pool); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	return catalog.NewStore(pool), pool
}
