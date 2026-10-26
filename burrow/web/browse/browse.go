// Package browse is the read-only view of the catalog behind the Burrow web browser. Every query runs in a READ
// ONLY transaction with a statement timeout. Table and column names come from the fixed whitelist in tables.go,
// never from a request; request values (page, id, search) are only ever bound parameters. Nothing here writes, and
// no raw embedding vector is ever read: a function's embedding is shown as its dimension.
package browse

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Limits, all in bytes: a list cell is cut at ListCellLimit bytes and flagged, the single-row accessors at
// RowCellLimit bytes, always on a UTF-8 character boundary. A page never holds more than MaxPageSize rows, and a
// page number is at most MaxPage.
const (
	DefaultPageSize = 50
	MaxPageSize     = 100
	MaxPage         = 100000
	// TableCountCap is where a row count stops: a table (or the trail list) with this many rows or more is shown as
	// "10000+", with the planner's estimate beside it, and is never counted in full.
	TableCountCap = 10000
	ListCellLimit = 200
	RowCellLimit  = 1 << 20
	maxSearchLen  = 100
)

var (
	// ErrUnknownTable is returned for a table that is not in the whitelist.
	ErrUnknownTable = errors.New("unknown table")
	// ErrNotFound is returned when no row, function or trail matches.
	ErrNotFound = errors.New("not found")
	// ErrBadRequest is returned for a request value that is refused before any query.
	ErrBadRequest = errors.New("bad request")
	// ErrBusy is returned at once when MaxConcurrent calls are already running: the web side has its own small budget
	// of database work and never queues behind itself.
	ErrBusy = errors.New("busy")
)

// Browser reads the catalog through pool.
type Browser struct {
	pool *pgxpool.Pool
	// StatementTimeout bounds each statement (default 5 s); CallTimeout bounds one whole exported call (default 20 s).
	StatementTimeout time.Duration
	CallTimeout      time.Duration
	// CountTTL is how long the table counts of Tables are reused (default 5 s; 0 or less: never).
	CountTTL time.Duration
	// MaxConcurrent is how many calls may run at once (default 3); another gets ErrBusy without waiting.
	MaxConcurrent int
	// now is the clock of the count cache; tests replace it.
	now func() time.Time
	// probe, set by tests, runs inside every transaction before the method's queries.
	probe func(tx pgx.Tx)

	mu       sync.Mutex
	counts   []TableInfo
	countsAt time.Time
	semOnce  sync.Once
	sem      chan struct{}
}

// New returns a Browser over pool.
func New(pool *pgxpool.Pool) *Browser {
	return &Browser{pool: pool, StatementTimeout: 5 * time.Second, CallTimeout: 20 * time.Second, CountTTL: 5 * time.Second,
		MaxConcurrent: 3, now: time.Now}
}

func (b *Browser) clock() time.Time {
	if b.now != nil {
		return b.now()
	}
	return time.Now()
}

// inTx runs fn in a READ ONLY, REPEATABLE READ transaction (one snapshot for every query of the call) with the
// statement timeout set and the whole call under CallTimeout, and always rolls it back.
func (b *Browser) inTx(ctx context.Context, fn func(tx pgx.Tx) error) error {
	b.semOnce.Do(func() {
		n := b.MaxConcurrent
		if n <= 0 {
			n = 3
		}
		b.sem = make(chan struct{}, n)
	})
	select {
	case b.sem <- struct{}{}:
		defer func() { <-b.sem }()
	default:
		return ErrBusy
	}
	call := b.CallTimeout
	if call <= 0 {
		call = 20 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, call)
	defer cancel()
	tx, err := b.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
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

// checkPage refuses a page number outside 1..MaxPage and returns it with a size in 1..MaxPageSize
// (DefaultPageSize for 0 or less).
func checkPage(page, size int) (int, int, error) {
	if page < 1 || page > MaxPage {
		return 0, 0, fmt.Errorf("%w: page must be from 1 to %d", ErrBadRequest, MaxPage)
	}
	if size <= 0 {
		size = DefaultPageSize
	}
	if size > MaxPageSize {
		size = MaxPageSize
	}
	return page, size, nil
}

// validText reports whether s is valid UTF-8 without a NUL: Postgres refuses anything else, so it is turned away
// before a query.
func validText(s string) bool {
	return utf8.ValidString(s) && !strings.ContainsRune(s, 0)
}

// capText cuts s to at most n bytes on a UTF-8 character boundary and reports whether it cut.
func capText(s string, n int) (string, bool) {
	if len(s) <= n {
		return s, false
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n], true
}

// Cell is one value as stored, rendered as text. Truncated is set when the value was cut at the limit.
type Cell struct {
	Value     string
	Null      bool
	Truncated bool
}
