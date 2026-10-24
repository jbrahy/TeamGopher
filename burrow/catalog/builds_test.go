package catalog

import (
	"context"
	"errors"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// extraPool returns a second pool on the same throwaway schema as pool, so a
// test can close one set of connections without touching the other.
func extraPool(t *testing.T, pool *pgxpool.Pool) *pgxpool.Pool {
	t.Helper()
	ctx := context.Background()
	var schema string
	if err := pool.QueryRow(ctx, "select current_schema()").Scan(&schema); err != nil {
		t.Fatal(err)
	}
	cfg, err := pgxpool.ParseConfig(os.Getenv("BURROW_TEST_DSN"))
	if err != nil {
		t.Fatal("parse dsn failed")
	}
	cfg.ConnConfig.RuntimeParams["search_path"] = schema + ",public"
	p, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal("connect extra pool failed")
	}
	t.Cleanup(p.Close)
	return p
}

func TestMigration0005Applies(t *testing.T) {
	pool := newTestPool(t)
	ctx := context.Background()
	if n, err := migrate(ctx, pool); err != nil || n < 5 {
		t.Fatalf("migrate: n=%d err=%v", n, err)
	}
	for _, tbl := range []string{"builds", "build_attempts"} {
		var got int
		err := pool.QueryRow(ctx,
			`select count(*) from pg_tables where schemaname = current_schema() and tablename = $1`, tbl).Scan(&got)
		if err != nil || got != 1 {
			t.Fatalf("table %s: count=%d err=%v", tbl, got, err)
		}
	}
	var got int
	err := pool.QueryRow(ctx, `select count(*) from schema_migrations where version = '0005_builds.sql'`).Scan(&got)
	if err != nil || got != 1 {
		t.Fatalf("version recorded: %d %v", got, err)
	}
	if n, err := migrate(ctx, pool); err != nil || n != 0 {
		t.Fatalf("second migrate: n=%d err=%v", n, err)
	}
}

func intp(i int) *int { return &i }

func TestBuildLifecycle(t *testing.T) {
	s, hash := storeWithFunction(t)
	ctx := context.Background()
	id, err := s.CreateBuild(ctx, hash, "python", "cli", "qwen")
	if err != nil {
		t.Fatal(err)
	}
	if len(id) != 32 {
		t.Fatalf("id %q", id)
	}
	b, err := s.GetBuild(ctx, id)
	if err != nil || b.Status != "queued" || b.Attempts != 0 || b.StartedAt != nil || b.FinishedAt != nil {
		t.Fatalf("queued build: %+v %v", b, err)
	}
	if err := s.FinishBuild(ctx, id, "failed", nil, "x"); err != nil {
		t.Fatalf("queued finish: %v", err)
	}
	id, _ = s.CreateBuild(ctx, hash, "python", "cli", "qwen")
	if err := s.StartBuild(ctx, id, 1); err != nil {
		t.Fatal(err)
	}
	if err := s.StartBuild(ctx, id, 1); err == nil {
		t.Fatal("second start succeeded")
	}
	if err := s.PutBuildAttempt(ctx, id, BuildAttempt{Attempt: 1, Status: "compile_error", RenderingVersion: intp(1), Detail: "boom", Duration: 1500 * time.Millisecond}); err != nil {
		t.Fatal(err)
	}
	if err := s.PutBuildAttempt(ctx, id, BuildAttempt{Attempt: 2, Status: "verified", RenderingVersion: intp(2), Duration: time.Second}); err != nil {
		t.Fatal(err)
	}
	if err := s.FinishBuild(ctx, id, "verified", intp(2), ""); err != nil {
		t.Fatal(err)
	}
	if err := s.FinishBuild(ctx, id, "failed", nil, "late"); err == nil {
		t.Fatal("finishing a finished build succeeded")
	}
	b, err = s.GetBuild(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if b.Status != "verified" || b.Attempts != 2 || b.Version == nil || *b.Version != 2 ||
		b.ReferenceVersion == nil || *b.ReferenceVersion != 1 || b.StartedAt == nil || b.FinishedAt == nil ||
		b.IntentHash != hash || b.Lang != "python" || b.Origin != "cli" || b.Translator != "qwen" || b.CreatedAt.IsZero() {
		t.Fatalf("build: %+v", b)
	}
	if _, err := s.GetBuild(ctx, strings.Repeat("0", 32)); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown build: %v", err)
	}
	if _, err := s.GetBuild(ctx, "nope"); err == nil || errors.Is(err, ErrNotFound) {
		t.Fatalf("bad id: %v", err)
	}
}

