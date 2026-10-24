package catalog

import (
	"context"
	"fmt"
	"regexp"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// MinSweepAge is the smallest age SweepTestSchemas accepts, so a bug cannot
// drop the live schemas of a running test suite.
const MinSweepAge = time.Hour

var sweepNameRE = regexp.MustCompile(`^burrow_test_[0-9a-f]{16}$`)

// SweepTestSchemas drops leftover throwaway test schemas and returns their
// names in order. Only schemas named burrow_test_ plus 16 lowercase hex
// characters are candidates. Postgres keeps no schema creation time, so a
// schema's age is the applied_at of the earliest row in its own
// schema_migrations table. A candidate with that table but no rows is kept,
// and one without the table is dropped only if it holds no relations.
// olderThan below MinSweepAge is an error.
func SweepTestSchemas(ctx context.Context, pool *pgxpool.Pool, olderThan time.Duration) ([]string, error) {
	if olderThan < MinSweepAge {
		return nil, fmt.Errorf("sweep test schemas: olderThan must be at least %s", MinSweepAge)
	}
	rows, err := pool.Query(ctx,
		`select nspname from pg_namespace where nspname ~ $1 order by nspname`, sweepNameRE.String())
	if err != nil {
		return nil, fmt.Errorf("list test schemas: %w", err)
	}
	names, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("list test schemas: %w", err)
	}
	cutoff := time.Now().Add(-olderThan)
	var dropped []string
	for _, name := range names {
		if !sweepNameRE.MatchString(name) {
			continue
		}
		old, err := schemaOlderThan(ctx, pool, name, cutoff)
		if err != nil {
			return dropped, err
		}
		if !old {
			continue
		}
		if _, err := pool.Exec(ctx, "DROP SCHEMA "+pgx.Identifier{name}.Sanitize()+" CASCADE"); err != nil {
			return dropped, fmt.Errorf("drop test schema %s: %w", name, err)
		}
		dropped = append(dropped, name)
	}
	return dropped, nil
}

// schemaOlderThan applies the age rule of SweepTestSchemas to one schema.
func schemaOlderThan(ctx context.Context, pool *pgxpool.Pool, name string, cutoff time.Time) (bool, error) {
	table := pgx.Identifier{name, "schema_migrations"}.Sanitize()
	var has bool
	if err := pool.QueryRow(ctx, `select to_regclass($1) is not null`, table).Scan(&has); err != nil {
		return false, fmt.Errorf("check migrations table of %s: %w", name, err)
	}
	if !has {
		var rels int
		err := pool.QueryRow(ctx,
			`select count(*) from pg_class c join pg_namespace n on n.oid = c.relnamespace where n.nspname = $1`,
			name).Scan(&rels)
		if err != nil {
			return false, fmt.Errorf("count relations of %s: %w", name, err)
		}
		return rels == 0, nil
	}
	var first *time.Time
	if err := pool.QueryRow(ctx, "select min(applied_at) from "+table).Scan(&first); err != nil {
		return false, fmt.Errorf("read migrations of %s: %w", name, err)
	}
	return first != nil && first.Before(cutoff), nil
}
