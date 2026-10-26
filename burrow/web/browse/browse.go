// Package browse is the read-only view of the catalog behind the Burrow web browser. Every query runs in a READ
// ONLY transaction with a statement timeout. Table and column names come from the fixed whitelist in tables.go,
// never from a request; request values (page, id, search) are only ever bound parameters. Nothing here writes, and
// no raw embedding vector is ever read: a function's embedding is shown as its dimension.
package browse

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Limits. A list cell is cut at ListCellLimit characters and flagged; the single-row accessors cut at RowCellLimit
// bytes. A page never holds more than MaxPageSize rows.
const (
	DefaultPageSize = 50
	MaxPageSize     = 100
	ListCellLimit   = 200
	RowCellLimit    = 1 << 20
	maxSearchLen    = 100
)

var (
	// ErrUnknownTable is returned for a table that is not in the whitelist.
	ErrUnknownTable = errors.New("unknown table")
	// ErrNotFound is returned when no row, function or trail matches.
	ErrNotFound = errors.New("not found")
	// ErrBadRequest is returned for a request value that is refused before any query.
	ErrBadRequest = errors.New("bad request")
)

// Browser reads the catalog through pool.
type Browser struct {
	pool *pgxpool.Pool
	// StatementTimeout bounds each statement (default 5 s).
	StatementTimeout time.Duration
	// probe, set by tests, runs inside every transaction before the method's queries.
	probe func(tx pgx.Tx)
}

// New returns a Browser over pool.
func New(pool *pgxpool.Pool) *Browser {
	return &Browser{pool: pool, StatementTimeout: 5 * time.Second}
}

// inTx runs fn in a READ ONLY transaction with the statement timeout set, and always rolls it back.
func (b *Browser) inTx(ctx context.Context, fn func(tx pgx.Tx) error) error {
	tx, err := b.pool.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		return fmt.Errorf("begin read only transaction: %w", err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	ms := b.StatementTimeout.Milliseconds()
	if ms <= 0 {
		ms = 5000
	}
	if _, err := tx.Exec(ctx, fmt.Sprintf("set local statement_timeout = %d", ms)); err != nil {
		return fmt.Errorf("set statement timeout: %w", err)
	}
	if b.probe != nil {
		b.probe(tx)
	}
	return fn(tx)
}

// clampPage returns a page number of at least 1 and a size in 1..MaxPageSize (DefaultPageSize for 0 or less).
func clampPage(page, size int) (int, int) {
	if page < 1 {
		page = 1
	}
	if size <= 0 {
		size = DefaultPageSize
	}
	if size > MaxPageSize {
		size = MaxPageSize
	}
	return page, size
}

// Cell is one value as stored, rendered as text. Truncated is set when the value was cut at the limit.
type Cell struct {
	Value     string
	Null      bool
	Truncated bool
}
