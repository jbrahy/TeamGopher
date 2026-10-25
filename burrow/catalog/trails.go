package catalog

import (
	"context"
	"encoding/json"
	"fmt"
	"time"
)

// MinTrailRetention is the shortest age PruneTrails deletes.
const MinTrailRetention = 30 * 24 * time.Hour

// TrailRecord is one stored gate lookup. Empty strings, a zero HitVersion and nil JSON are stored as null; the
// database enforces the hit and miss shapes and the size caps.
type TrailRecord struct {
	RequestID, IntentHash, IntentPath, Result, Reason string
	HitHash                                           string
	HitVersion                                        int
	BundleVersion                                     string
	Pinned                                            bool
	Candidates, SandboxRuns, DurationMS               int
	Trail, RequestContract, RequestVectors            json.RawMessage // contract and vectors for misses only
}

// TrailCount is the number of stored trails with one result and reason (empty for a hit).
type TrailCount struct {
	Result, Reason string
	Count          int64
}

// jsonArg passes raw JSON as text for a jsonb parameter, or null when it is empty.
func jsonArg(b json.RawMessage) any {
	if len(b) == 0 {
		return nil
	}
	return string(b)
}

// PutTrail stores r and returns its id.
func (s *Store) PutTrail(ctx context.Context, r TrailRecord) (int64, error) {
	// lookup_trails_hit_shape only rejects a miss that carries all three hit fields.
	if r.Result != "hit" && (r.HitHash != "" || r.HitVersion != 0 || r.BundleVersion != "") {
		return 0, fmt.Errorf("put trail: a %s carries no hit fields", r.Result)
	}
	var hitVersion any
	if r.HitVersion != 0 {
		hitVersion = r.HitVersion
	}
	var id int64
	err := s.pool.QueryRow(ctx,
		`insert into lookup_trails (request_id, intent_hash, intent_path, result, reason, hit_hash, hit_version,
		     bundle_version, pinned, candidates, sandbox_runs, duration_ms, trail, request_contract, request_vectors)
		 values ($1, $2, $3, $4, nullif($5, ''), nullif($6, ''), $7, nullif($8, ''), $9, $10, $11, $12,
		     $13::jsonb, $14::jsonb, $15::jsonb)
		 returning id`,
		r.RequestID, r.IntentHash, r.IntentPath, r.Result, r.Reason, r.HitHash, hitVersion, r.BundleVersion,
		r.Pinned, r.Candidates, r.SandboxRuns, r.DurationMS,
		jsonArg(r.Trail), jsonArg(r.RequestContract), jsonArg(r.RequestVectors)).Scan(&id)
	if err != nil {
		return 0, fmt.Errorf("put trail: %w", err)
	}
	return id, nil
}

// TrailStats counts the trails created at or after since by result and reason, ordered by result then reason.
func (s *Store) TrailStats(ctx context.Context, since time.Time) ([]TrailCount, error) {
	rows, err := s.pool.Query(ctx,
		`select result, coalesce(reason, ''), count(*) from lookup_trails
		 where created_at >= $1 group by result, reason order by result, coalesce(reason, '')`, since)
	if err != nil {
		return nil, fmt.Errorf("trail stats: %w", err)
	}
	defer rows.Close()
	out := []TrailCount{}
	for rows.Next() {
		var c TrailCount
		if err := rows.Scan(&c.Result, &c.Reason, &c.Count); err != nil {
			return nil, fmt.Errorf("trail stats: %w", err)
		}
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("trail stats: %w", err)
	}
	return out, nil
}

// PruneTrails deletes the trails older than olderThan and returns how many it deleted. It refuses an age under
// MinTrailRetention and deletes nothing then.
func (s *Store) PruneTrails(ctx context.Context, olderThan time.Duration) (int64, error) {
	if olderThan < MinTrailRetention {
		return 0, fmt.Errorf("prune trails: age %v is under the %v minimum", olderThan, MinTrailRetention)
	}
	tag, err := s.pool.Exec(ctx,
		`delete from lookup_trails where created_at < now() - make_interval(secs => $1)`, olderThan.Seconds())
	if err != nil {
		return 0, fmt.Errorf("prune trails: %w", err)
	}
	return tag.RowsAffected(), nil
}
