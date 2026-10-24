package catalog

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

func storedSuiteRow(t *testing.T, s *Store, hash string) (source, proposer, by string, confirmed bool) {
	t.Helper()
	var p, b *string
	err := s.pool.QueryRow(context.Background(),
		`select source, proposer, confirmed_by, confirmed_at is not null from test_vectors where intent_hash = $1`, hash).
		Scan(&source, &p, &b, &confirmed)
	if err != nil {
		t.Fatal(err)
	}
	if p != nil {
		proposer = *p
	}
	if b != nil {
		by = *b
	}
	return
}

func rendStatuses(t *testing.T, s *Store, hash string) map[int]string {
	t.Helper()
	rows, err := s.pool.Query(context.Background(),
		`select version, status from renderings where intent_hash = $1`, hash)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[int]string{}
	for rows.Next() {
		var v int
		var st string
		if err := rows.Scan(&v, &st); err != nil {
			t.Fatal(err)
		}
		out[v] = st
	}
	return out
}

func digestOf(t *testing.T, s *Store, hash string) string {
	t.Helper()
	info, err := s.VectorsInfo(context.Background(), hash)
	if err != nil {
		t.Fatal(err)
	}
	return info.Digest
}

func TestMigration0006Applies(t *testing.T) {
	pool := newTestPool(t)
	ctx := context.Background()
	names, err := migrationFiles()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `create table schema_migrations (
		version text primary key, applied_at timestamptz not null default now())`); err != nil {
		t.Fatal(err)
	}
	var last string
	for _, n := range names {
		if n >= "0006" {
			break
		}
		body, err := migrationsFS.ReadFile("migrations/" + n)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, string(body)); err != nil {
			t.Fatalf("apply %s: %v", n, err)
		}
		if _, err := pool.Exec(ctx, `insert into schema_migrations (version) values ($1)`, n); err != nil {
			t.Fatal(err)
		}
		last = n
	}
	if last != "0005_builds.sql" {
		t.Fatalf("last migration before 0006 = %q", last)
	}
	for _, name := range []string{"builds_status_check", "build_attempts_status_check"} {
		var got int
		if err := pool.QueryRow(ctx,
			`select count(*) from pg_constraint where conname = $1 and connamespace = current_schema()::regnamespace`, name).Scan(&got); err != nil || got != 1 {
			t.Fatalf("constraint %s at 0005: count=%d err=%v", name, got, err)
		}
	}
	// A pre-existing suite and build row.
	hash := strings.Repeat("c", 64)
	if _, err := pool.Exec(ctx, `insert into functions (intent_hash, intent_path, canonical, contract) values ($1, 'a.b.c', 'c', '{}')`, hash); err != nil {
		t.Fatalf("seed function: %v", err)
	}
	if _, err := pool.Exec(ctx, `insert into test_vectors (intent_hash, vectors) values ($1, '[]')`, hash); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx,
		`insert into builds (id, intent_hash, lang, origin, status, translator) values (repeat('d', 32), $1, 'python', 'cli', 'queued', 'q')`, hash); err != nil {
		t.Fatal(err)
	}
	if err := Migrate(ctx, pool); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	var source, kind string
	var proposer, by, vsrc, corr *string
	var confirmedAt *string
	if err := pool.QueryRow(ctx,
		`select source, proposer, confirmed_at::text, confirmed_by from test_vectors where intent_hash = $1`, hash).
		Scan(&source, &proposer, &confirmedAt, &by); err != nil {
		t.Fatal(err)
	}
	if source != "caller" || proposer != nil || confirmedAt != nil || by != nil {
		t.Fatalf("suite defaults: %q %v %v %v", source, proposer, confirmedAt, by)
	}
	var prop, acc *int
	if err := pool.QueryRow(ctx,
		`select kind, vectors_source, vectors_proposed, vectors_accepted, correlation from builds where id = repeat('d', 32)`).
		Scan(&kind, &vsrc, &prop, &acc, &corr); err != nil {
		t.Fatal(err)
	}
	if kind != "translate" || vsrc != nil || prop != nil || acc != nil || corr != nil {
		t.Fatalf("build defaults: %q", kind)
	}
	bad := []string{
		`update builds set status = 'unconfirmed', version = 1, finished_at = now() where id = repeat('d', 32)`,
		`update builds set kind = 'generate' where id = repeat('d', 32)`,
		`update builds set correlation = 'has space' where id = repeat('d', 32)`,
		`update builds set vectors_accepted = 13 where id = repeat('d', 32)`,
		`update test_vectors set source = 'model' where intent_hash = '` + hash + `'`,
		`update test_vectors set confirmed_at = now() where intent_hash = '` + hash + `'`,
		`update test_vectors set confirmed_by = 'bogus', confirmed_at = now() where intent_hash = '` + hash + `'`,
	}
	for _, q := range bad {
		if _, err := pool.Exec(ctx, q); err == nil {
			t.Fatalf("constraint missed: %s", q)
		}
	}
	good := []string{
		`update builds set kind = 'generate', lang = 'go', status = 'unconfirmed', version = 1, finished_at = now() where id = repeat('d', 32)`,
	}
	for _, q := range good {
		if _, err := pool.Exec(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	if _, err := pool.Exec(ctx,
		`insert into build_attempts (build_id, attempt, status, duration_ms) values (repeat('d', 32), 1, 'generator_error', 0)`); err != nil {
		t.Fatalf("generator_error attempt: %v", err)
	}
}

func TestPutModelVectorsInsertOnce(t *testing.T) {
	s, hash := storeWithFunction(t)
	ctx := context.Background()
	ins, err := s.PutModelVectors(ctx, hash, namedSuite("m1"), "qwen/p1")
	if err != nil || !ins {
		t.Fatalf("first: inserted=%v err=%v", ins, err)
	}
	ins, err = s.PutModelVectors(ctx, hash, namedSuite("m2"), "qwen/p1")
	if err != nil || ins {
		t.Fatalf("second: inserted=%v err=%v", ins, err)
	}
	got, _ := s.Vectors(ctx, hash)
	if len(got) != 1 || got[0].Name != "m1" {
		t.Fatalf("suite changed: %v", got)
	}
	info, err := s.VectorsInfo(ctx, hash)
	if err != nil || info.Source != "model" || info.Proposer != "qwen/p1" || info.Confirmed || info.ConfirmedBy != "" || len(info.Digest) != 64 {
		t.Fatalf("info = %+v err=%v", info, err)
	}
	if _, err := s.PutModelVectors(ctx, hash, namedSuite("m"), ""); err == nil {
		t.Fatal("empty proposer accepted")
	}
	if _, err := s.PutModelVectors(ctx, hash, namedSuite("m"), strings.Repeat("p", 65)); err == nil {
		t.Fatal("long proposer accepted")
	}
	if _, err := s.PutModelVectors(ctx, hash, nil, "p"); err == nil {
		t.Fatal("empty suite accepted")
	}
	if _, err := s.PutModelVectors(ctx, hashA, namedSuite("m"), "p"); err == nil || !strings.Contains(err.Error(), "unknown function") {
		t.Fatalf("unknown function: %v", err)
	}
}

func TestVectorsInfoNotFound(t *testing.T) {
	s, hash := storeWithFunction(t)
	if _, err := s.VectorsInfo(context.Background(), hash); !errors.Is(err, ErrNotFound) {
		t.Fatalf("err = %v", err)
	}
}

func TestPutModelVectorsLosesToCaller(t *testing.T) {
	s, hash := storeWithFunction(t)
	ctx := context.Background()
	if err := s.PutVectors(ctx, hash, namedSuite("caller")); err != nil {
		t.Fatal(err)
	}
	ins, err := s.PutModelVectors(ctx, hash, namedSuite("model"), "qwen/p1")
	if err != nil || ins {
		t.Fatalf("inserted=%v err=%v", ins, err)
	}
	got, _ := s.Vectors(ctx, hash)
	src, _, _, _ := storedSuiteRow(t, s, hash)
	if got[0].Name != "caller" || src != "caller" {
		t.Fatalf("suite %v source %s", got, src)
	}
	info, _ := s.VectorsInfo(ctx, hash)
	if info.Source != "caller" || !info.Confirmed || info.Proposer != "" {
		t.Fatalf("info = %+v", info)
	}
}

func TestConfirmVectorsDigest(t *testing.T) {
	s, hash := storeWithFunction(t)
	ctx := context.Background()
	if _, err := s.ConfirmVectors(ctx, hash, strings.Repeat("0", 64), "http"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("no suite: %v", err)
	}
	if _, err := s.PutModelVectors(ctx, hash, namedSuite("m"), "qwen/p1"); err != nil {
		t.Fatal(err)
	}
	digest := digestOf(t, s, hash)
	if _, err := s.ConfirmVectors(ctx, hash, strings.Repeat("0", 64), "http"); !errors.Is(err, ErrSuiteDigest) {
		t.Fatalf("wrong digest: %v", err)
	}
	if _, _, _, c := storedSuiteRow(t, s, hash); c {
		t.Fatal("wrong digest confirmed the suite")
	}
	for _, bad := range []struct{ d, by string }{
		{"abc", "http"}, {strings.ToUpper(digest), "http"}, {digest, "resubmit"}, {digest, ""},
	} {
		if _, err := s.ConfirmVectors(ctx, hash, bad.d, bad.by); err == nil || errors.Is(err, ErrSuiteDigest) {
			t.Fatalf("bad input %+v: %v", bad, err)
		}
	}
	info, err := s.ConfirmVectors(ctx, hash, digest, "http")
	if err != nil || !info.Confirmed || info.ConfirmedBy != "http" || info.Source != "model" || info.Digest != digest {
		t.Fatalf("confirm: %+v %v", info, err)
	}
	info, err = s.ConfirmVectors(ctx, hash, digest, "cli")
	if err != nil || info.ConfirmedBy != "http" {
		t.Fatalf("second confirm must be a no-op: %+v %v", info, err)
	}
}

func TestConfirmCallerSuiteNoop(t *testing.T) {
	s, hash := storeWithFunction(t)
	ctx := context.Background()
	if err := s.PutVectors(ctx, hash, namedSuite("c")); err != nil {
		t.Fatal(err)
	}
	info, err := s.ConfirmVectors(ctx, hash, digestOf(t, s, hash), "cli")
	if err != nil || info.Source != "caller" || !info.Confirmed || info.ConfirmedBy != "" {
		t.Fatalf("info = %+v err=%v", info, err)
	}
	if _, _, by, c := storedSuiteRow(t, s, hash); c || by != "" {
		t.Fatal("caller suite row was changed")
	}
}

func TestPutVectorsResubmitConfirms(t *testing.T) {
	s, hash := storeWithFunction(t)
	ctx := context.Background()
	if _, err := s.PutModelVectors(ctx, hash, namedSuite("m"), "qwen/p1"); err != nil {
		t.Fatal(err)
	}
	markVerifiedRaw(t, s, hash)
	if err := s.PutVectors(ctx, hash, namedSuite("m")); err != nil {
		t.Fatal(err)
	}
	src, _, by, c := storedSuiteRow(t, s, hash)
	if src != "model" || by != "resubmit" || !c {
		t.Fatalf("row = %s %s %v", src, by, c)
	}
	if st := rendStatuses(t, s, hash); st[1] != "verified" {
		t.Fatalf("renderings touched: %v", st)
	}
}

// markVerifiedRaw inserts a verified and a candidate go rendering directly, whatever the suite trust.
func markVerifiedRaw(t *testing.T, s *Store, hash string) {
	t.Helper()
	_, err := s.pool.Exec(context.Background(),
		`insert into renderings (intent_hash, lang, version, body, content_hash, behavior_hash, status, verified_at)
		 values ($1, 'go', 1, 'package x', $2, $2, 'verified', now()),
		        ($1, 'go', 2, 'package y', $2, $2, 'candidate', null)`, hash, strings.Repeat("e", 64))
	if err != nil {
		t.Fatal(err)
	}
}

func TestPutVectorsSupersedesModel(t *testing.T) {
	s, hash := storeWithFunction(t)
	ctx := context.Background()
	if _, err := s.PutModelVectors(ctx, hash, namedSuite("m"), "qwen/p1"); err != nil {
		t.Fatal(err)
	}
	markVerifiedRaw(t, s, hash)
	if err := s.PutVectors(ctx, hash, namedSuite("caller")); err != nil {
		t.Fatal(err)
	}
	got, _ := s.Vectors(ctx, hash)
	src, prop, by, c := storedSuiteRow(t, s, hash)
	if got[0].Name != "caller" || src != "caller" || prop != "" || by != "" || c {
		t.Fatalf("suite = %v %s %q %q %v", got, src, prop, by, c)
	}
	st := rendStatuses(t, s, hash)
	if st[1] != "retired" || st[2] != "retired" {
		t.Fatalf("renderings = %v", st)
	}
	var verifiedAt *string
	if err := s.pool.QueryRow(context.Background(),
		`select verified_at::text from renderings where intent_hash = $1 and version = 1`, hash).Scan(&verifiedAt); err != nil || verifiedAt == nil {
		t.Fatalf("verified_at must be kept: %v %v", verifiedAt, err)
	}
}

func TestPutVectorsConfirmedModelIsFixed(t *testing.T) {
	s, hash := storeWithFunction(t)
	ctx := context.Background()
	if _, err := s.PutModelVectors(ctx, hash, namedSuite("m"), "qwen/p1"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ConfirmVectors(ctx, hash, digestOf(t, s, hash), "http"); err != nil {
		t.Fatal(err)
	}
	markVerifiedRaw(t, s, hash)
	if err := s.PutVectors(ctx, hash, namedSuite("other")); !errors.Is(err, ErrVectorsExist) {
		t.Fatalf("different: %v", err)
	}
	if err := s.PutVectors(ctx, hash, namedSuite("m")); err != nil {
		t.Fatalf("same: %v", err)
	}
	if st := rendStatuses(t, s, hash); st[1] != "verified" {
		t.Fatalf("renderings = %v", st)
	}
	if _, _, by, _ := storedSuiteRow(t, s, hash); by != "http" {
		t.Fatalf("confirmed_by = %q", by)
	}
}

func TestPutVectorsCallerUnchanged(t *testing.T) {
	s, hash := storeWithFunction(t)
	ctx := context.Background()
	if err := s.PutVectors(ctx, hash, namedSuite("c")); err != nil {
		t.Fatal(err)
	}
	markVerifiedRaw(t, s, hash)
	if err := s.PutVectors(ctx, hash, namedSuite("c")); err != nil {
		t.Fatalf("same: %v", err)
	}
	if err := s.PutVectors(ctx, hash, namedSuite("d")); !errors.Is(err, ErrVectorsExist) {
		t.Fatalf("different: %v", err)
	}
	src, _, by, c := storedSuiteRow(t, s, hash)
	if src != "caller" || by != "" || c {
		t.Fatalf("row = %s %q %v", src, by, c)
	}
	if st := rendStatuses(t, s, hash); st[1] != "verified" {
		t.Fatalf("renderings = %v", st)
	}
}

func TestReplaceVectorsModelRetires(t *testing.T) {
	s, hash := storeWithFunction(t)
	ctx := context.Background()
	if _, err := s.PutModelVectors(ctx, hash, namedSuite("m"), "qwen/p1"); err != nil {
		t.Fatal(err)
	}
	markVerifiedRaw(t, s, hash)
	if err := s.ReplaceVectors(ctx, hash, namedSuite("new")); err != nil {
		t.Fatalf("unconfirmed model suite: %v", err)
	}
	src, prop, _, c := storedSuiteRow(t, s, hash)
	if src != "caller" || prop != "" || c {
		t.Fatalf("row = %s %q %v", src, prop, c)
	}
	if st := rendStatuses(t, s, hash); st[1] != "retired" || st[2] != "retired" {
		t.Fatalf("renderings = %v", st)
	}

	// A confirmed model suite keeps the verified rule.
	s2, hash2 := storeWithFunction(t)
	if _, err := s2.PutModelVectors(ctx, hash2, namedSuite("m"), "qwen/p1"); err != nil {
		t.Fatal(err)
	}
	if _, err := s2.ConfirmVectors(ctx, hash2, digestOf(t, s2, hash2), "cli"); err != nil {
		t.Fatal(err)
	}
	markVerifiedRaw(t, s2, hash2)
	if err := s2.ReplaceVectors(ctx, hash2, namedSuite("new")); !errors.Is(err, ErrVerifiedExists) {
		t.Fatalf("confirmed model suite: %v", err)
	}
	if st := rendStatuses(t, s2, hash2); st[1] != "verified" {
		t.Fatalf("renderings = %v", st)
	}
}

// TestSupersedeVsVerifiedInsertSerialized races a verified insert that used
// the model suite against a caller supersede. Either the supersede commits
// first and the insert fails with ErrSuiteChanged, or the insert commits and
// the supersede then retires it. A verified row under the new suite never
// survives.
func TestSupersedeVsVerifiedInsertSerialized(t *testing.T) {
	s, _ := newTestStore(t)
	ctx := context.Background()
	model := namedSuite("model")
	for round := 0; round < 12; round++ {
		c := loadFixture(t, "retry_a.json")
		c.Verb, c.Object = "race", fmt.Sprintf("round%d.thing", round)
		k, _, err := s.Put(ctx, c)
		if err != nil {
			t.Fatal(err)
		}
		hash := k.Hash
		if _, err := s.PutModelVectors(ctx, hash, model, "qwen/p1"); err != nil {
			t.Fatal(err)
		}
		start := make(chan struct{})
		var wg sync.WaitGroup
		var supErr, insErr error
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			supErr = s.PutVectors(ctx, hash, namedSuite("caller"))
		}()
		go func() {
			defer wg.Done()
			<-start
			r := validRendering()
			r.IntentHash, r.SuiteJSON = hash, suiteJSON(model)
			_, insErr = s.PutRendering(ctx, r)
		}()
		close(start)
		wg.Wait()
		if supErr != nil {
			t.Fatalf("round %d: supersede: %v", round, supErr)
		}
		if insErr != nil && !errors.Is(insErr, ErrSuiteChanged) {
			t.Fatalf("round %d: insert: %v", round, insErr)
		}
		has, err := s.HasVerified(ctx, hash)
		if err != nil || has {
			t.Fatalf("round %d: verified row survived the supersede: has=%v err=%v", round, has, err)
		}
		got, _ := s.Vectors(ctx, hash)
		if got[0].Name != "caller" {
			t.Fatalf("round %d: suite = %v", round, got)
		}
	}
}

func TestSuiteDigestStable(t *testing.T) {
	s, _ := newTestStore(t)
	ctx := context.Background()
	mk := func(obj string) string {
		c := loadFixture(t, "retry_a.json")
		c.Verb, c.Object = "dig", obj
		k, _, err := s.Put(ctx, c)
		if err != nil {
			t.Fatal(err)
		}
		return k.Hash
	}
	h1, h2 := mk("one.thing"), mk("two.thing")
	a := testSuite(t, `[{"name":"b","category":"happy","input":[{"x":1,"y":2}],"expect":{"output":[3]}}]`)
	b := testSuite(t, `[{"expect":{"output":[3]},"input":[{ "y":2, "x":1 }],"category":"happy","name":"b"}]`)
	if _, err := s.PutModelVectors(ctx, h1, a, "p"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.PutModelVectors(ctx, h2, b, "p"); err != nil {
		t.Fatal(err)
	}
	d1, d1b, d2 := digestOf(t, s, h1), digestOf(t, s, h1), digestOf(t, s, h2)
	if d1 != d1b || d1 != d2 || len(d1) != 64 {
		t.Fatalf("digests: %s %s %s", d1, d1b, d2)
	}
	stored, err := s.Vectors(ctx, h1)
	if err != nil {
		t.Fatal(err)
	}
	d3, err := SuiteDigest(stored)
	if err != nil || d3 != d1 {
		t.Fatalf("SuiteDigest = %s, %v", d3, err)
	}
}

func TestReplaceVectorsIdenticalConfirmsModel(t *testing.T) {
	s, hash := storeWithFunction(t)
	ctx := context.Background()
	if _, err := s.PutModelVectors(ctx, hash, namedSuite("m"), "qwen/p1"); err != nil {
		t.Fatal(err)
	}
	markVerifiedRaw(t, s, hash)
	if err := s.ReplaceVectors(ctx, hash, namedSuite("m")); err != nil {
		t.Fatal(err)
	}
	src, prop, by, c := storedSuiteRow(t, s, hash)
	if src != "model" || prop != "qwen/p1" || by != "resubmit" || !c {
		t.Fatalf("row = %s %q %q %v", src, prop, by, c)
	}
	if st := rendStatuses(t, s, hash); st[1] != "verified" || st[2] != "candidate" {
		t.Fatalf("renderings must be untouched: %v", st)
	}
	if _, err := s.VerifiedBody(ctx, hash, "go"); err != nil {
		t.Fatalf("body must be served after the confirm: %v", err)
	}
}

// blocksWhileLocked reports whether fn is still running after the function
// row has been held for update by another transaction for a short while, and
// that it finishes once the lock is released.
func blocksWhileLocked(t *testing.T, s *Store, hash string, fn func() error) {
	t.Helper()
	ctx := context.Background()
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := lockFunction(ctx, tx, hash); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- fn() }()
	select {
	case err := <-done:
		t.Fatalf("write did not wait for the function row lock (err=%v)", err)
	case <-time.After(500 * time.Millisecond):
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("write did not finish after the lock was released")
	}
}

func TestPutModelVectorsLocksFunctionRow(t *testing.T) {
	s, hash := storeWithFunction(t)
	blocksWhileLocked(t, s, hash, func() error {
		_, err := s.PutModelVectors(context.Background(), hash, namedSuite("m"), "p")
		return err
	})
}

func TestPutCandidateRenderingLocksFunctionRow(t *testing.T) {
	s, hash := storeWithFunction(t)
	blocksWhileLocked(t, s, hash, func() error {
		r := validRendering()
		r.IntentHash, r.Status, r.VerifiedAt = hash, "candidate", nil
		_, err := s.PutRendering(context.Background(), r)
		return err
	})
}

// TestPutVectorsVsPutModelVectorsRace has a caller and a proposer write the
// first suite at once. Neither may fail, and the caller's suite must be the
// one stored in the end, whichever order they ran in.
func TestPutVectorsVsPutModelVectorsRace(t *testing.T) {
	s, _ := newTestStore(t)
	ctx := context.Background()
	for round := 0; round < 12; round++ {
		c := loadFixture(t, "retry_a.json")
		c.Verb, c.Object = "race", fmt.Sprintf("first%d.thing", round)
		k, _, err := s.Put(ctx, c)
		if err != nil {
			t.Fatal(err)
		}
		start := make(chan struct{})
		var wg sync.WaitGroup
		var putErr, modelErr error
		wg.Add(2)
		go func() { defer wg.Done(); <-start; putErr = s.PutVectors(ctx, k.Hash, namedSuite("caller")) }()
		go func() {
			defer wg.Done()
			<-start
			_, modelErr = s.PutModelVectors(ctx, k.Hash, namedSuite("model"), "p")
		}()
		close(start)
		wg.Wait()
		if putErr != nil || modelErr != nil {
			t.Fatalf("round %d: put=%v model=%v", round, putErr, modelErr)
		}
		if src, _, _, _ := storedSuiteRow(t, s, k.Hash); src != "caller" {
			t.Fatalf("round %d: source = %s", round, src)
		}
	}
}
