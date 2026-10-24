package catalog

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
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
