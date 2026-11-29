package catalog

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"reflect"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

func bodyHash(body string) string {
	sum := sha256.Sum256([]byte(body))
	return hex.EncodeToString(sum[:])
}

// newFn stores a function whose contract differs from the others by object and returns its hash.
func newFn(t *testing.T, s *Store, object string) string {
	t.Helper()
	c := loadFixture(t, "retry_a.json")
	c.Object = object
	key, _, err := s.Put(context.Background(), c)
	if err != nil {
		t.Fatal(err)
	}
	return key.Hash
}

// pinOf is the pin a store would send for version v of hash with body.
func pinOf(hash string, v int, body string) HelperPin {
	return HelperPin{Hash: hash, Version: v, ContentHash: bodyHash(body), BundleVersion: "bv1-" + strings.Repeat("d", 64)}
}

// putWith stores a rendering of hash with pins and the given status and returns its version.
func putWith(t *testing.T, s *Store, hash, body, status string, pins ...HelperPin) (int, error) {
	t.Helper()
	now := time.Now()
	r := Rendering{IntentHash: hash, Lang: "go", Body: body, BehaviorHash: hashB, Status: status, Helpers: pins}
	if status == "verified" {
		r.VerifiedAt, r.SuiteJSON = &now, suiteJSON(namedSuite("v"))
	}
	return putR(t, s, r)
}

// verifyFn stores a verified body for hash with pins and returns its pin.
func verifyFn(t *testing.T, s *Store, hash, body string, pins ...HelperPin) HelperPin {
	t.Helper()
	v, err := putWith(t, s, hash, body, "verified", pins...)
	if err != nil {
		t.Fatal(err)
	}
	return pinOf(hash, v, body)
}

func countWhere(t *testing.T, pool *pgxpool.Pool, query string, args ...any) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(context.Background(), query, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func applyBefore(t *testing.T, pool *pgxpool.Pool, limit string) {
	t.Helper()
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `create table if not exists schema_migrations (
		version text primary key,
		applied_at timestamptz not null default now())`); err != nil {
		t.Fatal(err)
	}
	names, err := migrationFiles()
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range names {
		if name >= limit {
			break
		}
		if ok, err := applyOne(ctx, pool, name); err != nil || !ok {
			t.Fatalf("apply %s: %v %v", name, ok, err)
		}
	}
}

func TestMigration0008Applies(t *testing.T) {
	pool := newTestPool(t)
	ctx := context.Background()
	applyBefore(t, pool, "0008")
	s := NewStore(pool)
	h := newFn(t, s, "Test.Plain")
	verifyFn(t, s, h, "package x")

	if n, err := migrate(ctx, pool); err != nil || n != 1 {
		t.Fatalf("migrate 0008: n=%d err=%v", n, err)
	}
	for name, q := range map[string]string{
		"table":    `select count(*) from pg_tables where schemaname = current_schema() and tablename = 'rendering_helpers'`,
		"index":    `select count(*) from pg_indexes where schemaname = current_schema() and indexname = 'rendering_helpers_helper_idx'`,
		"recorded": `select count(*) from schema_migrations where version like '0008_%'`,
	} {
		if got := countWhere(t, pool, q); got != 1 {
			t.Errorf("%s: count = %d, want 1", name, got)
		}
	}
	r, err := s.VerifiedBody(ctx, h, "go")
	if err != nil || len(r.Helpers) != 0 || r.Body != "package x" {
		t.Fatalf("existing rendering after 0008: %+v %v", r, err)
	}
	if n, err := migrate(ctx, pool); err != nil || n != 0 {
		t.Fatalf("second migrate: n=%d err=%v", n, err)
	}
}

// 0008 sets a 5 s lock_timeout, so a transaction holding a conflicting lock on renderings fails the migration fast
// instead of queueing every rendering write behind the foreign keys.
func TestMigration0008LockTimeout(t *testing.T) {
	pool := newTestPool(t)
	ctx := context.Background()
	applyBefore(t, pool, "0008")
	blocker, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = blocker.Rollback(ctx) }()
	if _, err := blocker.Exec(ctx, `lock table renderings in row exclusive mode`); err != nil {
		t.Fatal(err)
	}
	mctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	start := time.Now()
	_, err = migrate(mctx, pool)
	var pe *pgconn.PgError
	if !errors.As(err, &pe) || pe.Code != "55P03" {
		t.Fatalf("migrate with renderings held: err %v, want lock_not_available (55P03)", err)
	}
	if d := time.Since(start); d > 15*time.Second {
		t.Fatalf("migrate took %v", d)
	}
	_ = blocker.Rollback(ctx)
	if n := countWhere(t, pool, `select count(*) from schema_migrations where version like '0008_%'`); n != 0 {
		t.Fatalf("0008 recorded after a failed migrate: n=%d", n)
	}
}