func TestCreateBuildValidation(t *testing.T) {
	s, hash := storeWithFunction(t)
	ctx := context.Background()
	for name, f := range map[string]func() error{
		"hash":       func() error { _, err := s.CreateBuild(ctx, "zz", "python", "cli", "q"); return err },
		"lang":       func() error { _, err := s.CreateBuild(ctx, hash, "Py", "cli", "q"); return err },
		"origin":     func() error { _, err := s.CreateBuild(ctx, hash, "python", "ftp", "q"); return err },
		"translator": func() error { _, err := s.CreateBuild(ctx, hash, "python", "cli", ""); return err },
	} {
		if f() == nil {
			t.Errorf("%s accepted", name)
		}
	}
	if _, err := s.CreateBuild(ctx, hashA, "python", "cli", "q"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown function: %v", err)
	}
}

func TestFinishVerifiedNeedsVersion(t *testing.T) {
	s, hash := storeWithFunction(t)
	ctx := context.Background()
	id, _ := s.CreateBuild(ctx, hash, "python", "cli", "q")
	if err := s.StartBuild(ctx, id, 1); err != nil {
		t.Fatal(err)
	}
	if err := s.FinishBuild(ctx, id, "verified", nil, ""); err == nil {
		t.Fatal("verified without version accepted")
	}
	if err := s.FinishBuild(ctx, id, "running", nil, ""); err == nil {
		t.Fatal("finish to running accepted")
	}
	// the table CHECK holds even without the Go guard
	_, err := s.pool.Exec(ctx, `update builds set status = 'verified', finished_at = now() where id = $1`, id)
	if err == nil {
		t.Fatal("CHECK did not reject verified without version")
	}
	b, _ := s.GetBuild(ctx, id)
	if b.Status != "running" {
		t.Fatalf("status %s", b.Status)
	}
}

func TestAttemptOutOfRange(t *testing.T) {
	s, hash := storeWithFunction(t)
	ctx := context.Background()
	id, _ := s.CreateBuild(ctx, hash, "python", "cli", "q")
	for _, n := range []int{0, 5} {
		if err := s.PutBuildAttempt(ctx, id, BuildAttempt{Attempt: n, Status: "timeout"}); err == nil {
			t.Fatalf("attempt %d accepted", n)
		}
	}
	// the table CHECK holds even without the Go guard
	if _, err := s.pool.Exec(ctx,
		`insert into build_attempts (build_id, attempt, status, duration_ms) values ($1, 5, 'timeout', 0)`, id); err == nil {
		t.Fatal("CHECK did not reject attempt 5")
	}
	if err := s.PutBuildAttempt(ctx, id, BuildAttempt{Attempt: 1, Status: "bogus"}); err == nil {
		t.Fatal("bad status accepted")
	}
	if err := s.PutBuildAttempt(ctx, strings.Repeat("0", 32), BuildAttempt{Attempt: 1, Status: "timeout"}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown build: %v", err)
	}
}

func TestDetailCapped(t *testing.T) {
	s, hash := storeWithFunction(t)
	ctx := context.Background()
	id, _ := s.CreateBuild(ctx, hash, "python", "cli", "q")
	in := "\x00\x1b[31mfail\r\n\tok" + strings.Repeat("é", 2000) // 4000+ bytes
	if len(in) < 3000 {
		t.Fatal("fixture too small")
	}
	if err := s.PutBuildAttempt(ctx, id, BuildAttempt{Attempt: 1, Status: "compile_error", Detail: in}); err != nil {
		t.Fatal(err)
	}
	var got string
	if err := s.pool.QueryRow(ctx, `select detail from build_attempts where build_id = $1`, id).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if len(got) > 2048 || len(got) < 2040 {
		t.Fatalf("stored %d bytes", len(got))
	}
	for _, r := range got {
		if r != '\n' && r != '\t' && (r < 0x20 || r == 0x7f) {
			t.Fatalf("control character %q stored", r)
		}
	}
	if !strings.HasPrefix(got, "[31mfail\n\tok") {
		t.Fatalf("prefix %q", got[:20])
	}
}

