package catalog

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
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
	noVectors.RequestVectors, noVectors.Candidates, noVectors.SandboxRuns = nil, 0, 0
	if _, err := s.PutTrail(ctx, noVectors); err != nil {
		t.Fatalf("miss without vectors: %v", err)
	}
	bad := map[string]func(r *TrailRecord){
		"no contract":    func(r *TrailRecord) { r.RequestContract = nil },
		"no reason":      func(r *TrailRecord) { r.Reason = "" },
		"unknown reason": func(r *TrailRecord) { r.Reason = "timeout" },
		// PutTrail and lookup_trails_miss_no_hit_fields both refuse any hit field on a miss.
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

// The database caps measure jsonb::text, which spells "[1,1]" as "[1, 1]"; they sit at twice the API caps (64 KiB
// trail, 16 KiB contract, 256 KiB vectors) so a compact value under the API cap always fits.
func TestPutTrailCaps(t *testing.T) {
	s, _ := storeWithFunction(t)
	ctx := context.Background()
	big := func(n int) json.RawMessage {
		return json.RawMessage(`{"pad":"` + strings.Repeat("x", n) + `"}`)
	}
	r := missRecord("all_failed")
	r.Trail = big(128<<10 + 1)
	if _, err := s.PutTrail(ctx, r); err == nil {
		t.Fatal("trail over 128 KiB stored")
	}
	r = missRecord("all_failed")
	r.RequestContract = big(32<<10 + 1)
	if _, err := s.PutTrail(ctx, r); err == nil {
		t.Fatal("contract over 32 KiB stored")
	}
	r = missRecord("all_failed")
	r.RequestVectors = json.RawMessage(`[` + string(big(512<<10+1)) + `]`)
	if _, err := s.PutTrail(ctx, r); err == nil {
		t.Fatal("vectors over 512 KiB stored")
	}
	// Many tiny elements: jsonb::text adds a space after every comma.
	tiny := func(n int) string { return "[" + strings.TrimSuffix(strings.Repeat("1,", n), ",") + "]" }
	r = missRecord("all_failed")
	r.RequestVectors = json.RawMessage(`[{"input":` + tiny(130950) + `,"expect":{"output":[0]}}]`)
	if len(r.RequestVectors) < 261000 || len(r.RequestVectors) > MaxVectorsCompact {
		t.Fatalf("vectors fixture is %d bytes", len(r.RequestVectors))
	}
	if _, err := s.PutTrail(ctx, r); err != nil {
		t.Fatalf("%d bytes of compact vectors: %v", len(r.RequestVectors), err)
	}
	r = missRecord("all_failed")
	r.Trail = json.RawMessage(`{"candidates":` + tiny(29990) + `}`)
	if len(r.Trail) < 59000 || len(r.Trail) > 64<<10 {
		t.Fatalf("trail fixture is %d bytes", len(r.Trail))
	}
	if _, err := s.PutTrail(ctx, r); err != nil {
		t.Fatalf("%d byte compact trail: %v", len(r.Trail), err)
	}
	if n := trailRows(t, s); n != 2 {
		t.Fatalf("rows = %d, want 2", n)
	}
}

// MaxVectorsCompact is the gate's API cap on the vectors (gate.MaxVectorsBytes; catalog cannot import gate).
const MaxVectorsCompact = 256 << 10

// A NUL reaching PutTrail (the gate refuses one first) comes back as a fixed message, never the pg error, whose
// Detail would carry the failing row.
func TestPutTrailNULIsClearError(t *testing.T) {
	s, _ := storeWithFunction(t)
	ctx := context.Background()
	for name, mut := range map[string]func(r *TrailRecord){
		"vectors":  func(r *TrailRecord) { r.RequestVectors = json.RawMessage(`[{"input":["a\u0000"]}]`) },
		"contract": func(r *TrailRecord) { r.RequestContract = json.RawMessage(`{"verb":"\u0000"}`) },
		"trail":    func(r *TrailRecord) { r.Trail = json.RawMessage(`{"key":"\u0000"}`) },
	} {
		r := missRecord("all_failed")
		mut(&r)
		_, err := s.PutTrail(ctx, r)
		if err == nil {
			t.Fatalf("%s: stored", name)
		}
		var pe *pgconn.PgError
		if errors.As(err, &pe) {
			t.Errorf("%s: error wraps the pg error: %v", name, err)
		}
		if !strings.Contains(err.Error(), "NUL") {
			t.Errorf("%s: error %q does not name the NUL", name, err)
		}
	}
	// Any other rejection is a fixed message naming the constraint, without the pg error.
	r := missRecord("all_failed")
	r.Candidates = 5
	_, err := s.PutTrail(ctx, r)
	var pe *pgconn.PgError
	if err == nil || errors.As(err, &pe) || !strings.Contains(err.Error(), "lookup_trails_candidates_check") {
		t.Fatalf("check violation: %v", err)
	}
	if n := trailRows(t, s); n != 0 {
		t.Fatalf("rows = %d, want 0", n)
	}
}

// insertRaw inserts one lookup_trails row with raw SQL, bypassing PutTrail's own checks. set overrides columns.
func insertRaw(t *testing.T, s *Store, hash string, set map[string]string) error {
	t.Helper()
	cols := map[string]string{
		"request_id": "'0123456789abcdef'", "intent_hash": "'" + strings.Repeat("d", 64) + "'", "intent_path": "'p'",
		"result": "'miss'", "reason": "'ambiguous'", "hit_hash": "null", "hit_version": "null",
		"bundle_version": "null", "candidates": "1", "sandbox_runs": "1", "duration_ms": "1", "trail": "'{}'",
		"request_contract": "'{}'", "request_vectors": "'[]'",
	}
	for k, v := range set {
		cols[k] = strings.ReplaceAll(v, "HASH", hash)
	}
	var names, vals []string
	for k, v := range cols {
		names = append(names, k)
		vals = append(vals, v)
	}
	_, err := s.pool.Exec(context.Background(),
		`insert into lookup_trails (`+strings.Join(names, ", ")+`) values (`+strings.Join(vals, ", ")+`)`)
	return err
}

func TestLookupTrailsChecks(t *testing.T) {
	s, hash := storeWithFunction(t)
	bv := "'bv1-" + strings.Repeat("c", 64) + "'"
	hit := map[string]string{"result": "'hit'", "reason": "null", "hit_hash": "'HASH'", "hit_version": "1",
		"bundle_version": bv, "request_contract": "null", "request_vectors": "null"}
	with := func(base map[string]string, kv ...string) map[string]string {
		m := map[string]string{}
		for k, v := range base {
			m[k] = v
		}
		for i := 0; i < len(kv); i += 2 {
			m[kv[i]] = kv[i+1]
		}
		return m
	}
	miss := map[string]string{}
	for name, set := range map[string]map[string]string{
		"valid miss":         miss,
		"valid hit":          hit,
		"valid not_eligible": with(miss, "reason", "'not_eligible'", "candidates", "0", "sandbox_runs", "0"),
	} {
		if err := insertRaw(t, s, hash, set); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}
	for name, set := range map[string]map[string]string{
		"hit_version 0":            with(hit, "hit_version", "0"),
		"hit_version -1":           with(hit, "hit_version", "-1"),
		"trail an array":           with(miss, "trail", "'[]'"),
		"trail a string":           with(miss, "trail", `'"x"'`),
		"contract an array":        with(miss, "request_contract", "'[]'"),
		"contract json null":       with(miss, "request_contract", "'null'"),
		"vectors an object":        with(miss, "request_vectors", "'{}'"),
		"vectors json null":        with(miss, "request_vectors", "'null'"),
		"miss with hit_hash":       with(miss, "hit_hash", "'HASH'"),
		"miss with hit_version":    with(miss, "hit_version", "1"),
		"miss with bundle_version": with(miss, "bundle_version", bv),
		"not_eligible 1 candidate": with(miss, "reason", "'not_eligible'", "candidates", "1", "sandbox_runs", "0"),
		"not_eligible 1 run":       with(miss, "reason", "'not_eligible'", "candidates", "0", "sandbox_runs", "1"),
	} {
		if err := insertRaw(t, s, hash, set); err == nil {
			t.Errorf("%s: stored", name)
		}
	}
	if n := trailRows(t, s); n != 3 {
		t.Fatalf("rows = %d, want 3", n)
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