func TestRenderingHelpersChecks(t *testing.T) {
	s, pool := newTestStore(t)
	ctx := context.Background()
	a, b := newFn(t, s, "Test.A"), newFn(t, s, "Test.B")
	seedRenderings(t, pool, a, "go", "candidate", 1, 1)
	seedRenderings(t, pool, b, "go", "candidate", 1, 1)
	const ins = `insert into rendering_helpers (intent_hash, lang, version, helper_hash, helper_lang, helper_version,
		helper_content_hash, helper_bundle_version) values ($1, 'go', 1, $2, $3, $4, $5, $6)`
	good := "bv1-" + strings.Repeat("d", 64)
	cc := strings.Repeat("c", 64)
	cases := []struct {
		name        string
		from, to    string
		lang        string
		version     int
		contentHash string
		bundle      string
	}{
		{"self edge", a, a, "go", 1, cc, good},
		{"bv2 version", a, b, "go", 1, cc, "bv2-" + strings.Repeat("d", 64)},
		{"python helper", a, b, "python", 1, cc, good},
		{"version zero", a, b, "go", 0, cc, good},
		{"short content hash", a, b, "go", 1, "abc", good},
	}
	for _, c := range cases {
		if _, err := pool.Exec(ctx, ins, c.from, c.to, c.lang, c.version, c.contentHash, c.bundle); err == nil {
			t.Errorf("%s: accepted", c.name)
		}
	}
	if _, err := pool.Exec(ctx, ins, a, b, "go", 1, cc, good); err != nil {
		t.Fatalf("valid edge refused: %v", err)
	}
	if _, err := pool.Exec(ctx, `delete from renderings where intent_hash = $1`, b); err == nil {
		t.Error("deleting a pinned helper rendering succeeded")
	}
	if _, err := pool.Exec(ctx, `delete from renderings where intent_hash = $1`, a); err != nil {
		t.Errorf("deleting the pinning rendering failed: %v", err)
	}
	if n := countWhere(t, pool, `select count(*) from rendering_helpers`); n != 0 {
		t.Errorf("%d edges left after the pinning rendering was deleted", n)
	}
}

func TestPutRenderingWithHelpers(t *testing.T) {
	s, pool := newTestStore(t)
	ctx := context.Background()
	h1, h2, r := newFn(t, s, "Test.H1"), newFn(t, s, "Test.H2"), newFn(t, s, "Test.Root")
	p1, p2 := verifyFn(t, s, h1, "package h1"), verifyFn(t, s, h2, "package h2")
	v, err := putWith(t, s, r, "package root", "verified", p2, p1)
	if err != nil || v != 1 {
		t.Fatalf("put with helpers: v=%d err=%v", v, err)
	}
	if n := countWhere(t, pool, `select count(*) from rendering_helpers where intent_hash = $1`, r); n != 2 {
		t.Fatalf("%d edges, want 2", n)
	}
	got, err := s.VerifiedBody(ctx, r, "go")
	want := []HelperPin{p1, p2}
	if want[0].Hash > want[1].Hash {
		want[0], want[1] = want[1], want[0]
	}
	if err != nil || !reflect.DeepEqual(got.Helpers, want) {
		t.Fatalf("pins %+v err %v, want %+v", got.Helpers, err, want)
	}
	// a candidate keeps its edges too
	cv, err := putWith(t, s, r, "package root2", "candidate", p1)
	if err != nil || cv != 2 {
		t.Fatalf("candidate with helpers: v=%d err=%v", cv, err)
	}
	if n := countWhere(t, pool, `select count(*) from rendering_helpers where intent_hash = $1 and version = 2`, r); n != 1 {
		t.Fatalf("%d candidate edges, want 1", n)
	}
	// plain stores are unchanged
	plain := newFn(t, s, "Test.Plain")
	if v, err := putWith(t, s, plain, "package p", "verified"); err != nil || v != 1 {
		t.Fatalf("plain put: %d %v", v, err)
	}
	if _, err := putWith(t, s, r, "package self", "verified", pinOf(r, 1, "package root")); err == nil {
		t.Error("a function pinned itself")
	}
}

