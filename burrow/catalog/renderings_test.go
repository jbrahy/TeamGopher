package catalog

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/TeamGopher/burrow/vector"
)

var (
	hashA = strings.Repeat("a", 64)
	hashB = strings.Repeat("b", 64)
)

func validRendering() Rendering {
	now := time.Now()
	return Rendering{
		IntentHash:   hashA,
		Lang:         "go",
		Body:         "package x",
		BehaviorHash: hashB,
		Status:       "verified",
		VerifiedAt:   &now,
	}
}

func TestPutRenderingValidation(t *testing.T) {
	cases := []struct {
		name string
		mod  func(*Rendering)
		want string
	}{
		{"bad status", func(r *Rendering) { r.Status = "done" }, "status"},
		{"empty lang", func(r *Rendering) { r.Lang = "" }, "lang"},
		{"uppercase lang", func(r *Rendering) { r.Lang = "Go" }, "lang"},
		{"lang with space", func(r *Rendering) { r.Lang = "go lang" }, "lang"},
		{"short behavior hash", func(r *Rendering) { r.BehaviorHash = "abc" }, "behavior_hash"},
		{"uppercase behavior hash", func(r *Rendering) { r.BehaviorHash = strings.Repeat("A", 64) }, "behavior_hash"},
		{"short intent hash", func(r *Rendering) { r.IntentHash = "abc" }, "intent_hash"},
		{"empty body", func(r *Rendering) { r.Body = "" }, "body"},
		{"huge body", func(r *Rendering) { r.Body = strings.Repeat("x", 1<<20) }, "body"},
		{"verified without verified_at", func(r *Rendering) { r.VerifiedAt = nil }, "verified rendering needs verified_at"},
		{"verified with zero verified_at", func(r *Rendering) { r.VerifiedAt = &time.Time{} }, "verified rendering needs verified_at"},
		{"candidate with verified_at", func(r *Rendering) { r.Status = "candidate" }, "verified_at"},
	}
	s := NewStore(nil)
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := validRendering()
			c.mod(&r)
			_, err := s.PutRendering(context.Background(), r)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("err = %v, want containing %q", err, c.want)
			}
		})
	}
}

func TestValidateRenderingAcceptsValid(t *testing.T) {
	r := validRendering()
	if err := validateRendering(r); err != nil {
		t.Fatal(err)
	}
	r.Lang = "sql/mysql"
	r.Status = "candidate"
	r.VerifiedAt = nil
	if err := validateRendering(r); err != nil {
		t.Fatal(err)
	}
}

func testSuite(t *testing.T, src string) vector.Suite {
	t.Helper()
	s, err := vector.Load(strings.NewReader(src))
	if err != nil {
		t.Fatal(err)
	}
	return s
}

const suiteSrc = `[
 {"name":"b","category":"happy","input":[{"x":1,"y":2}],"expect":{"output":[3]}},
 {"name":"a","category":"edge","input":[{"x":0,"y":0}],"expect":{"output":[0]}}
]`

// storeWithFunction returns a migrated store holding one function and its hash.
func storeWithFunction(t *testing.T) (*Store, string) {
	t.Helper()
	s, _ := newTestStore(t)
	key, _, err := s.Put(context.Background(), loadFixture(t, "retry_a.json"))
	if err != nil {
		t.Fatal(err)
	}
	return s, key.Hash
}

func TestMigration0002AppliesOnTop(t *testing.T) {
	pool := newTestPool(t)
	ctx := context.Background()
	n, err := migrate(ctx, pool)
	if err != nil {
		t.Fatal(err)
	}
	if n < 2 {
		t.Fatalf("applied %d, want at least 2", n)
	}
	for _, tbl := range []string{"test_vectors", "renderings"} {
		var got int
		err := pool.QueryRow(ctx,
			`select count(*) from pg_tables where schemaname = current_schema() and tablename = $1`, tbl).Scan(&got)
		if err != nil || got != 1 {
			t.Fatalf("table %s: count=%d err=%v", tbl, got, err)
		}
	}
	n, err = migrate(ctx, pool)
	if err != nil || n != 0 {
		t.Fatalf("second migrate: n=%d err=%v", n, err)
	}
}

func TestVectorsRoundTripAndWriteOnce(t *testing.T) {
	s, hash := storeWithFunction(t)
	ctx := context.Background()

	if _, err := s.Vectors(ctx, hash); !errors.Is(err, ErrNotFound) {
		t.Fatalf("vectors before put: err = %v, want ErrNotFound", err)
	}
	want := testSuite(t, suiteSrc)
	if err := s.PutVectors(ctx, hash, want); err != nil {
		t.Fatal(err)
	}
	got, err := s.Vectors(ctx, hash)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].Name != "b" || got[1].Name != "a" {
		t.Fatalf("order not preserved: %+v", got)
	}

	reformatted := testSuite(t, `[{"expect":{"output":[3]},"input":[{"y":2,"x":1}],"category":"happy","name":"b"},
	{"name":"a","category":"edge","input":[ {"y":0, "x":0} ],"expect":{"output":[0]}}]`)
	if err := s.PutVectors(ctx, hash, reformatted); err != nil {
		t.Fatalf("identical reformatted put: %v", err)
	}

	different := testSuite(t, `[{"name":"c","category":"happy","input":[{"x":1,"y":1}],"expect":{"output":[2]}}]`)
	if err := s.PutVectors(ctx, hash, different); !errors.Is(err, ErrVectorsExist) {
		t.Fatalf("different put: err = %v, want ErrVectorsExist", err)
	}
	got, err = s.Vectors(ctx, hash)
	if err != nil || len(got) != 2 {
		t.Fatalf("stored suite changed: %+v err=%v", got, err)
	}
	a, _ := json.Marshal(want)
	b, _ := json.Marshal(got)
	var av, bv any
	_ = json.Unmarshal(a, &av)
	_ = json.Unmarshal(b, &bv)
	aa, _ := json.Marshal(av)
	bb, _ := json.Marshal(bv)
	if string(aa) != string(bb) {
		t.Fatalf("round trip differs:\n%s\n%s", aa, bb)
	}
}

