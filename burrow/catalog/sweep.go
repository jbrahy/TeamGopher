package catalog

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// MinSweepAge is the smallest age SweepTestSchemas accepts, so a bug cannot
// drop the live schemas of a running test suite.
const MinSweepAge = time.Hour

const sweepStampPrefix = "burrow_test_created="

var sweepNameRE = regexp.MustCompile(`^burrow_test_[0-9a-f]{16}$`)

// SweepTestSchemas drops leftover throwaway test schemas older than olderThan
// and returns their names in order, plus the names it skipped because their
// age could not be determined or the schema could not be inspected. Only
// schemas named burrow_test_ plus 16 lowercase hex characters are candidates.
//
// A schema is dropped only if its age is positively known. The age is the
// time in its comment "burrow_test_created=<RFC3339 UTC>", stamped by the test
// helpers, or else the earliest applied_at in its own schema_migrations
// table. A schema with neither, including one that is empty, is skipped.
// A schema whose time is in the future is kept and skipped. If ctx ends while
// a schema is being inspected, the sweep returns the context error.
// olderThan below MinSweepAge is an error.
//
// The check and the drop are not atomic. That is safe because a schema older
// than the one hour floor with a known age cannot belong to a suite that has
// just started. On a drop error the sweep stops and returns what it did so
// far together with the error.
func SweepTestSchemas(ctx context.Context, pool *pgxpool.Pool, olderThan time.Duration) (dropped, skipped []string, err error) {
	return sweep(ctx, pool, olderThan, dropTestSchema)
}

func dropTestSchema(ctx context.Context, pool *pgxpool.Pool, name string) error {
	_, err := pool.Exec(ctx, "DROP SCHEMA "+pgx.Identifier{name}.Sanitize()+" CASCADE")
	return err
}

func sweep(ctx context.Context, pool *pgxpool.Pool, olderThan time.Duration,
	drop func(context.Context, *pgxpool.Pool, string) error) (dropped, skipped []string, err error) {
	if olderThan < MinSweepAge {
		return nil, nil, fmt.Errorf("sweep test schemas: olderThan must be at least %s", MinSweepAge)
	}
	rows, err := pool.Query(ctx,
		`select nspname, coalesce(obj_description(oid, 'pg_namespace'), '')
		 from pg_namespace where nspname ~ $1 order by nspname`, sweepNameRE.String())
	if err != nil {
		return nil, nil, fmt.Errorf("list test schemas: %w", err)
	}
	type cand struct{ name, comment string }
	cands, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (cand, error) {
		var c cand
		return c, r.Scan(&c.name, &c.comment)
	})
	if err != nil {
		return nil, nil, fmt.Errorf("list test schemas: %w", err)
	}
	now := time.Now()
	cutoff := now.Add(-olderThan)
	for _, c := range cands {
		if !sweepNameRE.MatchString(c.name) {
			continue
		}
		created, ok := stampTime(c.comment)
		if !ok {
			var err error
			created, ok, err = firstMigration(ctx, pool, c.name)
			if err != nil {
				if cerr := ctx.Err(); cerr != nil {
					return dropped, skipped, fmt.Errorf("inspect test schema %s: %w", c.name, cerr)
				}
				skipped = append(skipped, c.name)
				continue
			}
		}
		if !ok {
			skipped = append(skipped, c.name)
			continue
		}
		if created.After(now) {
			skipped = append(skipped, c.name)
			continue
		}
		if !created.Before(cutoff) {
			continue
		}
		if err := drop(ctx, pool, c.name); err != nil {
			return dropped, skipped, fmt.Errorf("drop test schema %s: %w", c.name, err)
		}
		dropped = append(dropped, c.name)
	}
	return dropped, skipped, nil
}

// stampTime parses a creation comment strictly: the prefix and nothing but an
// RFC3339 time in UTC.
func stampTime(comment string) (time.Time, bool) {
	v, ok := strings.CutPrefix(comment, sweepStampPrefix)
	if !ok || !strings.HasSuffix(v, "Z") {
		return time.Time{}, false
	}
	t, err := time.Parse(time.RFC3339, v)
	return t, err == nil
}

// firstMigration returns the earliest applied_at in the schema's own
// schema_migrations table; ok is false when there is no table or no row.
func firstMigration(ctx context.Context, pool *pgxpool.Pool, name string) (t time.Time, ok bool, err error) {
	table := pgx.Identifier{name, "schema_migrations"}.Sanitize()
	var has bool
	if err := pool.QueryRow(ctx, `select to_regclass($1) is not null`, table).Scan(&has); err != nil || !has {
		return time.Time{}, false, err
	}
	var first *time.Time
	if err := pool.QueryRow(ctx, "select min(applied_at) from "+table).Scan(&first); err != nil || first == nil {
		return time.Time{}, false, err
	}
	return *first, true, nil
}
