package catalog

import (
	"context"
	"errors"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"unicode/utf8"

	"github.com/TeamGopher/burrow/contract"
)

type reasonFake struct {
	calls  atomic.Int32
	match  bool
	reason string
	err    error
	gate   chan struct{}
}

func (f *reasonFake) Verify(ctx context.Context, w, c contract.Contract) (bool, error) {
	ok, _, err := f.VerifyWithReason(ctx, w, c)
	return ok, err
}

func (f *reasonFake) VerifyWithReason(ctx context.Context, _, _ contract.Contract) (bool, string, error) {
	f.calls.Add(1)
	if f.gate != nil {
		<-f.gate
	}
	return f.match, f.reason, f.err
}

type plainFake struct{ calls int }

func (f *plainFake) Verify(context.Context, contract.Contract, contract.Contract) (bool, error) {
	f.calls++
	return true, nil
}

func verdictSetup(t *testing.T) (*Store, contract.Contract, contract.Contract) {
	t.Helper()
	s, _ := newTestStore(t)
	cand := loadFixture(t, "retry_a.json")
	if _, _, err := s.Put(context.Background(), cand); err != nil {
		t.Fatal(err)
	}
	want := loadFixture(t, "retry_a.json")
	want.Verb, want.Object = "wanted", "missing.thing"
	return s, want, cand
}

func rowCount(t *testing.T, s *Store) int {
	t.Helper()
	var n int
	if err := s.pool.QueryRow(context.Background(), `select count(*) from verifier_verdicts`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestMigration0004(t *testing.T) {
	pool := newTestPool(t)
	ctx := context.Background()
	if err := Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := pool.QueryRow(ctx, `select count(*) from schema_migrations where version = '0004_verifier_verdicts.sql'`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("0004 recorded %d, %v", n, err)
	}
	if err := pool.QueryRow(ctx, `select count(*) from verifier_verdicts`).Scan(&n); err != nil {
		t.Fatal(err)
	}
}

func TestCachedMissThenHit(t *testing.T) {
	s, want, cand := verdictSetup(t)
	f := &reasonFake{match: true, reason: "same operation"}
	cv := &CachedVerifier{Store: s, Inner: f, Name: "m/p2"}
	for i := 0; i < 2; i++ {
		ok, err := cv.Verify(context.Background(), want, cand)
		if err != nil || !ok {
			t.Fatalf("call %d: %v %v", i, ok, err)
		}
	}
	if n := f.calls.Load(); n != 1 {
		t.Fatalf("inner calls %d, want 1", n)
	}
	var reason string
	if err := s.pool.QueryRow(context.Background(), `select reason from verifier_verdicts`).Scan(&reason); err != nil || reason != "same operation" {
		t.Fatalf("reason %q, %v", reason, err)
	}
}

func TestCachedFalseIsCached(t *testing.T) {
	s, want, cand := verdictSetup(t)
	f := &reasonFake{match: false, reason: "different"}
	cv := &CachedVerifier{Store: s, Inner: f, Name: "m/p2"}
	for i := 0; i < 2; i++ {
		ok, err := cv.Verify(context.Background(), want, cand)
		if err != nil || ok {
			t.Fatalf("call %d: %v %v", i, ok, err)
		}
	}
	if f.calls.Load() != 1 {
		t.Fatalf("inner calls %d", f.calls.Load())
	}
}

func TestCachedErrorNotStored(t *testing.T) {
	s, want, cand := verdictSetup(t)
	boom := errors.New("boom")
	f := &reasonFake{err: boom}
	cv := &CachedVerifier{Store: s, Inner: f, Name: "m/p2"}
	for i := 0; i < 2; i++ {
		if _, err := cv.Verify(context.Background(), want, cand); !errors.Is(err, boom) {
			t.Fatalf("err %v", err)
		}
	}
	if f.calls.Load() != 2 || rowCount(t, s) != 0 {
		t.Fatalf("calls %d rows %d", f.calls.Load(), rowCount(t, s))
	}
}

func TestCachedNameIsSeparateEntry(t *testing.T) {
	s, want, cand := verdictSetup(t)
	f := &reasonFake{match: true}
	for _, name := range []string{"m/p2", "m/p3"} {
		cv := &CachedVerifier{Store: s, Inner: f, Name: name}
		if _, err := cv.Verify(context.Background(), want, cand); err != nil {
			t.Fatal(err)
		}
	}
	if f.calls.Load() != 2 || rowCount(t, s) != 2 {
		t.Fatalf("calls %d rows %d", f.calls.Load(), rowCount(t, s))
	}
}

func TestCachedReasonTruncatedOnRuneBoundary(t *testing.T) {
	s, want, cand := verdictSetup(t)
	long := strings.Repeat("a", 199) + strings.Repeat("é", 5) + "\x00\x07"
	cv := &CachedVerifier{Store: s, Inner: &reasonFake{match: true, reason: long}, Name: "m/p2"}
	if _, err := cv.Verify(context.Background(), want, cand); err != nil {
		t.Fatal(err)
	}
	var reason string
	if err := s.pool.QueryRow(context.Background(), `select reason from verifier_verdicts`).Scan(&reason); err != nil {
		t.Fatal(err)
	}
	if len(reason) != 199 || !utf8.ValidString(reason) {
		t.Fatalf("reason len %d valid %v", len(reason), utf8.ValidString(reason))
	}
}

func TestCachedPlainInnerStoresEmptyReason(t *testing.T) {
	s, want, cand := verdictSetup(t)
	f := &plainFake{}
	cv := &CachedVerifier{Store: s, Inner: f, Name: "m/p2"}
	for i := 0; i < 2; i++ {
		if _, err := cv.Verify(context.Background(), want, cand); err != nil {
			t.Fatal(err)
		}
	}
	var reason string
	if err := s.pool.QueryRow(context.Background(), `select reason from verifier_verdicts`).Scan(&reason); err != nil || reason != "" || f.calls != 1 {
		t.Fatalf("reason %q err %v calls %d", reason, err, f.calls)
	}
}

func TestCachedPrecheckNotCached(t *testing.T) {
	s, want, cand := verdictSetup(t)
	f := &reasonFake{match: false, reason: "precheck: effects differ"}
	cv := &CachedVerifier{Store: s, Inner: f, Name: "m/p2"}
	for i := 0; i < 2; i++ {
		ok, err := cv.Verify(context.Background(), want, cand)
		if err != nil || ok {
			t.Fatalf("%v %v", ok, err)
		}
	}
	if f.calls.Load() != 2 || rowCount(t, s) != 0 {
		t.Fatalf("calls %d rows %d", f.calls.Load(), rowCount(t, s))
	}
}

func TestCachedBadName(t *testing.T) {
	s, want, cand := verdictSetup(t)
	f := &reasonFake{}
	for _, name := range []string{"", "Upper", "-x", "a b", strings.Repeat("a", 129)} {
		cv := &CachedVerifier{Store: s, Inner: f, Name: name}
		if _, err := cv.Verify(context.Background(), want, cand); err == nil {
			t.Errorf("name %q accepted", name)
		}
	}
	if f.calls.Load() != 0 {
		t.Fatal("inner called")
	}
}

func TestCachedCandidateNotStoredStillAnswers(t *testing.T) {
	s, want, _ := verdictSetup(t)
	ghost := loadFixture(t, "retry_a.json")
	ghost.Verb, ghost.Object = "ghost", "no.where"
	f := &reasonFake{match: true}
	cv := &CachedVerifier{Store: s, Inner: f, Name: "m/p2"}
	ok, err := cv.Verify(context.Background(), want, ghost)
	if err != nil || !ok || rowCount(t, s) != 0 {
		t.Fatalf("%v %v rows %d", ok, err, rowCount(t, s))
	}
}

func TestCachedReadFailureFallsThrough(t *testing.T) {
	s, want, cand := verdictSetup(t)
	s.pool.Close()
	f := &reasonFake{match: true}
	cv := &CachedVerifier{Store: s, Inner: f, Name: "m/p2"}
	ok, err := cv.Verify(context.Background(), want, cand)
	if err != nil || !ok || f.calls.Load() != 1 {
		t.Fatalf("%v %v calls %d", ok, err, f.calls.Load())
	}
}

func TestCachedConcurrentMisses(t *testing.T) {
	s, want, cand := verdictSetup(t)
	f := &reasonFake{match: true, reason: "r", gate: make(chan struct{})}
	cv := &CachedVerifier{Store: s, Inner: f, Name: "m/p2"}
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := cv.Verify(context.Background(), want, cand)
			errs <- err
		}()
	}
	for f.calls.Load() < 2 {
		runtime.Gosched()
	}
	close(f.gate)
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if rowCount(t, s) != 1 {
		t.Fatalf("rows %d", rowCount(t, s))
	}
}

