package catalog

import (
	"context"
	"errors"
	"math"
	"strings"
	"testing"

	"github.com/TeamGopher/burrow/contract"
)

const (
	epsilon  = 1e-6
	zeroHash = "0000000000000000000000000000000000000000000000000000000000000000"
)

// vec builds an EmbeddingDim vector from leading values, zeros elsewhere.
func vec(lead ...float32) []float32 {
	v := make([]float32, EmbeddingDim)
	copy(v, lead)
	return v
}

func TestSearchRejectsBadInputWithoutDB(t *testing.T) {
	s := NewStore(nil) // a nil pool panics if touched
	ctx := context.Background()

	nan := vec(1)
	nan[3] = float32(math.NaN())
	inf := vec(1)
	inf[5] = float32(math.Inf(1))
	ninf := vec(1)
	ninf[7] = float32(math.Inf(-1))

	setCases := []struct {
		name string
		v    []float32
		want string
	}{
		{"nil vector", nil, "length 0"},
		{"too short", make([]float32, EmbeddingDim-1), "length 767"},
		{"too long", make([]float32, EmbeddingDim+1), "length 769"},
		{"nan", nan, "value 3 is not finite"},
		{"inf", inf, "value 5 is not finite"},
		{"-inf", ninf, "value 7 is not finite"},
	}
	for _, tc := range setCases {
		t.Run("set "+tc.name, func(t *testing.T) {
			if err := s.SetEmbedding(ctx, zeroHash, tc.v, fakeModel); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err %v, want substring %q", err, tc.want)
			}
		})
		t.Run("nearest "+tc.name, func(t *testing.T) {
			if _, err := s.Nearest(ctx, tc.v, 1, fakeModel); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err %v, want substring %q", err, tc.want)
			}
		})
	}
	for _, n := range []int{0, -1} {
		if _, err := s.Nearest(ctx, vec(1), n, fakeModel); err == nil {
			t.Fatalf("n = %d: expected error", n)
		}
	}
}

func TestNearestOrderAndDistance(t *testing.T) {
	s, _ := newTestStore(t)
	ctx := context.Background()

	a := loadFixture(t, "retry_a.json")
	c := loadFixture(t, "retry_c.json")
	p := loadFixture(t, "retry_a.json")
	p.Verb, p.Object = "parse", "csv.row"

	var keys []contract.IntentKey
	for _, x := range []contract.Contract{a, c, p} {
		k, created, err := s.Put(ctx, x)
		if err != nil || !created {
			t.Fatalf("put: created=%v err=%v", created, err)
		}
		keys = append(keys, k)
	}
	ka, kc, kp := keys[0], keys[1], keys[2]

	// A null-embedding row must be skipped.
	null := loadFixture(t, "retry_a.json")
	null.Verb, null.Object = "drop", "null.row"
	kn, _, err := s.Put(ctx, null)
	if err != nil {
		t.Fatal(err)
	}

	// Query is (1,0,0). a: same direction, c: 45 degrees, p: opposite.
	for _, e := range []struct {
		hash string
		v    []float32
	}{
		{ka.Hash, vec(1, 0, 0)},
		{kc.Hash, vec(1, 1, 0)},
		{kp.Hash, vec(-1, 0, 0)},
	} {
		if err := s.SetEmbedding(ctx, e.hash, e.v, fakeModel); err != nil {
			t.Fatal(err)
		}
		markVerified(t, s, e.hash)
	}

	got, err := s.Nearest(ctx, vec(1, 0, 0), 10, fakeModel)
	if err != nil {
		t.Fatal(err)
	}
	want := []Match{
		{ka, 0},
		{kc, 1 - 1/math.Sqrt2},
		{kp, 2},
	}
	if len(got) != len(want) {
		t.Fatalf("len = %d, want %d: %v", len(got), len(want), got)
	}
	for i, w := range want {
		if got[i].Key != w.Key || math.Abs(got[i].Distance-w.Distance) > epsilon {
			t.Fatalf("match %d = %+v, want %+v", i, got[i], w)
		}
		if got[i].Key == kn {
			t.Fatal("null-embedding row returned")
		}
	}

	t.Run("n limits", func(t *testing.T) {
		got, err := s.Nearest(ctx, vec(1, 0, 0), 2, fakeModel)
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 2 || got[0].Key != ka || got[1].Key != kc {
			t.Fatalf("got %v", got)
		}
	})

	t.Run("orthogonal is distance 1", func(t *testing.T) {
		got, err := s.Nearest(ctx, vec(0, 1, 0), 3, fakeModel)
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 3 || got[0].Key != kc || math.Abs(got[1].Distance-1) > epsilon {
			t.Fatalf("got %v", got)
		}
	})

	t.Run("replace embedding", func(t *testing.T) {
		if err := s.SetEmbedding(ctx, kp.Hash, vec(1, 0, 0), fakeModel); err != nil {
			t.Fatal(err)
		}
		got, err := s.Nearest(ctx, vec(1, 0, 0), 3, fakeModel)
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 3 || math.Abs(got[0].Distance) > epsilon || math.Abs(got[1].Distance) > epsilon {
			t.Fatalf("got %v", got)
		}
		wantTie := ka.Hash < kp.Hash
		if wantTie && got[0].Key != ka || !wantTie && got[0].Key != kp {
			t.Fatalf("tie not broken by hash ascending: %v", got)
		}
	})
}