func TestPutRenderingHelperNotServed(t *testing.T) {
	s, pool := newTestStore(t)
	ctx := context.Background()
	body := "package h"
	setup := map[string]func(h string) HelperPin{
		"candidate": func(h string) HelperPin {
			if err := s.PutVectors(ctx, h, namedSuite("v")); err != nil {
				t.Fatal(err)
			}
			seedRenderings(t, pool, h, "go", "candidate", 1, 1)
			return HelperPin{Hash: h, Version: 1, ContentHash: strings.Repeat("c", 64), BundleVersion: "bv1-" + strings.Repeat("d", 64)}
		},
		"retired": func(h string) HelperPin {
			if err := s.PutVectors(ctx, h, namedSuite("v")); err != nil {
				t.Fatal(err)
			}
			seedRenderings(t, pool, h, "go", "retired", 1, 1)
			return HelperPin{Hash: h, Version: 1, ContentHash: strings.Repeat("c", 64), BundleVersion: "bv1-" + strings.Repeat("d", 64)}
		},
		"unconfirmed suite": func(h string) HelperPin {
			if _, err := s.PutModelVectors(ctx, h, namedSuite("v"), "m"); err != nil {
				t.Fatal(err)
			}
			seedRenderings(t, pool, h, "go", "verified", 1, 1)
			return HelperPin{Hash: h, Version: 1, ContentHash: strings.Repeat("c", 64), BundleVersion: "bv1-" + strings.Repeat("d", 64)}
		},
		"not the lowest verified": func(h string) HelperPin {
			verifyFn(t, s, h, body)
			return verifyFn(t, s, h, body+"2")
		},
		"missing version": func(h string) HelperPin { return pinOf(h, 7, body) },
	}
	i := 0
	for name, mk := range setup {
		i++
		h := newFn(t, s, "Test.Helper"+string(rune('A'+i)))
		root := newFn(t, s, "Test.Root"+string(rune('A'+i)))
		pin := mk(h)
		_, err := putWith(t, s, root, "package root", "verified", pin)
		if !errors.Is(err, ErrHelperChanged) {
			t.Errorf("%s: err = %v, want ErrHelperChanged", name, err)
		}
		if n := countWhere(t, pool, `select count(*) from renderings where intent_hash = $1`, root); n != 0 {
			t.Errorf("%s: %d rendering rows added", name, n)
		}
	}
}

func TestPutRenderingHelperContentChanged(t *testing.T) {
	s, pool := newTestStore(t)
	h, r := newFn(t, s, "Test.H"), newFn(t, s, "Test.R")
	p := verifyFn(t, s, h, "package h")
	p.ContentHash = bodyHash("package other")
	if _, err := putWith(t, s, r, "package root", "verified", p); !errors.Is(err, ErrHelperChanged) {
		t.Fatalf("err = %v, want ErrHelperChanged", err)
	}
	if n := countWhere(t, pool, `select count(*) from renderings where intent_hash = $1`, r); n != 0 {
		t.Fatalf("%d rendering rows added", n)
	}
}

func TestPutRenderingFunctionCycle(t *testing.T) {
	s, pool := newTestStore(t)
	r, h := newFn(t, s, "Test.R"), newFn(t, s, "Test.H")
	pr := verifyFn(t, s, r, "package r")
	ph := verifyFn(t, s, h, "package h", pr)
	if _, err := putWith(t, s, r, "package r2", "verified", ph); !errors.Is(err, ErrHelperCycle) {
		t.Fatalf("err = %v, want ErrHelperCycle", err)
	}
	if n := countWhere(t, pool, `select count(*) from renderings where intent_hash = $1`, r); n != 1 {
		t.Fatalf("%d root renderings, want 1", n)
	}
	// an indirect cycle: R2 pins Q which pins H which pins R
	q := newFn(t, s, "Test.Q")
	pq := verifyFn(t, s, q, "package q", ph)
	if _, err := putWith(t, s, r, "package r3", "candidate", pq); !errors.Is(err, ErrHelperCycle) {
		t.Fatalf("indirect: err = %v, want ErrHelperCycle", err)
	}
}

