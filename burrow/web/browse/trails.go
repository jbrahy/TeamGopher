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
	Total    int64
	HasNext  bool
	Rows     []TrailRow
}

// Trails returns page (1 based) of lookup trails, newest first by id, DefaultPageSize rows.
func (b *Browser) Trails(ctx context.Context, page int) (TrailPage, error) {
	page, size, err := checkPage(page, DefaultPageSize)
	if err != nil {
		return TrailPage{}, err
	}
	out := TrailPage{Page: page, PageSize: size}
	err = b.inTx(ctx, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `select count(*) from lookup_trails`).Scan(&out.Total); err != nil {
			return fmt.Errorf("count trails: %w", err)
		}
		rows, err := tx.Query(ctx, `select id, request_id, created_at, intent_path, result, coalesce(reason,''), coalesce(hit_version,0),
			coalesce(bundle_version,''), pinned, candidates, sandbox_runs, duration_ms
			from lookup_trails order by id desc limit $1 offset $2`, size+1, (page-1)*size)
		if err != nil {
			return fmt.Errorf("select trails: %w", err)
		}
		defer rows.Close()
		for rows.Next() {
			var r TrailRow
			if err := rows.Scan(&r.ID, &r.RequestID, &r.CreatedAt, &r.Path, &r.Result, &r.Reason, &r.HitVersion, &r.BundleVersion,
				&r.Pinned, &r.Candidates, &r.SandboxRuns, &r.DurationMS); err != nil {
				return fmt.Errorf("scan trail: %w", err)
			}
			if len(out.Rows) == size {
				out.HasNext = true
				break
			}
			out.Rows = append(out.Rows, r)
		}
		return rows.Err()
	})
	return out, err
}

// Trail returns one lookup trail with every column as stored (the trail JSON, the request contract and vectors),
// cut at RowCellLimit, or ErrNotFound.
func (b *Browser) Trail(ctx context.Context, id int64) (RowDetail, error) {
	return b.Row(ctx, "lookup_trails", strconv.FormatInt(id, 10))
}