func TestCleanDetail(t *testing.T) {
	if got := cleanDetail("a\x00b\x7fc\u0085d"); got != "abcd" {
		t.Fatalf("got %q", got)
	}
	if got := cleanDetail(strings.Repeat("a", 2047) + "é"); len(got) != 2047 {
		t.Fatalf("rune split: %d", len(got))
	}
	if got := cleanDetail("\xff\xfeok"); got != "ok" {
		t.Fatalf("invalid utf8: %q", got)
	}
}

func TestFailInterruptedOnlyOrigin(t *testing.T) {
	s, hash := storeWithFunction(t)
	ctx := context.Background()
	mk := func(origin string, start bool) string {
		id, err := s.CreateBuild(ctx, hash, "python", origin, "q")
		if err != nil {
			t.Fatal(err)
		}
		if start {
			if err := s.StartBuild(ctx, id, 1); err != nil {
				t.Fatal(err)
			}
		}
		return id
	}
	hq, hr, cq, cr := mk("http", false), mk("http", true), mk("cli", false), mk("cli", true)
	done := mk("http", true)
	if err := s.FinishBuild(ctx, done, "verified", intp(1), ""); err != nil {
		t.Fatal(err)
	}
	n, err := s.FailInterruptedBuilds(ctx, "http")
	if err != nil || n != 2 {
		t.Fatalf("n=%d err=%v", n, err)
	}
	for id, want := range map[string]string{hq: "failed", hr: "failed", cq: "queued", cr: "running", done: "verified"} {
		b, _ := s.GetBuild(ctx, id)
		if b.Status != want {
			t.Errorf("%s: %s, want %s", id, b.Status, want)
		}
		if want == "failed" && (b.ErrorClass != "interrupted" || b.FinishedAt == nil) {
			t.Errorf("%s: %+v", id, b)
		}
	}
	if _, err := s.FailInterruptedBuilds(ctx, "ftp"); err == nil {
		t.Fatal("bad origin accepted")
	}
}

// lockHash gives each test its own (hash, lang) pair: advisory locks are
// database wide, so tests in different schemas must not share a pair.
func lockHash(t *testing.T) string {
	t.Helper()
	return strings.Repeat("c", 32) + randHex(t, 32)
}

func randHex(t *testing.T, n int) string {
	t.Helper()
	id, err := newBuildID()
	if err != nil {
		t.Fatal(err)
	}
	return id[:n]
}

