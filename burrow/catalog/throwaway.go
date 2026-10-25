package catalog

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// ErrNotIsolated is returned by OpenIsolated, and by every later connection of its pool, when the connection's
// current schema is not the throwaway schema.
var ErrNotIsolated = errors.New("search_path does not resolve to the throwaway schema")

// The throwaway helpers never return a connection error's text: pgx puts the user, database and host in it. They
// return a fixed message plus the SQLSTATE when the server sent one.
func throwawayErr(what string, err error) error {
	var pe *pgconn.PgError
	if errors.As(err, &pe) {
		return fmt.Errorf("%s failed (SQLSTATE %s)", what, pe.Code)
	}
	return fmt.Errorf("%s failed", what)
}

// CreateThrowaway creates a schema named burrow_test_ plus 16 random hex characters, stamped with the creation
// comment SweepTestSchemas reads, and returns its name. Errors carry no part of the DSN.
func CreateThrowaway(ctx context.Context, admin *pgxpool.Pool) (string, error) {
	buf := make([]byte, 8)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("random schema suffix: %w", err)
	}
	name := "burrow_test_" + hex.EncodeToString(buf)
	id := pgx.Identifier{name}.Sanitize()
	stamp := sweepStampPrefix + time.Now().UTC().Format(time.RFC3339)
	if _, err := admin.Exec(ctx, "CREATE SCHEMA "+id+"; COMMENT ON SCHEMA "+id+" IS '"+stamp+"'"); err != nil {
		return "", throwawayErr("create throwaway schema", err)
	}
	return name, nil
}

// OpenIsolated opens a pool on dsn whose every connection has search_path schema then public and is refused
// (ErrNotIsolated) unless its current_schema() is schema, so unqualified writes never land in public. public stays on
// the path only because pgvector's type and operators live there (see VectorExtensionSchema). A pool whose first
// connection is refused is closed and not returned. Errors carry no part of the DSN.
func OpenIsolated(ctx context.Context, dsn, schema string) (*pgxpool.Pool, error) {
	if !sweepNameRE.MatchString(schema) {
		return nil, fmt.Errorf("%q is not a throwaway schema name", schema)
	}
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return nil, errors.New("invalid dsn")
	}
	cfg.ConnConfig.RuntimeParams["search_path"] = schema + ",public"
	cfg.AfterConnect = func(ctx context.Context, c *pgx.Conn) error {
		var got string
		if err := c.QueryRow(ctx, "SELECT current_schema()").Scan(&got); err != nil {
			return throwawayErr("select current_schema", err)
		}
		if got != schema {
			return fmt.Errorf("%w: current_schema is %q", ErrNotIsolated, got)
		}
		return nil
	}
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, errors.New("connect isolated pool failed")
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		if errors.Is(err, ErrNotIsolated) {
			return nil, err
		}
		return nil, throwawayErr("connect isolated pool", err)
	}
	return pool, nil
}

// DropThrowaway drops a throwaway schema if it exists. Any name other than burrow_test_ plus 16 lowercase hex
// characters is refused. Errors carry no part of the DSN.
func DropThrowaway(ctx context.Context, admin *pgxpool.Pool, schema string) error {
	if !sweepNameRE.MatchString(schema) {
		return fmt.Errorf("%q is not a throwaway schema name", schema)
	}
	if _, err := admin.Exec(ctx, "DROP SCHEMA IF EXISTS "+pgx.Identifier{schema}.Sanitize()+" CASCADE"); err != nil {
		return throwawayErr("drop throwaway schema", err)
	}
	return nil
}

// VectorExtensionSchema returns the schema the pgvector extension is installed in, or "" when it is not installed.
// A throwaway run needs it in public: otherwise migration 0001's CREATE EXTENSION would install it inside the
// throwaway schema and the drop would remove it. Errors carry no part of the DSN.
func VectorExtensionSchema(ctx context.Context, pool *pgxpool.Pool) (string, error) {
	var schema string
	err := pool.QueryRow(ctx, `select n.nspname from pg_extension e join pg_namespace n on n.oid = e.extnamespace
		where e.extname = 'vector'`).Scan(&schema)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", throwawayErr("look up the vector extension", err)
	}
	return schema, nil
}
