package catalog

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"
)

const trailJSON = `{"id":0,"request_id":"0123456789abcdef","candidates":[],"verdict":{"result":"miss"}}`

// hitRecord returns a valid hit trail record for the stored function hash.
func hitRecord(hash string) TrailRecord {
	return TrailRecord{
		RequestID: "0123456789abcdef", IntentHash: hash, IntentPath: "retry/a/b", Result: "hit",
		HitHash: hash, HitVersion: 1, BundleVersion: "bv1-" + strings.Repeat("c", 64),
		Candidates: 1, SandboxRuns: 1, DurationMS: 12, Trail: json.RawMessage(trailJSON),
	}
}

// missRecord returns a valid miss trail record with the given reason.
func missRecord(reason string) TrailRecord {
	return TrailRecord{
		RequestID: "fedcba9876543210", IntentHash: strings.Repeat("d", 64), IntentPath: "text/words/count",
		Result: "miss", Reason: reason, Candidates: 2, SandboxRuns: 2, DurationMS: 30,
		Trail:           json.RawMessage(trailJSON),
		RequestContract: json.RawMessage(`{"verb":"Count"}`),
		RequestVectors:  json.RawMessage(`[{"input":[""],"expect":{"output":[0]}}]`),
	}
}

func trailRows(t *testing.T, s *Store) int {
	t.Helper()
	var n int
	if err := s.pool.QueryRow(context.Background(), `select count(*) from lookup_trails`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestPutTrailHitShape(t *testing.T) {
	s, hash := storeWithFunction(t)
	ctx := context.Background()
	id, err := s.PutTrail(ctx, hitRecord(hash))
	if err != nil || id <= 0 {
		t.Fatalf("valid hit: id=%d err=%v", id, err)
	}
	var reasonNull, contractNull bool
	var hv int
	if err := s.pool.QueryRow(ctx,
		`select reason is null, request_contract is null, hit_version from lookup_trails where id = $1`, id).
		Scan(&reasonNull, &contractNull, &hv); err != nil {
		t.Fatal(err)
	}
	if !reasonNull || !contractNull || hv != 1 {
		t.Fatalf("hit row: reason null %v, contract null %v, hit_version %d", reasonNull, contractNull, hv)
	}
	bad := map[string]func(r *TrailRecord){
		"no hit_hash":        func(r *TrailRecord) { r.HitHash = "" },
		"no bundle_version":  func(r *TrailRecord) { r.BundleVersion = "" },
		"no hit_version":     func(r *TrailRecord) { r.HitVersion = 0 },
		"with reason":        func(r *TrailRecord) { r.Reason = "ambiguous" },
		"with vectors":       func(r *TrailRecord) { r.RequestVectors = json.RawMessage(`[]`) },
		"with contract":      func(r *TrailRecord) { r.RequestContract = json.RawMessage(`{}`) },
		"bad bundle_version": func(r *TrailRecord) { r.BundleVersion = "bv2-" + strings.Repeat("c", 64) },
		"unknown hit_hash":   func(r *TrailRecord) { r.HitHash = strings.Repeat("e", 64) },
	}
	for name, mut := range bad {
		r := hitRecord(hash)
		mut(&r)
		if _, err := s.PutTrail(ctx, r); err == nil {
			t.Errorf("%s: stored", name)
		}
	}
	if n := trailRows(t, s); n != 1 {
		t.Fatalf("rows = %d, want 1", n)
	}
}

func TestPutTrailMissShape(t *testing.T) {
	s, hash := storeWithFunction(t)
	ctx := context.Background()
	if _, err := s.PutTrail(ctx, missRecord("all_failed")); err != nil {
		t.Fatalf("valid miss: %v", err)
	}
	noVectors := missRecord("not_eligible")
	noVectors.RequestVectors = nil
	if _, err := s.PutTrail(ctx, noVectors); err != nil {
		t.Fatalf("miss without vectors: %v", err)
	}
	bad := map[string]func(r *TrailRecord){
		"no contract":    func(r *TrailRecord) { r.RequestContract = nil },
		"no reason":      func(r *TrailRecord) { r.Reason = "" },
		"unknown reason": func(r *TrailRecord) { r.Reason = "timeout" },
		// The CHECK only rejects a miss carrying all three hit fields (below); PutTrail refuses any of them.
		"with hit_hash":        func(r *TrailRecord) { r.HitHash = hash },
		"with hit_version":     func(r *TrailRecord) { r.HitVersion = 1 },
		"with bundle_version":  func(r *TrailRecord) { r.BundleVersion = "bv1-" + strings.Repeat("c", 64) },
		"hit_hash and version": func(r *TrailRecord) { r.HitHash, r.HitVersion = hash, 1 },
		"bad request id":       func(r *TrailRecord) { r.RequestID = "0123456789ABCDEF" },
		"bad intent hash":      func(r *TrailRecord) { r.IntentHash = strings.Repeat("D", 64) },
		"empty path":           func(r *TrailRecord) { r.IntentPath = "" },
		"bad result":           func(r *TrailRecord) { r.Result = "none" },
		"5 candidates":         func(r *TrailRecord) { r.Candidates = 5 },
		"9 runs":               func(r *TrailRecord) { r.SandboxRuns = 9 },
		"negative ms":          func(r *TrailRecord) { r.DurationMS = -1 },
		"no trail":             func(r *TrailRecord) { r.Trail = nil },
		"invalid json":         func(r *TrailRecord) { r.Trail = json.RawMessage(`{`) },
	}
	for name, mut := range bad {
		r := missRecord("ambiguous")
		mut(&r)
		if _, err := s.PutTrail(ctx, r); err == nil {
			t.Errorf("%s: stored", name)
		}
	}
	if _, err := s.pool.Exec(ctx,
		`insert into lookup_trails (request_id, intent_hash, intent_path, result, reason, hit_hash, hit_version,
		     bundle_version, candidates, sandbox_runs, duration_ms, trail, request_contract)
		 values ('0123456789abcdef', $1, 'p', 'miss', 'ambiguous', $1, 1, $2, 1, 1, 1, '{}', '{}')`,
		hash, "bv1-"+strings.Repeat("c", 64)); err == nil {
		t.Error("database stored a miss with hit fields")
	}
	if n := trailRows(t, s); n != 2 {
		t.Fatalf("rows = %d, want 2", n)
	}
}

func TestPutTrailCaps(t *testing.T) {
	s, _ := storeWithFunction(t)
	ctx := context.Background()
	big := func(n int) json.RawMessage {
		return json.RawMessage(`{"pad":"` + strings.Repeat("x", n) + `"}`)
	}
	r := missRecord("all_failed")
	r.Trail = big(70 << 10)
	if _, err := s.PutTrail(ctx, r); err == nil {
		t.Fatal("70 KiB trail stored")
	}
	r = missRecord("all_failed")
	r.RequestContract = big(17 << 10)
	if _, err := s.PutTrail(ctx, r); err == nil {
		t.Fatal("17 KiB contract stored")
	}
	r = missRecord("all_failed")
	r.RequestVectors = big(257 << 10)
	if _, err := s.PutTrail(ctx, r); err == nil {
		t.Fatal("257 KiB vectors stored")
	}
	r = missRecord("all_failed")
	r.Trail = big(60 << 10)
	if _, err := s.PutTrail(ctx, r); err != nil {
		t.Fatalf("60 KiB trail: %v", err)
	}
	if n := trailRows(t, s); n != 1 {
		t.Fatalf("rows = %d, want 1", n)
	}
}

func TestMissLogView(t *testing.T) {
	s, hash := storeWithFunction(t)
	ctx := context.Background()
	if _, err := s.PutTrail(ctx, hitRecord(hash)); err != nil {
		t.Fatal(err)
	}
	missID, err := s.PutTrail(ctx, missRecord("no_candidate"))
	if err != nil {
		t.Fatal(err)
	}
	rows, err := s.pool.Query(ctx, `select id, reason, request_contract, request_vectors from miss_log`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var n int
	for rows.Next() {
		var id int64
		var reason string
		var contract, vectors []byte
		if err := rows.Scan(&id, &reason, &contract, &vectors); err != nil {
			t.Fatal(err)
		}
		n++
		if id != missID || reason != "no_candidate" || len(contract) == 0 || len(vectors) == 0 {
			t.Fatalf("miss_log row: %d %q %s %s", id, reason, contract, vectors)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("miss_log rows = %d, want 1", n)
	}
}

func TestTrailStats(t *testing.T) {
	s, hash := storeWithFunction(t)
	ctx := context.Background()
	for _, r := range []TrailRecord{hitRecord(hash), hitRecord(hash), missRecord("ambiguous"),
		missRecord("all_failed"), missRecord("all_failed"), missRecord("all_failed")} {
		if _, err := s.PutTrail(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	old, err := s.PutTrail(ctx, missRecord("no_candidate"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.pool.Exec(ctx, `update lookup_trails set created_at = now() - interval '2 days' where id = $1`, old); err != nil {
		t.Fatal(err)
	}
	got, err := s.TrailStats(ctx, time.Now().Add(-24*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	want := []TrailCount{
		{Result: "hit", Reason: "", Count: 2},
		{Result: "miss", Reason: "all_failed", Count: 3},
		{Result: "miss", Reason: "ambiguous", Count: 1},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("stats = %+v, want %+v", got, want)
	}
	got, err = s.TrailStats(ctx, time.Now().Add(time.Hour))
	if err != nil || len(got) != 0 {
		t.Fatalf("future since: %+v %v", got, err)
	}
}

func TestPruneTrailsRefusesShort(t *testing.T) {
	s, _ := storeWithFunction(t)
	ctx := context.Background()
	id, err := s.PutTrail(ctx, missRecord("all_failed"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.pool.Exec(ctx, `update lookup_trails set created_at = now() - interval '40 days' where id = $1`, id); err != nil {
		t.Fatal(err)
	}
	for _, d := range []time.Duration{29 * 24 * time.Hour, 30*24*time.Hour - time.Second, 0, -time.Hour} {
		if n, err := s.PruneTrails(ctx, d); err == nil || n != 0 {
			t.Fatalf("prune %v: n=%d err=%v", d, n, err)
		}
	}
	if n := trailRows(t, s); n != 1 {
		t.Fatalf("rows = %d, want 1", n)
	}
}

func TestPruneTrailsOld(t *testing.T) {
	s, hash := storeWithFunction(t)
	ctx := context.Background()
	var ids []int64
	for _, r := range []TrailRecord{hitRecord(hash), missRecord("all_failed"), missRecord("ambiguous")} {
		id, err := s.PutTrail(ctx, r)
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	if _, err := s.pool.Exec(ctx,
		`update lookup_trails set created_at = now() - interval '31 days' where id = any($1)`, ids[:2]); err != nil {
		t.Fatal(err)
	}
	n, err := s.PruneTrails(ctx, 30*24*time.Hour)
	if err != nil || n != 2 {
		t.Fatalf("prune: n=%d err=%v", n, err)
	}
	var left int64
	if err := s.pool.QueryRow(ctx, `select id from lookup_trails`).Scan(&left); err != nil || left != ids[2] {
		t.Fatalf("left %d err=%v, want %d", left, err, ids[2])
	}
	if n, err := s.PruneTrails(ctx, 30*24*time.Hour); err != nil || n != 0 {
		t.Fatalf("second prune: n=%d err=%v", n, err)
	}
}