func TestSetEmbeddingUnknownHash(t *testing.T) {
	s, _ := newTestStore(t)
	err := s.SetEmbedding(context.Background(), zeroHash, vec(1), fakeModel)
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("err = %v, want ErrNotFound", err)
	}
}

var badModels = []string{"", "Upper", "has space", "-lead", ".lead", "bad/slash", strings.Repeat("a", 65)}

func TestSetEmbeddingRejectsBadModelAndHashWithoutDB(t *testing.T) {
	s := NewStore(nil)
	ctx := context.Background()
	for _, m := range badModels {
		if err := s.SetEmbedding(ctx, zeroHash, vec(1), m); err == nil {
			t.Fatalf("model %q: expected error", m)
		}
		if _, err := s.Nearest(ctx, vec(1), 1, m); err == nil {
			t.Fatalf("nearest model %q: expected error", m)
		}
	}
	for _, h := range []string{"", "abc", "A" + zeroHash[1:], zeroHash + "0"} {
		if err := s.SetEmbedding(ctx, h, vec(1), fakeModel); err == nil {
			t.Fatalf("hash %q: expected error", h)
		}
	}
}

func TestNearestIgnoresOtherModels(t *testing.T) {
	s, _ := newTestStore(t)
	ctx := context.Background()
	k, _, err := s.Put(ctx, loadFixture(t, "retry_a.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetEmbedding(ctx, k.Hash, vec(1, 0, 0), "model-a"); err != nil {
		t.Fatal(err)
	}
	markVerified(t, s, k.Hash)
	got, err := s.Nearest(ctx, vec(1, 0, 0), 5, "model-b")
	if err != nil || len(got) != 0 {
		t.Fatalf("model-b: got %v, err %v, want nothing", got, err)
	}
	got, err = s.Nearest(ctx, vec(1, 0, 0), 5, "model-a")
	if err != nil || len(got) != 1 || got[0].Key != k {
		t.Fatalf("model-a: got %v, err %v", got, err)
	}
}

func TestReEmbedUnderNewModelReplacesBothColumns(t *testing.T) {
	s, pool := newTestStore(t)
	ctx := context.Background()
	k, _, err := s.Put(ctx, loadFixture(t, "retry_a.json"))
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range []string{"model-a", "model-b"} {
		v := vec(1, 0, 0)
		if m == "model-b" {
			v = vec(0, 1, 0)
		}
		if err := s.SetEmbedding(ctx, k.Hash, v, m); err != nil {
			t.Fatal(err)
		}
	}
	var model string
	var dist float64
	err = pool.QueryRow(ctx,
		`select embedding_model, (embedding <=> $1::vector)::float8 from functions where intent_hash = $2`,
		mustVectorText(t, vec(0, 1, 0)), k.Hash).Scan(&model, &dist)
	if err != nil {
		t.Fatal(err)
	}
	if model != "model-b" || math.Abs(dist) > epsilon {
		t.Fatalf("model %q distance %v, want model-b 0", model, dist)
	}
	if got, err := s.Nearest(ctx, vec(1, 0, 0), 5, "model-a"); err != nil || len(got) != 0 {
		t.Fatalf("model-a after re-embed: %v, %v", got, err)
	}
}

func mustVectorText(t *testing.T, v []float32) string {
	t.Helper()
	text, err := vectorText(v)
	if err != nil {
		t.Fatal(err)
	}
	return text
}

func TestNearestSkipsFunctionsWithoutVerifiedRendering(t *testing.T) {
	s, _ := newTestStore(t)
	ctx := context.Background()
	mk := func(verb string) contract.IntentKey {
		c := loadFixture(t, "retry_a.json")
		c.Verb, c.Object = verb, "nearest.thing"
		k, _, err := s.Put(ctx, c)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.SetEmbedding(ctx, k.Hash, vec(1, 0, 0), fakeModel); err != nil {
			t.Fatal(err)
		}
		return k
	}
	none, cand, ver, retired := mk("none"), mk("cand"), mk("ver"), mk("retired")
	put := func(hash, status string) {
		r := validRendering()
		r.IntentHash, r.Status = hash, status
		if status != "verified" {
			r.VerifiedAt = nil
		}
		if _, err := putR(t, s, r); err != nil {
			t.Fatal(err)
		}
	}
	put(cand.Hash, "candidate")
	put(retired.Hash, "retired")
	put(ver.Hash, "candidate")
	put(ver.Hash, "verified")
	got, err := s.Nearest(ctx, vec(1, 0, 0), 10, fakeModel)
	if err != nil || len(got) != 1 || got[0].Key != ver {
		t.Fatalf("got %v, %v; want only %v (not %v %v %v)", got, err, ver, none, cand, retired)
	}
}

// NearestLang ranks functions with the requester's verb and object (compared canonically, as in the intent path)
// before every other function, whatever their embedding distance, then by distance; n caps the whole list and only
// functions served in lang are returned (ruling R-crowd, option 2).
func TestNearestLangRanksVerbObjectFirst(t *testing.T) {
	s, _ := newTestStore(t)
	ctx := context.Background()
	mk := func(verb, object, failure string, v []float32, lang string) contract.IntentKey {
		c := loadFixture(t, "retry_a.json")
		c.Verb, c.Object, c.Failures = verb, object, []string{failure}
		k, _, err := s.Put(ctx, c)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.SetEmbedding(ctx, k.Hash, v, fakeModel); err != nil {
			t.Fatal(err)
		}
		r := validRendering()
		r.IntentHash, r.Lang = k.Hash, lang
		if _, err := putR(t, s, r); err != nil {
			t.Fatal(err)
		}
		return k
	}
	// The requester is parse csv.row. Its twins are farther from the query than every unrelated function.
	twinFar := mk("Parse", "CSV.Row", "far", vec(-1, 0, 0), "go")
	twinMid := mk("parse", "csv.row", "mid", vec(0, 1, 0), "go")
	mk("parse", "csv.row", "python_only", vec(1, 0, 0), "python") // same verb and object, closest, not served in Go
	sameObj := mk("drop", "csv.row", "same_object", vec(1, 0, 0), "go")
	sameVerb := mk("parse", "json.doc", "same_verb", vec(1, 0.1, 0), "go")
	other := mk("merge", "csv.table", "other", vec(1, 0.2, 0), "go")

	for _, tc := range []struct {
		n    int
		want []contract.IntentKey
	}{
		{1, []contract.IntentKey{twinMid}},
		{2, []contract.IntentKey{twinMid, twinFar}},
		{3, []contract.IntentKey{twinMid, twinFar, sameObj}},
		{4, []contract.IntentKey{twinMid, twinFar, sameObj, sameVerb}},
		{10, []contract.IntentKey{twinMid, twinFar, sameObj, sameVerb, other}},
	} {
		got, err := s.NearestLang(ctx, vec(1, 0, 0), tc.n, fakeModel, "go", "parse", "csv.row")
		if err != nil {
			t.Fatal(err)
		}
		var keys []contract.IntentKey
		for _, m := range got {
			keys = append(keys, m.Key)
		}
		if len(keys) != len(tc.want) {
			t.Fatalf("n=%d: got %v, want %v", tc.n, keys, tc.want)
		}
		for i := range keys {
			if keys[i] != tc.want[i] {
				t.Fatalf("n=%d: got %v, want %v", tc.n, keys, tc.want)
			}
		}
		if tc.n >= 2 && math.Abs(got[1].Distance-2) > epsilon {
			t.Fatalf("n=%d: twin distance %v, want 2", tc.n, got[1].Distance)
		}
	}
	// The plain Nearest is unranked: the closest function comes first.
	got, err := s.Nearest(ctx, vec(1, 0, 0), 1, fakeModel)
	if err != nil || len(got) != 1 || got[0].Key == twinMid || got[0].Key == twinFar {
		t.Fatalf("Nearest: %v %v, want the closest unrelated function", got, err)
	}
	if _, err := s.NearestLang(ctx, vec(1, 0, 0), 1, fakeModel, "go", "", "csv.row"); err == nil {
		t.Fatal("empty verb accepted")
	}
	if _, err := s.NearestLang(ctx, vec(1, 0, 0), 1, fakeModel, "go", "parse", ""); err == nil {
		t.Fatal("empty object accepted")
	}
}
