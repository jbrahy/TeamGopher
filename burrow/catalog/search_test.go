package catalog

import (
	"context"
	"errors"
	"math"
	"testing"

	"github.com/TeamGopher/burrow/contract"
)

const epsilon = 1e-6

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

	setCases := []struct {
		name string
		v    []float32
	}{
		{"nil vector", nil},
		{"too short", make([]float32, EmbeddingDim-1)},
		{"too long", make([]float32, EmbeddingDim+1)},
		{"nan", nan},
		{"inf", inf},
	}
	for _, tc := range setCases {
		t.Run("set "+tc.name, func(t *testing.T) {
			if err := s.SetEmbedding(ctx, "abc", tc.v); err == nil {
				t.Fatal("expected error")
			}
		})
		t.Run("nearest "+tc.name, func(t *testing.T) {
			if _, err := s.Nearest(ctx, tc.v, 1); err == nil {
				t.Fatal("expected error")
			}
		})
	}
	for _, n := range []int{0, -1} {
		if _, err := s.Nearest(ctx, vec(1), n); err == nil {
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
		if err := s.SetEmbedding(ctx, e.hash, e.v); err != nil {
			t.Fatal(err)
		}
	}

	got, err := s.Nearest(ctx, vec(1, 0, 0), 10)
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
		got, err := s.Nearest(ctx, vec(1, 0, 0), 2)
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 2 || got[0].Key != ka || got[1].Key != kc {
			t.Fatalf("got %v", got)
		}
	})

	t.Run("orthogonal is distance 1", func(t *testing.T) {
		got, err := s.Nearest(ctx, vec(0, 1, 0), 3)
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 3 || got[0].Key != kc || math.Abs(got[1].Distance-1) > epsilon {
			t.Fatalf("got %v", got)
		}
	})

	t.Run("replace embedding", func(t *testing.T) {
		if err := s.SetEmbedding(ctx, kp.Hash, vec(1, 0, 0)); err != nil {
			t.Fatal(err)
		}
		got, err := s.Nearest(ctx, vec(1, 0, 0), 3)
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
	err := s.SetEmbedding(context.Background(),
		"0000000000000000000000000000000000000000000000000000000000000000", vec(1))
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("err = %v, want ErrNotFound", err)
	}
}
