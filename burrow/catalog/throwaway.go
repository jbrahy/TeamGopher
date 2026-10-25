package catalog

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// ErrNotIsolated is returned by OpenIsolated when the pool's current schema is not the throwaway schema.
var ErrNotIsolated = errors.New("search_path does not resolve to the throwaway schema")

// CreateThrowaway creates a schema named burrow_test_ plus 16 random hex characters, stamped with the creation
// comment SweepTestSchemas reads, and returns its name.
func CreateThrowaway(ctx context.Context, admin *pgxpool.Pool) (string, error) {
	buf := make([]byte, 8)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("random schema suffix: %w", err)
	}
	name := "burrow_test_" + hex.EncodeToString(buf)
	id := pgx.Identifier{name}.Sanitize()
	stamp := sweepStampPrefix + time.Now().UTC().Format(time.RFC3339)
	if _, err := admin.Exec(ctx, "CREATE SCHEMA "+id+"; COMMENT ON SCHEMA "+id+" IS '"+stamp+"'"); err != nil {
		return "", fmt.Errorf("create throwaway schema: %w", err)
	}
	return name, nil
}

// OpenIsolated opens a pool on dsn with search_path set to schema then public and refuses it (ErrNotIsolated, pool
// closed) unless current_schema() is schema, so nothing is written to public. Errors never include the DSN.
func OpenIsolated(ctx context.Context, dsn, schema string) (*pgxpool.Pool, error) {
	if !sweepNameRE.MatchString(schema) {
		return nil, fmt.Errorf("%q is not a throwaway schema name", schema)
	}
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return nil, errors.New("invalid dsn")
	}
	cfg.ConnConfig.RuntimeParams["search_path"] = schema + ",public"
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, errors.New("connect isolated pool failed")
	}
	var got string
	if err := pool.QueryRow(ctx, "SELECT current_schema()").Scan(&got); err != nil {
		pool.Close()
		return nil, fmt.Errorf("select current_schema: %w", err)
	}
	if got != schema {
		pool.Close()
		return nil, fmt.Errorf("%w: current_schema is %q", ErrNotIsolated, got)
	}
	return pool, nil
}

// DropThrowaway drops a throwaway schema if it exists. Any name other than burrow_test_ plus 16 lowercase hex
// characters is refused.
func DropThrowaway(ctx context.Context, admin *pgxpool.Pool, schema string) error {
	if !sweepNameRE.MatchString(schema) {
		return fmt.Errorf("%q is not a throwaway schema name", schema)
	}
	if _, err := admin.Exec(ctx, "DROP SCHEMA IF EXISTS "+pgx.Identifier{schema}.Sanitize()+" CASCADE"); err != nil {
		return fmt.Errorf("drop throwaway schema: %w", err)
	}
	return nil
}