func TestPutRenderingConcurrentCycle(t *testing.T) {
	s, _ := newTestStore(t)
	r, h := newFn(t, s, "Test.R"), newFn(t, s, "Test.H")
	pr, ph := verifyFn(t, s, r, "package r"), verifyFn(t, s, h, "package h")
	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i, job := range []struct {
		fn   string
		body string
		pin  HelperPin
	}{{r, "package r2", ph}, {h, "package h2", pr}} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, errs[i] = putWith(t, s, job.fn, job.body, "verified", job.pin)
		}()
	}
	wg.Wait()
	ok, cyc := 0, 0
	for _, err := range errs {
		switch {
		case err == nil:
			ok++
		case errors.Is(err, ErrHelperCycle):
			cyc++
		default:
			t.Errorf("unexpected error: %v", err)
		}
	}
	if ok != 1 || cyc != 1 {
		t.Fatalf("%d succeeded, %d cycles: %v", ok, cyc, errs)
	}
}

func TestClosureOfDiamond(t *testing.T) {
	s, _ := newTestStore(t)
	ctx := context.Background()
	d, b, c, a := newFn(t, s, "Test.D"), newFn(t, s, "Test.B"), newFn(t, s, "Test.C"), newFn(t, s, "Test.A")
	pd := verifyFn(t, s, d, "package d")
	pb := verifyFn(t, s, b, "package b", pd)
	pc := verifyFn(t, s, c, "package c", pd)
	verifyFn(t, s, a, "package a", pb, pc)
	rows, err := s.ClosureOf(ctx, a, 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 3 {
		t.Fatalf("%d rows, want 3 (each once): %+v", len(rows), rows)
	}
	by := map[string]ClosureRow{}
	for _, r := range rows {
		by[r.Hash] = r
	}
	if by[b].Depth != 1 || by[c].Depth != 1 || by[d].Depth != 1 && by[d].Depth != 2 {
		t.Fatalf("depths %d %d %d", by[b].Depth, by[c].Depth, by[d].Depth)
	}
	if by[d].Depth != 2 {
		t.Errorf("shared leaf depth = %d, want the longest path, 2", by[d].Depth)
	}
	got := by[b]
	if got.Body != "package b" || got.ContentHash != bodyHash("package b") || got.Status != "verified" || got.Version != 1 ||
		!got.Trusted || !got.Lowest || len(got.Pins) != 1 || got.Pins[0].Hash != d || got.Pins[0].Version != 1 {
		t.Fatalf("row for b: %+v", got)
	}
	if len(by[d].Pins) != 0 {
		t.Errorf("leaf has pins: %+v", by[d].Pins)
	}
	if none, err := s.ClosureOf(ctx, d, 1); err != nil || len(none) != 0 {
		t.Fatalf("closure of a leaf: %+v %v", none, err)
	}
}

func TestClosureOfDepthLimit(t *testing.T) {
	s, _ := newTestStore(t)
	var hashes []string
	for i := 0; i < 7; i++ {
		hashes = append(hashes, newFn(t, s, "Test.Chain"+string(rune('A'+i))))
	}
	var pin *HelperPin
	for i := len(hashes) - 1; i >= 0; i-- {
		var pins []HelperPin
		if pin != nil {
			pins = []HelperPin{*pin}
		}
		p := verifyFn(t, s, hashes[i], "package f"+string(rune('a'+i)), pins...)
		pin = &p
	}
	rows, err := s.ClosureOf(context.Background(), hashes[0], 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 5 {
		t.Fatalf("%d rows, want 5 (depth MaxDepth+1)", len(rows))
	}
	deepest := 0
	for _, r := range rows {
		deepest = max(deepest, r.Depth)
	}
	if deepest != 5 {
		t.Fatalf("deepest %d, want 5", deepest)
	}
}

func TestVerifiedBodyCarriesPins(t *testing.T) {
	s, _ := newTestStore(t)
	ctx := context.Background()
	h, r := newFn(t, s, "Test.H"), newFn(t, s, "Test.R")
	p := verifyFn(t, s, h, "package h")
	verifyFn(t, s, r, "package r", p)
	got, err := s.VerifiedBody(ctx, r, "go")
	if err != nil || !reflect.DeepEqual(got.Helpers, []HelperPin{p}) {
		t.Fatalf("verified body pins %+v %v", got.Helpers, err)
	}
	// the pending path carries them too
	h2, r2 := newFn(t, s, "Test.H2"), newFn(t, s, "Test.R2")
	p2 := verifyFn(t, s, h2, "package h2")
	if _, err := s.PutModelVectors(ctx, r2, namedSuite("v"), "m"); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if _, err := s.PutRendering(ctx, Rendering{IntentHash: r2, Lang: "go", Body: "package r2", BehaviorHash: hashB, Status: "verified",
		VerifiedAt: &now, SuiteJSON: suiteJSON(namedSuite("v")), Helpers: []HelperPin{p2}}); err != nil {
		t.Fatal(err)
	}
	pend, err := s.PendingBody(ctx, r2, "go")
	if err != nil || !reflect.DeepEqual(pend.Helpers, []HelperPin{p2}) {
		t.Fatalf("pending body pins %+v %v", pend.Helpers, err)
	}
}

func TestFindVerifiedByBodyMatchesPinSet(t *testing.T) {
	s, _ := newTestStore(t)
	ctx := context.Background()
	h1, h2, r := newFn(t, s, "Test.H1"), newFn(t, s, "Test.H2"), newFn(t, s, "Test.R")
	p1, p2 := verifyFn(t, s, h1, "package h1"), verifyFn(t, s, h2, "package h2")
	verifyFn(t, s, r, "package r", p1)
	find := func(pins []HelperPin) error {
		_, err := s.FindVerifiedByBody(ctx, r, "go", []byte("package r"), pins)
		return err
	}
	if err := find([]HelperPin{p1}); err != nil {
		t.Fatalf("same body and pins: %v", err)
	}
	other := p1
	other.BundleVersion, other.ContentHash = "bv1-"+strings.Repeat("e", 64), strings.Repeat("e", 64)
	if err := find([]HelperPin{other}); err != nil {
		t.Errorf("only (hash, version) are compared: %v", err)
	}
	for name, pins := range map[string][]HelperPin{
		"no pins": nil, "empty": {}, "other version": {withVersion(p1, 2)}, "other helper": {p2},
		"more pins": {p1, p2},
	} {
		if err := find(pins); !errors.Is(err, ErrNotFound) {
			t.Errorf("%s: err = %v, want ErrNotFound", name, err)
		}
	}
	for name, pins := range map[string][]HelperPin{"same hash twice": {p1, p1}, "same hash two versions": {p1, withVersion(p1, 2)},
		"self": {pinOf(r, 1, "package r")}, "malformed": {{Hash: h1, Version: 1}}} {
		if err := find(pins); err == nil || errors.Is(err, ErrNotFound) {
			t.Errorf("%s: err = %v, want a validation error", name, err)
		}
	}
	// a body without pins is not found with pins
	plain := newFn(t, s, "Test.Plain")
	verifyFn(t, s, plain, "package plain")
	if _, err := s.FindVerifiedByBody(ctx, plain, "go", []byte("package plain"), []HelperPin{p1}); !errors.Is(err, ErrNotFound) {
		t.Errorf("plain body found with pins: %v", err)
	}
	if _, err := s.FindVerifiedByBody(ctx, plain, "go", []byte("package plain"), []HelperPin{}); err != nil {
		t.Errorf("plain body with empty pins: %v", err)
	}
}

func TestRetirePinnedHelperRefused(t *testing.T) {
	s, pool := newTestStore(t)
	ctx := context.Background()
	h, r := newFn(t, s, "Test.H"), newFn(t, s, "Test.R")
	p := verifyFn(t, s, h, "package h")
	verifyFn(t, s, r, "package r", p)
	// make the helper's suite an unconfirmed model suite, as a supersede expects
	if _, err := pool.Exec(ctx, `update test_vectors set source = 'model', proposer = 'x', confirmed_at = null, confirmed_by = null
		where intent_hash = $1`, h); err != nil {
		t.Fatal(err)
	}
	err := s.PutVectors(ctx, h, namedSuite("different"))
	if !errors.Is(err, ErrPinnedHelper) {
		t.Fatalf("err = %v, want ErrPinnedHelper", err)
	}
	if n := countWhere(t, pool, `select count(*) from renderings where intent_hash = $1 and status = 'verified'`, h); n != 1 {
		t.Fatalf("%d verified helper renderings, want 1 (nothing retired)", n)
	}
	if n := countWhere(t, pool, `select count(*) from test_vectors where intent_hash = $1 and source = 'model'`, h); n != 1 {
		t.Fatal("the suite was replaced")
	}
	// once the pinning root is retired the helper may be retired
	if _, err := pool.Exec(ctx, `update renderings set status = 'retired' where intent_hash = $1`, r); err != nil {
		t.Fatal(err)
	}
	if err := s.PutVectors(ctx, h, namedSuite("different")); err != nil {
		t.Fatalf("supersede after the root retired: %v", err)
	}
}

func TestPruneKeepsPinned(t *testing.T) {
	s, pool := newTestStore(t)
	ctx := context.Background()
	h, r := newFn(t, s, "Test.H"), newFn(t, s, "Test.R")
	seedRenderings(t, pool, h, "go", "candidate", 1, 2)
	seedRenderings(t, pool, r, "go", "candidate", 1, 1)
	if _, err := pool.Exec(ctx, `insert into rendering_helpers (intent_hash, lang, version, helper_hash, helper_lang, helper_version,
		helper_content_hash, helper_bundle_version) values ($1, 'go', 1, $2, 'go', 1, $3, $4)`,
		r, h, strings.Repeat("c", 64), "bv1-"+strings.Repeat("d", 64)); err != nil {
		t.Fatal(err)
	}
	if n, err := s.PruneCandidates(ctx, h, "go", 1); err != nil || n != 0 {
		t.Fatalf("pruned %d (err %v), want 0: version 1 is pinned and version 2 is the newest", n, err)
	}
	if got := versionsOf(t, pool, h, "go", "candidate"); !equalInts(got, []int{1, 2}) {
		t.Fatalf("versions %v", got)
	}
}

func TestPruneCascadesCandidateEdges(t *testing.T) {
	s, pool := newTestStore(t)
	ctx := context.Background()
	h, r := newFn(t, s, "Test.H"), newFn(t, s, "Test.R")
	p := verifyFn(t, s, h, "package h")
	if _, err := putWith(t, s, r, "package r1", "candidate", p); err != nil {
		t.Fatal(err)
	}
	if _, err := putWith(t, s, r, "package r2", "candidate"); err != nil {
		t.Fatal(err)
	}
	if n := countWhere(t, pool, `select count(*) from rendering_helpers`); n != 1 {
		t.Fatalf("%d edges before prune", n)
	}
	if n, err := s.PruneCandidates(ctx, r, "go", 1); err != nil || n != 1 {
		t.Fatalf("pruned %d err %v, want 1", n, err)
	}
	if n := countWhere(t, pool, `select count(*) from rendering_helpers`); n != 0 {
		t.Fatalf("%d edges after the candidate was pruned", n)
	}
}

func TestPinnedByCounts(t *testing.T) {
	s, pool := newTestStore(t)
	ctx := context.Background()
	h, r1, r2 := newFn(t, s, "Test.H"), newFn(t, s, "Test.R1"), newFn(t, s, "Test.R2")
	p := verifyFn(t, s, h, "package h")
	if n, err := s.PinnedBy(ctx, h); err != nil || n != 0 {
		t.Fatalf("before: %d %v", n, err)
	}
	verifyFn(t, s, r1, "package r1", p)
	if _, err := putWith(t, s, r2, "package r2", "candidate", p); err != nil {
		t.Fatal(err)
	}
	if n, err := s.PinnedBy(ctx, h); err != nil || n != 2 {
		t.Fatalf("two pinners: %d %v", n, err)
	}
	if _, err := pool.Exec(ctx, `update renderings set status = 'retired' where intent_hash = $1`, r2); err != nil {
		t.Fatal(err)
	}
	if n, err := s.PinnedBy(ctx, h); err != nil || n != 1 {
		t.Fatalf("after retiring one: %d %v", n, err)
	}
	if _, err := s.PinnedBy(ctx, "bad"); err == nil {
		t.Error("malformed hash accepted")
	}
}

func TestReachesFunction(t *testing.T) {
	s, _ := newTestStore(t)
	ctx := context.Background()
	a, b, c := newFn(t, s, "Test.A"), newFn(t, s, "Test.B"), newFn(t, s, "Test.C")
	pc := verifyFn(t, s, c, "package c")
	pb := verifyFn(t, s, b, "package b", pc)
	for _, tc := range []struct {
		from   []string
		target string
		want   bool
	}{{[]string{b}, c, true}, {[]string{c}, b, false}, {[]string{b}, b, true}, {[]string{a}, c, false}, {nil, c, false}} {
		got, err := s.ReachesFunction(ctx, tc.from, tc.target)
		if err != nil || got != tc.want {
			t.Errorf("ReachesFunction(%v, %s) = %v, %v; want %v", tc.from, tc.target[:4], got, err, tc.want)
		}
	}
	_ = pb
}

func withVersion(p HelperPin, v int) HelperPin {
	p.Version = v
	return p
}

// TestWalkQueriesUseIndexes: the recursive walks run under the global helpers lock, so they must reach rendering_helpers
// and renderings by their primary keys. A cast on a char(64) key column (hash::text) keeps the planner from using the
// key and shows in the plan as a cast in a join condition. Whether a tiny table is joined by nested loop or hash is
// the planner's cost choice, so the test looks for the cast, not for the join method.
func TestWalkQueriesUseIndexes(t *testing.T) {
	s, pool := newTestStore(t)
	ctx := context.Background()
	h, r := newFn(t, s, "Test.H"), newFn(t, s, "Test.R")
	p := verifyFn(t, s, h, "package h")
	verifyFn(t, s, r, "package r", p)
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	keyCast := regexp.MustCompile(`\(\w*\.?(intent_hash|helper_hash)\)::text`)
	for name, q := range map[string]struct {
		sql  string
		args []any
	}{
		"reaches": {reachSQL, []any{[]string{h}, r}},
		"closure": {closureSQL, []any{r, 1, MaxClosureDepth + 1}},
	} {
		var raw []byte
		if err := tx.QueryRow(ctx, "explain (format json) "+q.sql, q.args...).Scan(&raw); err != nil {
			t.Fatalf("%s: explain: %v", name, err)
		}
		if m := keyCast.Find(raw); m != nil {
			t.Errorf("%s: plan casts a key column: %s", name, m)
		}
	}
}

// TestPinWaitsForRetire: a store that pins H takes a share lock on H's function row, so it cannot slip between a
// retire's pinned-check and its update. The retire here is driven by hand: its transaction holds the function row
// lock (as lockFunction does) and has run the pinned-check; the store must wait for it, then see H retired.
func TestPinWaitsForRetire(t *testing.T) {
	s, pool := newTestStore(t)
	ctx := context.Background()
	h, r := newFn(t, s, "Test.H"), newFn(t, s, "Test.R")
	p := verifyFn(t, s, h, "package h")
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := lockFunction(ctx, tx, h); err != nil {
		t.Fatal(err)
	}
	if pinned, err := pinnedAmong(ctx, tx, h); err != nil || pinned {
		t.Fatalf("pinned-check: %v %v", pinned, err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := putWith(t, s, r, "package r", "verified", p)
		done <- err
	}()
	select {
	case err := <-done:
		t.Fatalf("the store finished while the retire held the function row: %v", err)
	case <-time.After(700 * time.Millisecond):
	}
	if _, err := tx.Exec(ctx, `update renderings set status = 'retired' where intent_hash = $1`, h); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-done; !errors.Is(err, ErrHelperChanged) {
		t.Fatalf("err = %v, want ErrHelperChanged", err)
	}
	if n := countWhere(t, pool, `select count(*) from rendering_helpers`); n != 0 {
		t.Fatalf("%d edges to a retired rendering", n)
	}
}

// A helper with no verified rendering at all is reported as not the lowest one, not as an error.
func TestClosureOfHelperWithoutVerified(t *testing.T) {
	s, pool := newTestStore(t)
	ctx := context.Background()
	h, r := newFn(t, s, "Test.H"), newFn(t, s, "Test.R")
	p := verifyFn(t, s, h, "package h")
	verifyFn(t, s, r, "package r", p)
	if _, err := pool.Exec(ctx, `update renderings set status = 'retired' where intent_hash = $1`, h); err != nil {
		t.Fatal(err)
	}
	rows, err := s.ClosureOf(ctx, r, 1)
	if err != nil || len(rows) != 1 || rows[0].Lowest || rows[0].Status != "retired" {
		t.Fatalf("rows %+v err %v", rows, err)
	}
}