func TestLockBuildSerializes(t *testing.T) {
	s, _ := newTestStore(t)
	ctx := context.Background()
	h := lockHash(t)
	unlock, err := s.LockBuild(ctx, h, "python", 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	_, err = s.LockBuild(ctx, h, "python", 2*time.Second)
	if !errors.Is(err, ErrBuildLockTimeout) || !strings.Contains(err.Error(), "build lock wait timed out") {
		t.Fatalf("second lock: %v", err)
	}
	if d := time.Since(start); d < 1900*time.Millisecond || d > 6*time.Second {
		t.Fatalf("waited %s", d)
	}
	unlock()
	unlock() // idempotent
	u2, err := s.LockBuild(ctx, h, "python", 5*time.Second)
	if err != nil {
		t.Fatalf("after unlock: %v", err)
	}
	u2()
}

func TestLockBuildWaiterGetsLockOnUnlock(t *testing.T) {
	s, _ := newTestStore(t)
	ctx := context.Background()
	h := lockHash(t)
	unlock, err := s.LockBuild(ctx, h, "python", time.Second)
	if err != nil {
		t.Fatal(err)
	}
	got := make(chan error, 1)
	acquired := make(chan func(), 1)
	go func() {
		u, err := s.LockBuild(ctx, h, "python", 30*time.Second)
		got <- err
		acquired <- u
	}()
	select {
	case err := <-got:
		t.Fatalf("waiter returned while lock held: %v", err)
	case <-time.After(1500 * time.Millisecond):
	}
	unlock()
	if err := <-got; err != nil {
		t.Fatal(err)
	}
	(<-acquired)()
}

func TestLockBuildDifferentPairsDoNotBlock(t *testing.T) {
	s, _ := newTestStore(t)
	ctx := context.Background()
	h := lockHash(t)
	u1, err := s.LockBuild(ctx, h, "python", time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer u1()
	u2, err := s.LockBuild(ctx, h, "rust", 0)
	if err != nil {
		t.Fatalf("other lang: %v", err)
	}
	defer u2()
	u3, err := s.LockBuild(ctx, lockHash(t), "python", 0)
	if err != nil {
		t.Fatalf("other hash: %v", err)
	}
	defer u3()
}

func TestLockBuildCancelledWhileWaiting(t *testing.T) {
	s, pool := newTestStore(t)
	h := lockHash(t)
	unlock, err := s.LockBuild(context.Background(), h, "python", time.Second)
	if err != nil {
		t.Fatal(err)
	}
	polled := make(chan struct{}, 1)
	afterBuildLockPoll = func() {
		select {
		case polled <- struct{}{}:
		default:
		}
	}
	t.Cleanup(func() { afterBuildLockPoll = nil })
	ctx, cancel := context.WithCancel(context.Background())
	errc := make(chan error, 1)
	go func() { _, err := s.LockBuild(ctx, h, "python", time.Minute); errc <- err }()
	select {
	case <-polled: // the waiter has tried once and is now between polls
	case <-time.After(10 * time.Second):
		t.Fatal("waiter never polled")
	}
	cancel()
	select {
	case err = <-errc:
	case <-time.After(10 * time.Second):
		t.Fatal("waiter ignored cancellation")
	}
	if !errors.Is(err, context.Canceled) || errors.Is(err, ErrBuildLockTimeout) {
		t.Fatalf("err = %v", err)
	}
	unlock()
	waitIdle(t, pool)
}

func TestLockBuildPreCancelledKeepsConnection(t *testing.T) {
	s, pool := newTestStore(t)
	// warm one connection and remember its backend pid
	var pid int
	if err := pool.QueryRow(context.Background(), `select pg_backend_pid()`).Scan(&pid); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := s.LockBuild(ctx, lockHash(t), "python", time.Second); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
	if got := pool.Stat().TotalConns(); got < 1 {
		t.Fatalf("pool dropped its connection: %d", got)
	}
	var pid2 int
	if err := pool.QueryRow(context.Background(), `select pg_backend_pid()`).Scan(&pid2); err != nil || pid2 != pid {
		t.Fatalf("connection was replaced: %d -> %d (%v)", pid, pid2, err)
	}
}

// smallPool returns a pool of max connections on the same schema as pool.
func smallPool(t *testing.T, pool *pgxpool.Pool, max int32) *pgxpool.Pool {
	t.Helper()
	var schema string
	if err := pool.QueryRow(context.Background(), "select current_schema()").Scan(&schema); err != nil {
		t.Fatal(err)
	}
	cfg, err := pgxpool.ParseConfig(os.Getenv("BURROW_TEST_DSN"))
	if err != nil {
		t.Fatal("parse dsn failed")
	}
	cfg.ConnConfig.RuntimeParams["search_path"] = schema + ",public"
	cfg.MaxConns = max
	p, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatal("connect small pool failed")
	}
	t.Cleanup(p.Close)
	return p
}

// Waiters must not keep pooled connections between polls: with 6 waiters on a
// pool of 3 the holder must still get connections, and every waiter must get
// the lock in turn.
func TestLockBuildWaitersDoNotStarvePool(t *testing.T) {
	_, big := newTestStore(t)
	small := smallPool(t, big, 3)
	s := NewStore(small)
	ctx, cancelAll := context.WithCancel(context.Background())
	t.Cleanup(cancelAll) // runs before small.Close so a failed test cannot hang on it
	key, _, err := s.Put(ctx, loadFixture(t, "retry_a.json"))
	if err != nil {
		t.Fatal(err)
	}
	unlock, err := s.LockBuild(ctx, key.Hash, "python", time.Second)
	if err != nil {
		t.Fatal(err)
	}
	const waiters = 6
	var started, done sync.WaitGroup
	var mu sync.Mutex
	inside, maxInside, got := 0, 0, 0
	errs := make([]error, waiters)
	started.Add(waiters)
	for i := 0; i < waiters; i++ {
		done.Add(1)
		go func() {
			defer done.Done()
			started.Done()
			u, err := s.LockBuild(ctx, key.Hash, "python", 120*time.Second)
			if err != nil {
				errs[i] = err
				return
			}
			mu.Lock()
			inside++
			got++
			maxInside = max(maxInside, inside)
			mu.Unlock()
			// other waiters may be mid-poll, so only a bound holds; the
			// leak check is waitIdle at the end
			if held := small.Stat().AcquiredConns(); held < 1 || held > 3 {
				t.Errorf("waiter holding the lock sees %d acquired connections", held)
			}
			mu.Lock()
			inside--
			mu.Unlock()
			u()
		}()
	}
	started.Wait()
	// the holder keeps working through the pool while all waiters poll
	for i := 0; i < 3; i++ {
		qctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		r := validRendering()
		r.IntentHash, r.Lang, r.Status, r.VerifiedAt = key.Hash, "python", "candidate", nil
		_, err := s.PutRendering(qctx, r)
		cancel()
		if err != nil {
			t.Fatalf("holder starved on iteration %d: %v", i, err)
		}
		time.Sleep(buildLockPoll)
	}
	if held := small.Stat().AcquiredConns(); held > 3 {
		t.Fatalf("acquired %d", held)
	}
	unlock()
	done.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("waiter %d: %v", i, err)
		}
	}
	if got != waiters || maxInside != 1 {
		t.Fatalf("got=%d maxInside=%d", got, maxInside)
	}
	waitIdle(t, small)
}

