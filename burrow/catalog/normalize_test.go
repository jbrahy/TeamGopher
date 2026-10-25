package catalog

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/TeamGopher/burrow/vector"
)

// zeroInput is a one-vector suite with no inputs, spelled with a nil Input
// (marshals as null) or an empty one (marshals as []).
func zeroInput(nilInput bool) vector.Suite {
	in := []json.RawMessage{}
	if nilInput {
		in = nil
	}
	return vector.Suite{{Name: "z", Category: "happy", Input: in,
		Expect: vector.Expect{Output: []json.RawMessage{json.RawMessage(`1`)}}}}
}

func storedInputType(t *testing.T, s *Store, hash string) string {
	t.Helper()
	var typ string
	if err := s.pool.QueryRow(context.Background(),
		`select jsonb_typeof(vectors->0->'input') from test_vectors where intent_hash = $1`, hash).Scan(&typ); err != nil {
		t.Fatal(err)
	}
	return typ
}

func TestNormalizeSuiteDoesNotMutate(t *testing.T) {
	in := zeroInput(true)
	out := NormalizeSuite(in)
	if out[0].Input == nil {
		t.Fatal("normalized input is nil")
	}
	if in[0].Input != nil {
		t.Fatal("NormalizeSuite mutated its argument")
	}
	if b, _ := json.Marshal(out); !strings.Contains(string(b), `"input":[]`) {
		t.Fatalf("encoded %s", b)
	}
}

func TestSuiteDigestStableAcrossNilAndEmptyInput(t *testing.T) {
	a, err := SuiteDigest(zeroInput(true))
	if err != nil {
		t.Fatal(err)
	}
	b, err := SuiteDigest(zeroInput(false))
	if err != nil {
		t.Fatal(err)
	}
	if a != b {
		t.Fatalf("digests differ: %s %s", a, b)
	}
}

func TestPutVectorsNilInputThenEmptyIsIdentical(t *testing.T) {
	s, hash := storeWithFunction(t)
	ctx := context.Background()
	if err := s.PutVectors(ctx, hash, zeroInput(true)); err != nil {
		t.Fatal(err)
	}
	if typ := storedInputType(t, s, hash); typ != "array" {
		t.Fatalf("stored input is %s, want array", typ)
	}
	if err := s.PutVectors(ctx, hash, zeroInput(false)); err != nil {
		t.Fatalf("identical suite with [] input: %v", err)
	}
	if err := s.ReplaceVectors(ctx, hash, zeroInput(false)); err != nil {
		t.Fatalf("replace identical: %v", err)
	}
}

func TestLegacyNullInputRowComparesEqual(t *testing.T) {
	s, hash := storeWithFunction(t)
	ctx := context.Background()
	// a row written before the fix holds "input":null
	if _, err := s.pool.Exec(ctx,
		`insert into test_vectors (intent_hash, vectors) values ($1, $2::jsonb)`,
		hash, `[{"name":"z","category":"happy","input":null,"expect":{"output":[1]}}]`); err != nil {
		t.Fatal(err)
	}
	if err := s.PutVectors(ctx, hash, zeroInput(false)); err != nil {
		t.Fatalf("legacy null row vs []: %v", err)
	}
	d1 := digestOf(t, s, hash)
	want, _ := SuiteDigest(zeroInput(false))
	if d1 != want {
		t.Fatalf("legacy digest %s, want %s", d1, want)
	}
	r := validRendering()
	r.IntentHash, r.SuiteJSON = hash, suiteJSON(zeroInput(false))
	if _, err := s.PutRendering(ctx, r); err != nil {
		t.Fatalf("verified insert against legacy row: %v", err)
	}
}

func TestVerifiedInsertNilVsEmptySuiteJSON(t *testing.T) {
	s, hash := storeWithFunction(t)
	ctx := context.Background()
	if err := s.PutVectors(ctx, hash, zeroInput(false)); err != nil {
		t.Fatal(err)
	}
	r := validRendering()
	r.IntentHash, r.SuiteJSON = hash, suiteJSON(zeroInput(true))
	if _, err := s.PutRendering(ctx, r); err != nil {
		t.Fatalf("null-spelled SuiteJSON: %v", err)
	}
}

func TestModelSuiteNilInputResubmitConfirms(t *testing.T) {
	s, hash := storeWithFunction(t)
	ctx := context.Background()
	if _, err := s.PutModelVectors(ctx, hash, zeroInput(true), "qwen/p1"); err != nil {
		t.Fatal(err)
	}
	if typ := storedInputType(t, s, hash); typ != "array" {
		t.Fatalf("stored input is %s, want array", typ)
	}
	markVerifiedRaw(t, s, hash)
	if err := s.PutVectors(ctx, hash, zeroInput(false)); err != nil {
		t.Fatal(err)
	}
	_, _, by, c := storedSuiteRow(t, s, hash)
	if by != "resubmit" || !c {
		t.Fatalf("not confirmed by resubmit: %q %v", by, c)
	}
	if st := rendStatuses(t, s, hash); st[1] != "verified" {
		t.Fatalf("renderings retired: %v", st)
	}
}

func TestConfirmVectorsDigestNilInput(t *testing.T) {
	s, hash := storeWithFunction(t)
	ctx := context.Background()
	if _, err := s.PutModelVectors(ctx, hash, zeroInput(true), "qwen/p1"); err != nil {
		t.Fatal(err)
	}
	d, _ := SuiteDigest(zeroInput(false))
	if _, err := s.ConfirmVectors(ctx, hash, d, "http"); err != nil {
		t.Fatalf("confirm with digest of the [] spelling: %v", err)
	}
}
