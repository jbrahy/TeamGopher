package catalog

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/TeamGopher/burrow/contract"
)

type hashEmbedder struct {
	model string
	fail  map[string]bool
}

func (f *hashEmbedder) Model() string { return f.model }

func (f *hashEmbedder) Embed(_ context.Context, text string, _ Role) ([]float32, error) {
	if f.fail[text] {
		return nil, errors.New("fake failure")
	}
	sum := sha256.Sum256([]byte(text))
	v := make([]float32, EmbeddingDim)
	for i := range v {
		v[i] = float32(binary.BigEndian.Uint16(sum[(i*2)%30:])) + 1
	}
	return v, nil
}

func storeFixtures(t *testing.T, s *Store) []string {
	t.Helper()
	var hashes []string
	for _, p := range []string{"../contract/testdata/retry_a.json", "../contract/testdata/retry_c.json", "../examples/hmac/contract.json"} {
		f, err := os.Open(p)
		if err != nil {
			t.Fatal(err)
		}
		c, err := contract.Load(f)
		f.Close()
		if err != nil {
			t.Fatal(err)
		}
		k, _, err := s.Put(context.Background(), c)
		if err != nil {
			t.Fatal(err)
		}
		markVerified(t, s, k.Hash)
		hashes = append(hashes, k.Hash)
	}
	return hashes
}

func TestEmbedFunctionRejectsBadInputWithoutDB(t *testing.T) {
	good := strings.Repeat("a", 64)
	if err := EmbedFunction(context.Background(), nil, &hashEmbedder{model: "m"}, "xyz"); err == nil {
		t.Error("bad hash accepted")
	}
	if err := EmbedFunction(context.Background(), nil, &hashEmbedder{model: "BAD MODEL"}, good); err == nil {
		t.Error("bad model accepted")
	}
	if _, err := (*Store)(nil).NeedsEmbedding(context.Background(), "BAD MODEL"); err == nil {
		t.Error("bad model accepted by NeedsEmbedding")
	}
}

func TestEmbedFunctionStoresAndIsSearchable(t *testing.T) {
	s, pool := newTestStore(t)
	ctx := context.Background()
	hashes := storeFixtures(t, s)
	e := &hashEmbedder{model: "fake-a"}
	if err := EmbedFunction(ctx, s, e, hashes[0]); err != nil {
		t.Fatal(err)
	}
	var model string
	if err := pool.QueryRow(ctx, `select embedding_model from functions where intent_hash = $1`, hashes[0]).Scan(&model); err != nil || model != "fake-a" {
		t.Fatalf("model = %q, %v", model, err)
	}
	c, _ := s.Get(ctx, hashes[0])
	canon, _ := c.Canonical()
	q, _ := e.Embed(ctx, canon, RoleQuery)
	got, err := s.Nearest(ctx, q, 5, "fake-a")
	if err != nil || len(got) != 1 || got[0].Key.Hash != hashes[0] || got[0].Distance > 1e-6 {
		t.Fatalf("nearest = %+v, %v", got, err)
	}
	if got, _ := s.Nearest(ctx, q, 5, "fake-b"); len(got) != 0 {
		t.Errorf("other model sees vector: %+v", got)
	}
}

func TestEmbedFunctionErrors(t *testing.T) {
	s, _ := newTestStore(t)
	ctx := context.Background()
	hashes := storeFixtures(t, s)
	err := EmbedFunction(ctx, s, &hashEmbedder{model: "m"}, zeroHash)
	if !errors.Is(err, ErrNotFound) {
		t.Errorf("unknown hash: %v", err)
	}
	c, _ := s.Get(ctx, hashes[0])
	canon, _ := c.Canonical()
	e := &hashEmbedder{model: "m", fail: map[string]bool{canon: true}}
	err = EmbedFunction(ctx, s, e, hashes[0])
	if !errors.Is(err, ErrEmbedder) {
		t.Fatalf("embedder failure: %v", err)
	}
	if strings.Contains(err.Error(), canon) || !strings.Contains(err.Error(), hashes[0][:12]) {
		t.Errorf("error text %q", err)
	}
}

func TestNeedsEmbedding(t *testing.T) {
	s, _ := newTestStore(t)
	ctx := context.Background()
	hashes := storeFixtures(t, s)
	got, err := s.NeedsEmbedding(ctx, "fake-a")
	if err != nil || !reflect.DeepEqual(got, hashes) {
		t.Fatalf("fresh = %v, %v; want %v", got, err, hashes)
	}
	a := &hashEmbedder{model: "fake-a"}
	if err := EmbedFunction(ctx, s, a, hashes[1]); err != nil {
		t.Fatal(err)
	}
	got, _ = s.NeedsEmbedding(ctx, "fake-a")
	if want := []string{hashes[0], hashes[2]}; !reflect.DeepEqual(got, want) {
		t.Errorf("after one = %v, want %v", got, want)
	}
	for _, h := range hashes {
		if err := EmbedFunction(ctx, s, a, h); err != nil {
			t.Fatal(err)
		}
	}
	if got, _ := s.NeedsEmbedding(ctx, "fake-a"); len(got) != 0 {
		t.Errorf("after all = %v", got)
	}
	got, _ = s.NeedsEmbedding(ctx, "fake-b")
	if !reflect.DeepEqual(got, hashes) {
		t.Errorf("other model = %v, want %v", got, hashes)
	}
}

