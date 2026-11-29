package catalog

import (
	"context"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

// seedRenderings inserts n rows of the given status for (hash, lang) with
// versions start..start+n-1.
func seedRenderings(t *testing.T, pool *pgxpool.Pool, hash, lang, status string, start, n int) {
	t.Helper()
	_, err := pool.Exec(context.Background(),
		`insert into renderings (intent_hash, lang, version, body, content_hash, behavior_hash, status, verified_at)
		 select $1, $2, v, 'package x', repeat('c', 64), repeat('b', 64), $3,
		        case when $3 = 'verified' then now() end
		 from generate_series($4::int, $4::int + $5::int - 1) v`,
		hash, lang, status, start, n)
	if err != nil {
		t.Fatalf("seed %s: %v", status, err)
	}
}

func versionsOf(t *testing.T, pool *pgxpool.Pool, hash, lang, status string) []int {
	t.Helper()
	rows, err := pool.Query(context.Background(),
		`select version from renderings where intent_hash = $1 and lang = $2 and status = $3 order by version`,
		hash, lang, status)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []int
	for rows.Next() {
		var v int
		if err := rows.Scan(&v); err != nil {
			t.Fatal(err)
		}
		out = append(out, v)
	}
	return out
}

func equalInts(a, b []int) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestPruneCandidates(t *testing.T) {
	s, pool := newTestStore(t)
	key, _, err := s.Put(context.Background(), loadFixture(t, "retry_a.json"))
	if err != nil {
		t.Fatal(err)
	}
	hash := key.Hash
	ctx := context.Background()
	// versions: 1-3 verified, 4-6 retired, 7-14 candidate, plus another language.
	seedRenderings(t, pool, hash, "go", "verified", 1, 3)
	seedRenderings(t, pool, hash, "go", "retired", 4, 3)
	seedRenderings(t, pool, hash, "go", "candidate", 7, 8)
	seedRenderings(t, pool, hash, "python", "candidate", 1, 8)

	n, err := s.PruneCandidates(ctx, hash, "go", 5)
	if err != nil || n != 3 {
		t.Fatalf("prune = %d, %v, want 3", n, err)
	}
	if got := versionsOf(t, pool, hash, "go", "candidate"); !equalInts(got, []int{10, 11, 12, 13, 14}) {
		t.Errorf("candidates = %v, want the newest 5", got)
	}
	if got := versionsOf(t, pool, hash, "go", "verified"); !equalInts(got, []int{1, 2, 3}) {
		t.Errorf("verified = %v, want all 3", got)
	}
	if got := versionsOf(t, pool, hash, "go", "retired"); !equalInts(got, []int{4, 5, 6}) {
		t.Errorf("retired = %v, want all 3", got)
	}
	if got := versionsOf(t, pool, hash, "python", "candidate"); len(got) != 8 {
		t.Errorf("other language candidates = %v, want untouched", got)
	}
	n, err = s.PruneCandidates(ctx, hash, "go", 5)
	if err != nil || n != 0 {
		t.Fatalf("second prune = %d, %v, want 0", n, err)
	}
	n, err = s.PruneCandidates(ctx, hash, "go", 1)
	if err != nil || n != 4 {
		t.Fatalf("keep 1 prune = %d, %v, want 4", n, err)
	}
	if got := versionsOf(t, pool, hash, "go", "candidate"); !equalInts(got, []int{14}) {
		t.Errorf("candidates = %v, want [14]", got)
	}
}

func TestPruneAllCandidates(t *testing.T) {
	s, pool := newTestStore(t)
	ctx := context.Background()
	a, _, err := s.Put(ctx, loadFixture(t, "retry_a.json"))
	if err != nil {
		t.Fatal(err)
	}
	c, _, err := s.Put(ctx, loadFixture(t, "retry_c.json"))
	if err != nil {
		t.Fatal(err)
	}
	for _, h := range []string{a.Hash, c.Hash} {
		seedRenderings(t, pool, h, "go", "candidate", 1, 7)
		seedRenderings(t, pool, h, "python", "candidate", 1, 6)
	}
	n, err := s.PruneAllCandidates(ctx, a.Hash, 5)
	if err != nil || n != 3 {
		t.Fatalf("one function = %d, %v, want 3", n, err)
	}
	if got := versionsOf(t, pool, c.Hash, "go", "candidate"); len(got) != 7 {
		t.Errorf("other function candidates = %v, want untouched", got)
	}
	n, err = s.PruneAllCandidates(ctx, "", 5)
	if err != nil || n != 3 {
		t.Fatalf("every function = %d, %v, want 3", n, err)
	}
	n, err = s.PruneAllCandidates(ctx, "", 5)
	if err != nil || n != 0 {
		t.Fatalf("second run = %d, %v, want 0", n, err)
	}
}

// TestPruneCandidatesWithProvenance: a pruned candidate takes its provenance
// rows with it (the foreign key cascades), and the kept renderings' provenance
// stays. Deleting a function's renderings outright cascades the same way.
func TestPruneCandidatesWithProvenance(t *testing.T) {
	s, hash := storeWithFunction(t)
	ctx := context.Background()
	put := func(body, status string) int {
		r := validRendering()
		r.IntentHash, r.Body, r.Status = hash, body, status
		if status != "verified" {
			r.VerifiedAt = nil
		}
		v, err := putR(t, s, r)
		if err != nil {
			t.Fatal(err)
		}
		for _, leaf := range []string{"l1", "l2"} {
			if err := s.AddProvenance(ctx, hash, "go", v, Provenance{Project: "proj", RunID: "run", LeafID: leaf}, "store"); err != nil {
				t.Fatal(err)
			}
		}
		return v
	}
	provCount := func(version int) int {
		t.Helper()
		var n int
		if err := s.pool.QueryRow(ctx,
			`select count(*) from rendering_provenance where intent_hash = $1 and lang = 'go' and version = $2`,
			hash, version).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	verified := put("served", "verified")
	var cands []int
	for _, b := range []string{"c1", "c2", "c3", "c4"} {
		cands = append(cands, put(b, "candidate"))
	}

	if n, err := s.PruneAllCandidates(ctx, hash, 3); err != nil || n != 1 {
		t.Fatalf("prune one function = %d, %v, want 1", n, err)
	}
	if n, err := s.PruneAllCandidates(ctx, "", 1); err != nil || n != 2 {
		t.Fatalf("prune every function = %d, %v, want 2", n, err)
	}
	if got := versionsOf(t, s.pool, hash, "go", "candidate"); !equalInts(got, cands[3:]) {
		t.Errorf("candidates = %v, want %v", got, cands[3:])
	}
	for _, v := range cands[:3] {
		if n := provCount(v); n != 0 {
			t.Errorf("pruned v%d keeps %d provenance rows", v, n)
		}
	}
	for _, v := range []int{verified, cands[3]} {
		if n := provCount(v); n != 2 {
			t.Errorf("kept v%d has %d provenance rows, want 2", v, n)
		}
	}

	for _, q := range []string{
		`delete from renderings where intent_hash = $1`,
		`delete from test_vectors where intent_hash = $1`,
		`delete from functions where intent_hash = $1`,
	} {
		if _, err := s.pool.Exec(ctx, q, hash); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	var left int
	if err := s.pool.QueryRow(ctx, `select count(*) from rendering_provenance`).Scan(&left); err != nil || left != 0 {
		t.Fatalf("provenance rows left = %d, %v, want 0", left, err)
	}
}

func TestPruneValidatedBeforeDB(t *testing.T) {
	s := NewStore(nil)
	ctx := context.Background()
	for _, keep := range []int{0, -1} {
		if _, err := s.PruneCandidates(ctx, hashA, "go", keep); err == nil || !strings.Contains(err.Error(), "keep must be at least 1") {
			t.Errorf("keep %d err = %v", keep, err)
		}
		if _, err := s.PruneAllCandidates(ctx, "", keep); err == nil || !strings.Contains(err.Error(), "keep must be at least 1") {
			t.Errorf("all keep %d err = %v", keep, err)
		}
	}
	if _, err := s.PruneCandidates(ctx, "abc", "go", 5); err == nil || !strings.Contains(err.Error(), "intent_hash must be") {
		t.Errorf("bad hash err = %v", err)
	}
	if _, err := s.PruneCandidates(ctx, hashA, "Go", 5); err == nil || !strings.Contains(err.Error(), "must match") {
		t.Errorf("bad lang err = %v", err)
	}
	if _, err := s.PruneAllCandidates(ctx, "abc", 5); err == nil || !strings.Contains(err.Error(), "intent_hash must be") {
		t.Errorf("all bad hash err = %v", err)
	}
}
