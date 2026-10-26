package browse

import (
	"context"
	"fmt"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
)

// TrailRow is one lookup trail in the list: the summary columns only, never the trail JSON or the request.
type TrailRow struct {
	ID            int64
	RequestID     string
	CreatedAt     time.Time
	Path          string
	Result        string
	Reason        string
	HitVersion    int
	BundleVersion string
	Pinned        bool
	Candidates    int
	SandboxRuns   int
	DurationMS    int
}

// TrailPage is one page of trails, newest first.
type TrailPage struct {
	Page     int
	PageSize int
	Total    int64 // at most TrailCountCap
	// TotalCapped is set when there are TrailCountCap or more trails: the count stops there, so a big table is not
	// counted on every view.
	TotalCapped bool
	HasNext     bool
	Rows        []TrailRow
}

// TrailCountCap is where the trail count stops.
const TrailCountCap = TableCountCap

// Trails returns page (1 based) of lookup trails, newest first by id, DefaultPageSize rows.
func (b *Browser) Trails(ctx context.Context, page int) (TrailPage, error) {
	page, size, err := checkPage(page, DefaultPageSize)
	if err != nil {
		return TrailPage{}, err
	}
	out := TrailPage{Page: page, PageSize: size}
	err = b.inTx(ctx, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `select count(*) from (select 1 from lookup_trails limit $1) t`, TrailCountCap).Scan(&out.Total); err != nil {
			return fmt.Errorf("count trails: %w", err)
		}
		out.TotalCapped = out.Total >= TrailCountCap
		rows, err := selectTrails(ctx, tx, size+1, (page-1)*size)
		if err != nil {
			return err
		}
		if len(rows) > size {
			out.HasNext = true
			rows = rows[:size]
		}
		out.Rows = rows
		return nil
	})
	return out, err
}

// selectTrails reads limit trails after offset, newest first.
func selectTrails(ctx context.Context, tx pgx.Tx, limit, offset int) ([]TrailRow, error) {
	rows, err := tx.Query(ctx, `select id, request_id, created_at, intent_path, result, coalesce(reason,''), coalesce(hit_version,0),
		coalesce(bundle_version,''), pinned, candidates, sandbox_runs, duration_ms
		from lookup_trails order by id desc limit $1 offset $2`, limit, offset)
	if err != nil {
		return nil, fmt.Errorf("select trails: %w", err)
	}
	defer rows.Close()
	var out []TrailRow
	for rows.Next() {
		var r TrailRow
		if err := rows.Scan(&r.ID, &r.RequestID, &r.CreatedAt, &r.Path, &r.Result, &r.Reason, &r.HitVersion, &r.BundleVersion,
			&r.Pinned, &r.Candidates, &r.SandboxRuns, &r.DurationMS); err != nil {
			return nil, fmt.Errorf("scan trail: %w", err)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// LastTrails returns the newest n trails (n from 1 to MaxPageSize) without counting anything.
func (b *Browser) LastTrails(ctx context.Context, n int) ([]TrailRow, error) {
	if n < 1 || n > MaxPageSize {
		return nil, fmt.Errorf("%w: n must be from 1 to %d", ErrBadRequest, MaxPageSize)
	}
	var out []TrailRow
	err := b.inTx(ctx, func(tx pgx.Tx) error {
		var err error
		out, err = selectTrails(ctx, tx, n, 0)
		return err
	})
	return out, err
}

// Trail returns one lookup trail with every column as stored (the trail JSON, the request contract and vectors),
// cut at RowCellLimit, or ErrNotFound.
func (b *Browser) Trail(ctx context.Context, id int64) (RowDetail, error) {
	return b.Row(ctx, "lookup_trails", strconv.FormatInt(id, 10))
}