type errEmbedder struct{ err error }

func (e errEmbedder) Model() string { return "m" }

func (e errEmbedder) Embed(context.Context, string, Role) ([]float32, error) { return nil, e.err }

func TestEmbedFunctionDropsEmbedderErrorText(t *testing.T) {
	s, _ := newTestStore(t)
	hashes := storeFixtures(t, s)
	const marker = "UNIQUE-MARKER-7f3a"
	cases := []struct {
		name string
		err  error
		want error
	}{
		{"plain", errors.New("echo " + marker), ErrEmbedder},
		{"wrapped", fmt.Errorf("outer %s: %w", marker, errors.New("inner "+marker)), ErrEmbedder},
		{"deadline", fmt.Errorf("%s: %w", marker, context.DeadlineExceeded), ErrEmbedderTimeout},
		{"canceled", fmt.Errorf("%s: %w", marker, context.Canceled), ErrEmbedderTimeout},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			err := EmbedFunction(context.Background(), s, errEmbedder{tt.err}, hashes[0])
			if !errors.Is(err, tt.want) {
				t.Fatalf("err = %v, want %v", err, tt.want)
			}
			if errors.Is(err, tt.err) {
				t.Error("original error is still reachable")
			}
			for e := err; e != nil; e = errors.Unwrap(e) {
				if strings.Contains(e.Error(), marker) {
					t.Errorf("marker leaked through %q", e.Error())
				}
			}
		})
	}
}

func TestNeedsEmbeddingIncludesNullModel(t *testing.T) {
	s, pool := newTestStore(t)
	ctx := context.Background()
	hashes := storeFixtures(t, s)
	for _, h := range hashes {
		if err := EmbedFunction(ctx, s, &hashEmbedder{model: "fake-a"}, h); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := pool.Exec(ctx, `update functions set embedding_model = null where intent_hash = $1`, hashes[1]); err != nil {
		t.Fatal(err)
	}
	got, err := s.NeedsEmbedding(ctx, "fake-a")
	if err != nil || !reflect.DeepEqual(got, []string{hashes[1]}) {
		t.Errorf("got %v, %v; want [%s]", got, err, hashes[1])
	}
}

func TestHasEmbedding(t *testing.T) {
	s, _ := newTestStore(t)
	ctx := context.Background()
	hashes := storeFixtures(t, s)
	got, err := s.HasEmbedding(ctx, hashes[0], "fake-a")
	if err != nil || got {
		t.Fatalf("fresh = %v, %v", got, err)
	}
	if err := EmbedFunction(ctx, s, &hashEmbedder{model: "fake-a"}, hashes[0]); err != nil {
		t.Fatal(err)
	}
	if got, err := s.HasEmbedding(ctx, hashes[0], "fake-a"); err != nil || !got {
		t.Errorf("embedded = %v, %v", got, err)
	}
	if got, _ := s.HasEmbedding(ctx, hashes[0], "fake-b"); got {
		t.Error("other model reported as embedded")
	}
	if got, _ := s.HasEmbedding(ctx, hashes[1], "fake-a"); got {
		t.Error("other function reported as embedded")
	}
	if _, err := s.HasEmbedding(ctx, "bad", "fake-a"); err == nil {
		t.Error("bad hash accepted")
	}
	if _, err := s.HasEmbedding(ctx, hashes[0], "BAD MODEL"); err == nil {
		t.Error("bad model accepted")
	}
}

func TestNeedsEmbeddingOnlyVerifiedFunctions(t *testing.T) {
	s, _ := newTestStore(t)
	ctx := context.Background()
	hashes := storeFixtures(t, s)
	c := loadFixture(t, "retry_a.json")
	c.Verb, c.Object = "only", "candidate.thing"
	k, _, err := s.Put(ctx, c)
	if err != nil {
		t.Fatal(err)
	}
	r := validRendering()
	r.IntentHash, r.Status, r.VerifiedAt = k.Hash, "candidate", nil
	if _, err := s.PutRendering(ctx, r); err != nil {
		t.Fatal(err)
	}
	nr := loadFixture(t, "retry_a.json")
	nr.Verb, nr.Object = "no", "rendering.thing"
	if _, _, err := s.Put(ctx, nr); err != nil {
		t.Fatal(err)
	}
	got, err := s.NeedsEmbedding(ctx, "fake-a")
	if err != nil || !reflect.DeepEqual(got, hashes) {
		t.Fatalf("got %v, %v; want only the verified %v", got, err, hashes)
	}
	// A verified rendering in another language counts.
	rr := validRendering()
	rr.IntentHash, rr.Lang = k.Hash, "rust"
	if _, err := s.PutRendering(ctx, rr); err != nil {
		t.Fatal(err)
	}
	got, _ = s.NeedsEmbedding(ctx, "fake-a")
	if len(got) != len(hashes)+1 {
		t.Fatalf("after rust verified: %v", got)
	}
}