// waitIdle fails unless every pooled connection is back in the pool.
func waitIdle(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for pool.Stat().AcquiredConns() != 0 {
		if time.Now().After(deadline) {
			t.Fatalf("%d connections still acquired", pool.Stat().AcquiredConns())
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestLockBuildUnlockAfterCancelledContext(t *testing.T) {
	s, pool := newTestStore(t)
	h := lockHash(t)
	ctx, cancel := context.WithCancel(context.Background())
	unlock, err := s.LockBuild(ctx, h, "python", time.Second)
	if err != nil {
		t.Fatal(err)
	}
	cancel()
	unlock()
	waitIdle(t, pool)
	u, err := s.LockBuild(context.Background(), h, "python", 0)
	if err != nil {
		t.Fatalf("lock still held after unlock with cancelled ctx: %v", err)
	}
	u()
}

func TestLockBuildUnlockOnPanic(t *testing.T) {
	s, pool := newTestStore(t)
	h := lockHash(t)
	func() {
		defer func() { _ = recover() }()
		unlock, err := s.LockBuild(context.Background(), h, "python", time.Second)
		if err != nil {
			t.Fatal(err)
		}
		defer unlock()
		panic("boom")
	}()
	waitIdle(t, pool)
	u, err := s.LockBuild(context.Background(), h, "python", 0)
	if err != nil {
		t.Fatalf("lock leaked by panic: %v", err)
	}
	u()
}

func TestLockBuildBadInput(t *testing.T) {
	s, _ := newTestStore(t)
	if _, err := s.LockBuild(context.Background(), "zz", "python", 0); err == nil {
		t.Fatal("bad hash accepted")
	}
	if _, err := s.LockBuild(context.Background(), lockHash(t), "Py", 0); err == nil {
		t.Fatal("bad lang accepted")
	}
}

func TestLockBuildDoesNotBlockPutRendering(t *testing.T) {
	s, _ := newTestStore(t)
	ctx := context.Background()
	key, _, err := s.Put(ctx, loadFixture(t, "retry_a.json"))
	if err != nil {
		t.Fatal(err)
	}
	unlock, err := s.LockBuild(ctx, key.Hash, "python", time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	r := validRendering()
	r.IntentHash, r.Lang, r.Status, r.VerifiedAt = key.Hash, "python", "candidate", nil
	done := make(chan error, 1)
	go func() { _, err := s.PutRendering(ctx, r); done <- err }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("PutRendering blocked by the build lock")
	}
}

// The two lock forms live in disjoint key spaces: a one-bigint key whose
// halves equal the build lock's two ints is a different lock.
func TestBuildLockKeySpaceDisjointFromBigint(t *testing.T) {
	s, pool := newTestStore(t)
	ctx := context.Background()
	h := lockHash(t)
	unlock, err := s.LockBuild(ctx, h, "python", time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	conn, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	try := func(q string, args ...any) bool {
		var got bool
		if err := conn.QueryRow(ctx, q, args...).Scan(&got); err != nil {
			t.Fatal(err)
		}
		return got
	}
	// positive control: the same two-int key is held by the lock's session
	if try(`select pg_try_advisory_lock($1, hashtext($2))`, buildLockClass, "build/"+h+"/python") {
		t.Fatal("same-space key was granted to a second session")
	}
	twin := `(4242::bigint << 32) | (hashtext($1)::bigint & 4294967295)`
	if !try(`select pg_try_advisory_lock(`+twin+`)`, "build/"+h+"/python") {
		t.Fatal("bigint twin blocked by the two-int lock")
	}
	if !try(`select pg_advisory_unlock(`+twin+`)`, "build/"+h+"/python") {
		t.Fatal("unlock of bigint twin failed")
	}
	if !try(`select pg_try_advisory_lock(hashtextextended($1, 0))`, h+"/python") {
		t.Fatal("rendering key blocked by the build lock")
	}
	if !try(`select pg_advisory_unlock(hashtextextended($1, 0))`, h+"/python") {
		t.Fatal("unlock of rendering key failed")
	}
}

// A holder whose session dies (a crash, a dropped connection) loses the lock;
// its later unlock must not hang or panic, and its pool still closes.
func TestLockBuildReleasedOnClose(t *testing.T) {
	s, pool := newTestStore(t)
	holder := extraPool(t, pool)
	hs := NewStore(holder)
	h := lockHash(t)
	unlock, err := hs.LockBuild(context.Background(), h, "python", time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.LockBuild(context.Background(), h, "python", 0); !errors.Is(err, ErrBuildLockTimeout) {
		t.Fatalf("held lock not visible: %v", err)
	}
	var pid int
	err = pool.QueryRow(context.Background(),
		`select pid from pg_locks where locktype = 'advisory' and classid = $1
		   and objid = hashtext($2)::oid and objsubid = 2
		   and database = (select oid from pg_database where datname = current_database()) and granted`, buildLockClass, "build/"+h+"/python").Scan(&pid)
	if err != nil {
		t.Fatalf("find holder session: %v", err)
	}
	if _, err := pool.Exec(context.Background(), `select pg_terminate_backend($1)`, pid); err != nil {
		t.Fatal(err)
	}
	u, err := s.LockBuild(context.Background(), h, "python", 10*time.Second)
	if err != nil {
		t.Fatalf("lock survived its session: %v", err)
	}
	u()
	unlock()
	holder.Close()
}

func TestLockBuildConcurrentSerialization(t *testing.T) {
	s, _ := newTestStore(t)
	ctx := context.Background()
	h := lockHash(t)
	const n = 3
	var mu sync.Mutex
	inside, maxInside := 0, 0
	var wg sync.WaitGroup
	errs := make([]error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			u, err := s.LockBuild(ctx, h, "python", 60*time.Second)
			if err != nil {
				errs[i] = err
				return
			}
			mu.Lock()
			inside++
			maxInside = max(maxInside, inside)
			mu.Unlock()
			time.Sleep(300 * time.Millisecond)
			mu.Lock()
			inside--
			mu.Unlock()
			u()
		}()
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if maxInside != 1 {
		t.Fatalf("%d builders held the lock at once", maxInside)
	}
}

func TestErrorClassValidation(t *testing.T) {
	s, hash := storeWithFunction(t)
	ctx := context.Background()
	bad := []string{"Timeout", "two words", "actual: want 3 got 4", strings.Repeat("a", 41), "1abc", "a-b", "a\n"}
	for _, ec := range bad {
		id, _ := s.CreateBuild(ctx, hash, "python", "cli", "q")
		if err := s.FinishBuild(ctx, id, "failed", nil, ec); err == nil {
			t.Errorf("error class %q accepted", ec)
		}
		if b, _ := s.GetBuild(ctx, id); b.Status != "queued" {
			t.Errorf("%q changed the build to %s", ec, b.Status)
		}
	}
	// the table CHECK holds even without the Go guard
	id, _ := s.CreateBuild(ctx, hash, "python", "cli", "q")
	if _, err := s.pool.Exec(ctx,
		`update builds set status = 'failed', finished_at = now(), error_class = 'Bad Text' where id = $1`, id); err == nil {
		t.Fatal("CHECK did not reject a free-text error class")
	}
	for _, ec := range []string{"", "timeout", "behavior_mismatch", strings.Repeat("a", 40), "interrupted"} {
		id, _ := s.CreateBuild(ctx, hash, "python", "cli", "q")
		if err := s.FinishBuild(ctx, id, "failed", nil, ec); err != nil {
			t.Errorf("error class %q rejected: %v", ec, err)
			continue
		}
		b, _ := s.GetBuild(ctx, id)
		if b.ErrorClass != ec {
			t.Errorf("stored %q, want %q", b.ErrorClass, ec)
		}
		var isNull bool
		s.pool.QueryRow(ctx, `select error_class is null from builds where id = $1`, id).Scan(&isNull)
		if isNull != (ec == "") {
			t.Errorf("%q: null=%v", ec, isNull)
		}
	}
}

func TestFinishRejectsInconsistentArguments(t *testing.T) {
	s, hash := storeWithFunction(t)
	ctx := context.Background()
	id, _ := s.CreateBuild(ctx, hash, "python", "cli", "q")
	if err := s.FinishBuild(ctx, id, "failed", intp(1), "timeout"); err == nil || !strings.Contains(err.Error(), "version") {
		t.Fatalf("failed with version: %v", err)
	}
	if err := s.FinishBuild(ctx, id, "verified", intp(1), "timeout"); err == nil || !strings.Contains(err.Error(), "error class") {
		t.Fatalf("verified with error class: %v", err)
	}
	if b, _ := s.GetBuild(ctx, id); b.Status != "queued" {
		t.Fatalf("status %s", b.Status)
	}
}

func TestBuildAttemptsList(t *testing.T) {
	s, hash := storeWithFunction(t)
	ctx := context.Background()
	id, _ := s.CreateBuild(ctx, hash, "python", "cli", "qwen")
	if got, err := s.BuildAttempts(ctx, id); err != nil || len(got) != 0 {
		t.Fatalf("no attempts: %v %v", got, err)
	}
	if err := s.PutBuildAttempt(ctx, id, BuildAttempt{Attempt: 2, Status: "verified", RenderingVersion: intp(2), Duration: time.Second}); err != nil {
		t.Fatal(err)
	}
	if err := s.PutBuildAttempt(ctx, id, BuildAttempt{Attempt: 1, Status: "compile_error", Detail: "boom", Duration: 1500 * time.Millisecond}); err != nil {
		t.Fatal(err)
	}
	got, err := s.BuildAttempts(ctx, id)
	if err != nil || len(got) != 2 || got[0].Attempt != 1 || got[0].Status != "compile_error" || got[0].Detail != "boom" ||
		got[0].Duration != 1500*time.Millisecond || got[1].Attempt != 2 || got[1].RenderingVersion == nil || *got[1].RenderingVersion != 2 {
		t.Fatalf("attempts: %+v %v", got, err)
	}
	if _, err := s.BuildAttempts(ctx, "nope"); err == nil {
		t.Fatal("bad id accepted")
	}
}