func TestPutVectorsUnknownFunction(t *testing.T) {
	s, _ := newTestStore(t)
	err := s.PutVectors(context.Background(), hashA, testSuite(t, suiteSrc))
	if err == nil || !strings.Contains(err.Error(), "unknown function") {
		t.Fatalf("err = %v, want unknown function", err)
	}
}

func TestPutRenderingUnknownFunction(t *testing.T) {
	s, _ := newTestStore(t)
	r := validRendering()
	_, err := s.PutRendering(context.Background(), r)
	if err == nil || !strings.Contains(err.Error(), "unknown function") {
		t.Fatalf("err = %v, want unknown function", err)
	}
}

func TestRenderingVersionsIncrement(t *testing.T) {
	s, hash := storeWithFunction(t)
	ctx := context.Background()
	r := validRendering()
	r.IntentHash = hash
	r.Status = "candidate"
	r.VerifiedAt = nil
	for want := 1; want <= 3; want++ {
		got, err := s.PutRendering(ctx, r)
		if err != nil || got != want {
			t.Fatalf("version = %d err=%v, want %d", got, err, want)
		}
	}
	r.Lang = "python"
	got, err := s.PutRendering(ctx, r)
	if err != nil || got != 1 {
		t.Fatalf("other lang version = %d err=%v, want 1", got, err)
	}
}

func TestRenderingVersionsConcurrent(t *testing.T) {
	s, hash := storeWithFunction(t)
	ctx := context.Background()
	r := validRendering()
	r.IntentHash = hash
	r.Status = "candidate"
	r.VerifiedAt = nil

	const n = 8
	versions := make([]int, n)
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			versions[i], errs[i] = s.PutRendering(ctx, r)
		}()
	}
	wg.Wait()
	seen := map[int]bool{}
	for i := 0; i < n; i++ {
		if errs[i] != nil {
			t.Fatalf("goroutine %d: %v", i, errs[i])
		}
		seen[versions[i]] = true
	}
	for v := 1; v <= n; v++ {
		if !seen[v] {
			t.Fatalf("version %d missing from %v", v, versions)
		}
	}
	if len(seen) != n {
		t.Fatalf("duplicate versions: %v", versions)
	}
}

func TestVerifiedBody(t *testing.T) {
	s, hash := storeWithFunction(t)
	ctx := context.Background()

	if _, err := s.VerifiedBody(ctx, hash, "go"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("empty: err = %v, want ErrNotFound", err)
	}

	v1 := validRendering()
	v1.IntentHash = hash
	v1.Body = "verified body"
	if _, err := s.PutRendering(ctx, v1); err != nil {
		t.Fatal(err)
	}
	v2 := validRendering()
	v2.IntentHash = hash
	v2.Body = "candidate body"
	v2.Status = "candidate"
	v2.VerifiedAt = nil
	if _, err := s.PutRendering(ctx, v2); err != nil {
		t.Fatal(err)
	}
	got, err := s.VerifiedBody(ctx, hash, "go")
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte("verified body"))
	if got.Version != 1 || got.Body != "verified body" || got.Status != "verified" ||
		got.ContentHash != hex.EncodeToString(sum[:]) || got.VerifiedAt == nil {
		t.Fatalf("got %+v", got)
	}

	v3 := v1
	v3.Body = "newer verified"
	if _, err := s.PutRendering(ctx, v3); err != nil {
		t.Fatal(err)
	}
	got, err = s.VerifiedBody(ctx, hash, "go")
	if err != nil || got.Version != 3 {
		t.Fatalf("highest verified: %+v err=%v", got, err)
	}
}

func TestVerifiedBodyIgnoresCandidateAndRetired(t *testing.T) {
	s, hash := storeWithFunction(t)
	ctx := context.Background()
	for _, st := range []string{"candidate", "retired"} {
		r := validRendering()
		r.IntentHash = hash
		r.Status = st
		r.VerifiedAt = nil
		if _, err := s.PutRendering(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.VerifiedBody(ctx, hash, "go"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("err = %v, want ErrNotFound", err)
	}
}

func TestCheckRejectsVerifiedWithoutVerifiedAt(t *testing.T) {
	s, hash := storeWithFunction(t)
	_, err := s.pool.Exec(context.Background(),
		`insert into renderings (intent_hash, lang, version, body, content_hash, behavior_hash, status)
		 values ($1, 'go', 1, 'x', $2, $2, 'verified')`, hash, hashB)
	if err == nil || !strings.Contains(err.Error(), "check") {
		t.Fatalf("err = %v, want check violation", err)
	}
}
