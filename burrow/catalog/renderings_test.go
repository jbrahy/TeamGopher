package catalog

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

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
		SuiteJSON:    suiteJSON(namedSuite("v")),
	}
}

func suiteJSON(v vector.Suite) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return b
}

// putR stores r; for a verified rendering it first makes sure a suite is
// stored (r's own when there is none) and uses the stored one, as a caller
// must have loaded it.
func putR(t *testing.T, s *Store, r Rendering) (int, error) {
	t.Helper()
	ctx := context.Background()
	if r.Status == "verified" {
		stored, err := s.Vectors(ctx, r.IntentHash)
		if errors.Is(err, ErrNotFound) {
			if err := json.Unmarshal(r.SuiteJSON, &stored); err != nil {
				t.Fatal(err)
			}
			if err := s.PutVectors(ctx, r.IntentHash, stored); err != nil {
				t.Fatal(err)
			}
		} else if err != nil {
			t.Fatal(err)
		}
		r.SuiteJSON = suiteJSON(stored)
	}
	return s.PutRendering(ctx, r)
}

func TestPutRenderingValidation(t *testing.T) {
	cases := []struct {
		name string
		mod  func(*Rendering)
		want string
	}{
		{"verified without suite", func(r *Rendering) { r.SuiteJSON = nil }, "verified rendering needs suite_json"},
		{"bad status", func(r *Rendering) { r.Status = "done" }, "must be candidate, verified or retired"},
		{"empty lang", func(r *Rendering) { r.Lang = "" }, "lang must not be empty"},
		{"uppercase lang", func(r *Rendering) { r.Lang = "Go" }, "must match"},
		{"lang with space", func(r *Rendering) { r.Lang = "go lang" }, "must match"},
		{"short behavior hash", func(r *Rendering) { r.BehaviorHash = "abc" }, "behavior_hash must be"},
		{"uppercase behavior hash", func(r *Rendering) { r.BehaviorHash = strings.Repeat("A", 64) }, "behavior_hash must be"},
		{"short intent hash", func(r *Rendering) { r.IntentHash = "abc" }, "intent_hash must be"},
		{"uppercase intent hash", func(r *Rendering) { r.IntentHash = strings.Repeat("A", 64) }, "intent_hash must be"},
		{"empty body", func(r *Rendering) { r.Body = "" }, "body must not be empty"},
		{"huge body", func(r *Rendering) { r.Body = strings.Repeat("x", 1<<20) }, "body must be under"},
		{"verified without verified_at", func(r *Rendering) { r.VerifiedAt = nil }, "verified rendering needs verified_at"},
		{"verified with zero verified_at", func(r *Rendering) { r.VerifiedAt = &time.Time{} }, "verified rendering needs verified_at"},
		{"candidate with verified_at", func(r *Rendering) { r.Status = "candidate" }, "candidate rendering must not carry verified_at"},
		{"retired with verified_at", func(r *Rendering) { r.Status = "retired" }, "retired rendering must not carry verified_at"},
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
	r.Body = strings.Repeat("x", 1<<20-1)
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

func TestPutVectorsRejectsEmptyBeforeDB(t *testing.T) {
	s := &Store{} // nil pool: touching the DB would panic
	for name, v := range map[string]vector.Suite{"nil": nil, "empty": {}} {
		err := s.PutVectors(context.Background(), hashA, v)
		if err == nil || !strings.Contains(err.Error(), "vectors must not be empty") {
			t.Errorf("%s: err = %v, want vectors must not be empty", name, err)
		}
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
	if _, err := putR(t, s, v1); err != nil {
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
	if _, err := putR(t, s, v3); err != nil {
		t.Fatal(err)
	}
	got, err = s.VerifiedBody(ctx, hash, "go")
	if err != nil || got.Version != 1 || got.Body != "verified body" {
		t.Fatalf("first verified must stay served: %+v err=%v", got, err)
	}
}

// markVerified gives the function a verified go rendering.
func markVerified(t *testing.T, s *Store, hash string) {
	t.Helper()
	r := validRendering()
	r.IntentHash = hash
	if _, err := putR(t, s, r); err != nil {
		t.Fatal(err)
	}
}

func TestFindVerifiedByBody(t *testing.T) {
	s, hash := storeWithFunction(t)
	ctx := context.Background()
	put := func(body, status string) {
		r := validRendering()
		r.IntentHash, r.Body, r.Status = hash, body, status
		if status != "verified" {
			r.VerifiedAt = nil
		}
		if _, err := putR(t, s, r); err != nil {
			t.Fatal(err)
		}
	}
	put("one", "verified")
	put("cand", "candidate")
	put("two", "verified")
	put("one", "verified")
	for body, want := range map[string]int{"one": 1, "two": 3} {
		if r, err := s.FindVerifiedByBody(ctx, hash, "go", []byte(body), nil); err != nil || r.Version != want || r.Body != body || r.BehaviorHash == "" {
			t.Errorf("%q: %+v err=%v, want version %d", body, r, err, want)
		}
	}
	for _, body := range []string{"cand", "missing"} {
		if _, err := s.FindVerifiedByBody(ctx, hash, "go", []byte(body), nil); !errors.Is(err, ErrNotFound) {
			t.Errorf("%q: err = %v, want ErrNotFound", body, err)
		}
	}
	if _, err := s.FindVerifiedByBody(ctx, hash, "rust", []byte("one"), nil); !errors.Is(err, ErrNotFound) {
		t.Errorf("other lang: err = %v", err)
	}
	if _, err := s.FindVerifiedByBody(ctx, "bad", "go", []byte("one"), nil); err == nil {
		t.Error("bad hash accepted")
	}
	if _, err := s.FindVerifiedByBody(ctx, hash, "Go", []byte("one"), nil); err == nil {
		t.Error("bad lang accepted")
	}
}

func TestHasVerified(t *testing.T) {
	s, hash := storeWithFunction(t)
	ctx := context.Background()
	if has, err := s.HasVerified(ctx, hash); err != nil || has {
		t.Fatalf("empty: %v, %v", has, err)
	}
	r := validRendering()
	r.IntentHash, r.Status, r.VerifiedAt = hash, "candidate", nil
	if _, err := s.PutRendering(ctx, r); err != nil {
		t.Fatal(err)
	}
	if has, _ := s.HasVerified(ctx, hash); has {
		t.Fatal("candidate counted")
	}
	markVerified(t, s, hash)
	if has, err := s.HasVerified(ctx, hash); err != nil || !has {
		t.Fatalf("verified: %v, %v", has, err)
	}
	if _, err := s.HasVerified(ctx, "bad"); err == nil {
		t.Fatal("bad hash accepted")
	}
}

func namedSuite(name string) vector.Suite {
	return vector.Suite{{Name: name, Category: "happy", Input: []json.RawMessage{json.RawMessage(`"x"`)}, Expect: vector.Expect{Output: []json.RawMessage{json.RawMessage(`true`)}}}}
}

func TestReplaceVectors(t *testing.T) {
	s, hash := storeWithFunction(t)
	ctx := context.Background()
	if err := s.ReplaceVectors(ctx, hash, namedSuite("first")); err != nil {
		t.Fatalf("no suite yet, plain put: %v", err)
	}
	r := validRendering()
	r.IntentHash, r.Status, r.VerifiedAt = hash, "candidate", nil
	if _, err := s.PutRendering(ctx, r); err != nil {
		t.Fatal(err)
	}
	if err := s.ReplaceVectors(ctx, hash, namedSuite("second")); err != nil {
		t.Fatalf("only candidates: %v", err)
	}
	got, err := s.Vectors(ctx, hash)
	if err != nil || len(got) != 1 || got[0].Name != "second" {
		t.Fatalf("stored = %v, %v", got, err)
	}
	if _, err := s.VerifiedBody(ctx, hash, "go"); !errors.Is(err, ErrNotFound) {
		t.Fatal("renderings must be untouched")
	}
	markVerified(t, s, hash)
	err = s.ReplaceVectors(ctx, hash, namedSuite("third"))
	if !errors.Is(err, ErrVerifiedExists) {
		t.Fatalf("verified exists: err = %v", err)
	}
	if got, _ := s.Vectors(ctx, hash); got[0].Name != "second" {
		t.Fatalf("changed despite refusal: %v", got)
	}
	if err := s.ReplaceVectors(ctx, strings.Repeat("c", 64), namedSuite("x")); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown function: %v", err)
	}
	if err := s.ReplaceVectors(ctx, hash, nil); err == nil {
		t.Fatal("empty suite accepted")
	}
	if err := s.ReplaceVectors(ctx, "bad", namedSuite("x")); err == nil {
		t.Fatal("bad hash accepted")
	}
}

// TestReplaceVectorsRacesVerifiedInsert races a replace against a verified
// insert that used the original suite. Exactly one must win: either the
// replace commits and the insert fails with ErrSuiteChanged, or the insert
// commits and the replace fails with ErrVerifiedExists.
func TestReplaceVectorsRacesVerifiedInsert(t *testing.T) {
	s, _ := newTestStore(t)
	ctx := context.Background()
	orig := namedSuite("orig")
	for round := 0; round < 12; round++ {
		c := loadFixture(t, "retry_a.json")
		c.Verb, c.Object = "race", fmt.Sprintf("round%d.thing", round)
		k, _, err := s.Put(ctx, c)
		if err != nil {
			t.Fatal(err)
		}
		hash := k.Hash
		if err := s.PutVectors(ctx, hash, orig); err != nil {
			t.Fatal(err)
		}
		start := make(chan struct{})
		var wg sync.WaitGroup
		var replaceErr, insertErr error
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			replaceErr = s.ReplaceVectors(ctx, hash, namedSuite("replaced"))
		}()
		go func() {
			defer wg.Done()
			<-start
			r := validRendering()
			r.IntentHash, r.SuiteJSON = hash, suiteJSON(orig)
			_, insertErr = s.PutRendering(ctx, r)
		}()
		close(start)
		wg.Wait()
		has, err := s.HasVerified(ctx, hash)
		if err != nil {
			t.Fatal(err)
		}
		stored, err := s.Vectors(ctx, hash)
		if err != nil {
			t.Fatal(err)
		}
		switch {
		case replaceErr == nil && errors.Is(insertErr, ErrSuiteChanged):
			if has || stored[0].Name != "replaced" {
				t.Fatalf("round %d: replace won but verified=%v suite=%s", round, has, stored[0].Name)
			}
		case insertErr == nil && errors.Is(replaceErr, ErrVerifiedExists):
			if !has || stored[0].Name != "orig" {
				t.Fatalf("round %d: insert won but verified=%v suite=%s", round, has, stored[0].Name)
			}
		default:
			t.Fatalf("round %d: replace err = %v, insert err = %v; want exactly one winner", round, replaceErr, insertErr)
		}
	}
}

func TestPutRenderingVerifiedSuiteGuard(t *testing.T) {
	s, hash := storeWithFunction(t)
	ctx := context.Background()
	orig := namedSuite("orig")
	verified := func(suite []byte) Rendering {
		r := validRendering()
		r.IntentHash, r.SuiteJSON = hash, suite
		return r
	}
	if _, err := s.PutRendering(ctx, verified(suiteJSON(orig))); !errors.Is(err, ErrSuiteChanged) {
		t.Fatalf("no stored suite: err = %v, want ErrSuiteChanged", err)
	}
	if err := s.PutVectors(ctx, hash, orig); err != nil {
		t.Fatal(err)
	}
	// The suite was loaded, then replaced while the sandbox ran.
	if err := s.ReplaceVectors(ctx, hash, namedSuite("replaced")); err != nil {
		t.Fatal(err)
	}
	if _, err := s.PutRendering(ctx, verified(suiteJSON(orig))); !errors.Is(err, ErrSuiteChanged) {
		t.Fatalf("replaced suite: err = %v, want ErrSuiteChanged", err)
	}
	if has, _ := s.HasVerified(ctx, hash); has {
		t.Fatal("a verified row was stored against a stale suite")
	}
	// Candidates never carry the guard.
	cand := validRendering()
	cand.IntentHash, cand.Status, cand.VerifiedAt = hash, "candidate", nil
	if _, err := s.PutRendering(ctx, cand); err != nil {
		t.Fatalf("candidate: %v", err)
	}
	// The same suite with different key order and spacing still matches.
	reordered := []byte(` [ {"expect": {"output": [true]}, "input": ["x"], "category": "happy", "name": "replaced"} ] `)
	if _, err := s.PutRendering(ctx, verified(reordered)); err != nil {
		t.Fatalf("equal suite: %v", err)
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
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "23514" {
		t.Fatalf("err = %v, want check violation", err)
	}
	var def string
	if err := s.pool.QueryRow(context.Background(),
		`select pg_get_constraintdef(oid) from pg_constraint
		 where conname = $1 and conrelid = 'renderings'::regclass`, pgErr.ConstraintName).Scan(&def); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(def, "verified_at IS NOT NULL") || strings.Contains(def, "IN (") {
		t.Fatalf("violated constraint %q is not the verified_at check: %s", pgErr.ConstraintName, def)
	}
}

func TestHashAndLangValidatedBeforeDB(t *testing.T) {
	s := NewStore(nil)
	ctx := context.Background()
	bad := strings.Repeat("A", 64)
	if err := s.PutVectors(ctx, bad, nil); err == nil || !strings.Contains(err.Error(), "intent_hash must be") {
		t.Fatalf("PutVectors err = %v", err)
	}
	if _, err := s.Vectors(ctx, "abc"); err == nil || !strings.Contains(err.Error(), "intent_hash must be") {
		t.Fatalf("Vectors err = %v", err)
	}
	if _, err := s.VerifiedBody(ctx, bad, "go"); err == nil || !strings.Contains(err.Error(), "intent_hash must be") {
		t.Fatalf("VerifiedBody hash err = %v", err)
	}
	if _, err := s.VerifiedBody(ctx, hashA, ""); err == nil || !strings.Contains(err.Error(), "lang must not be empty") {
		t.Fatalf("VerifiedBody empty lang err = %v", err)
	}
	if _, err := s.VerifiedBody(ctx, hashA, "Go"); err == nil || !strings.Contains(err.Error(), "must match") {
		t.Fatalf("VerifiedBody lang err = %v", err)
	}
}

func TestPutVectorsIdempotentByValue(t *testing.T) {
	s, hash := storeWithFunction(t)
	ctx := context.Background()
	mk := func(in string) vector.Suite {
		return testSuite(t, `[ {"name":"n","category":"happy","input":[`+in+`],"expect":{"output":[1]}} ]`)
	}
	if err := s.PutVectors(ctx, hash, mk(`{"a":1e2,"b":1.5e3}`)); err != nil {
		t.Fatal(err)
	}
	if err := s.PutVectors(ctx, hash, mk(`{"a":1e2,"b":1.5e3}`)); err != nil {
		t.Fatalf("exponent re-put: %v", err)
	}
	if err := s.PutVectors(ctx, hash, testSuite(t, `[{"expect":{"output":[1]},
	  "input":[ {"b":1500, "a":100} ],"category":"happy","name":"n"}]`)); err != nil {
		t.Fatalf("reordered re-put: %v", err)
	}
	if err := s.PutVectors(ctx, hash, mk(`{"a":1e2,"b":1.5e3}`)); err != nil {
		t.Fatal(err)
	}
	if err := s.PutVectors(ctx, hash, mk(`{"a":101,"b":1500}`)); !errors.Is(err, ErrVectorsExist) {
		t.Fatalf("one number differs: err = %v, want ErrVectorsExist", err)
	}
	if err := s.PutVectors(ctx, hash, mk(`{"a":100.0,"b":1500.0}`)); err != nil {
		t.Fatalf("1 vs 1.0: %v", err)
	}
}

func TestPutVectorsConcurrent(t *testing.T) {
	s, hash := storeWithFunction(t)
	ctx := context.Background()
	suites := []vector.Suite{
		testSuite(t, `[{"name":"one","category":"happy","input":[1],"expect":{"output":[1]}}]`),
		testSuite(t, `[{"name":"two","category":"happy","input":[2],"expect":{"output":[2]}}]`),
	}
	errs := make([]error, 6)
	var wg sync.WaitGroup
	for i := range errs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs[i] = s.PutVectors(ctx, hash, suites[i%2])
		}()
	}
	wg.Wait()
	got, err := s.Vectors(ctx, hash)
	if err != nil || len(got) != 1 {
		t.Fatalf("vectors: %+v err=%v", got, err)
	}
	winner := 0
	if got[0].Name == "two" {
		winner = 1
	}
	for i, e := range errs {
		if i%2 == winner && e != nil {
			t.Fatalf("winner goroutine %d: %v", i, e)
		}
		if i%2 != winner && !errors.Is(e, ErrVectorsExist) {
			t.Fatalf("loser goroutine %d: err = %v, want ErrVectorsExist", i, e)
		}
	}
}