func TestVerdictsListAndClear(t *testing.T) {
	s, want, cand := verdictSetup(t)
	ctx := context.Background()
	f := &reasonFake{match: true, reason: "r"}
	for _, name := range []string{"m/p1", "m/p2"} {
		if _, err := (&CachedVerifier{Store: s, Inner: f, Name: name}).Verify(ctx, want, cand); err != nil {
			t.Fatal(err)
		}
	}
	all, err := s.Verdicts(ctx, "", 50)
	if err != nil || len(all) != 2 || all[0].Verifier != "m/p2" {
		t.Fatalf("%+v %v", all, err)
	}
	one, err := s.Verdicts(ctx, "m/p1", 50)
	if err != nil || len(one) != 1 {
		t.Fatalf("%+v %v", one, err)
	}
	n, err := s.ClearVerdicts(ctx, "m/p1")
	if err != nil || n != 1 {
		t.Fatalf("%d %v", n, err)
	}
	n, err = s.ClearVerdicts(ctx, "")
	if err != nil || n != 1 {
		t.Fatalf("%d %v", n, err)
	}
	if _, err := (&CachedVerifier{Store: s, Inner: f, Name: "m/p2"}).Verify(ctx, want, cand); err != nil {
		t.Fatal(err)
	}
	if f.calls.Load() != 3 {
		t.Fatalf("calls %d, want 3 (cleared entry re-verified)", f.calls.Load())
	}
}
