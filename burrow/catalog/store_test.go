package catalog

import (
	"context"
	"errors"
	"os"
	"reflect"
	"sort"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/TeamGopher/burrow/contract"
)

func loadFixture(t *testing.T, name string) contract.Contract {
	t.Helper()
	f, err := os.Open("../contract/testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	c, err := contract.Load(f)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func newTestStore(t *testing.T) (*Store, *pgxpool.Pool) {
	t.Helper()
	pool := newTestPool(t)
	if err := Migrate(context.Background(), pool); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	return NewStore(pool), pool
}

func TestPutGetRoundTrip(t *testing.T) {
	s, _ := newTestStore(t)
	ctx := context.Background()
	want := loadFixture(t, "retry_a.json")

	key, created, err := s.Put(ctx, want)
	if err != nil {
		t.Fatal(err)
	}
	if !created {
		t.Fatal("first put created = false")
	}
	wantKey, err := want.Key()
	if err != nil {
		t.Fatal(err)
	}
	if key != wantKey {
		t.Fatalf("key = %v, want %v", key, wantKey)
	}
	got, err := s.Get(ctx, key.Hash)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("get = %+v, want %+v", got, want)
	}
}

func TestPutSameKeyIsNoop(t *testing.T) {
	s, pool := newTestStore(t)
	ctx := context.Background()
	a := loadFixture(t, "retry_a.json")
	b := loadFixture(t, "retry_b.json")

	k1, c1, err := s.Put(ctx, a)
	if err != nil || !c1 {
		t.Fatalf("put a: created=%v err=%v", c1, err)
	}
	k2, c2, err := s.Put(ctx, b)
	if err != nil {
		t.Fatal(err)
	}
	if c2 {
		t.Fatal("second put created = true")
	}
	if k1 != k2 {
		t.Fatalf("keys differ: %v vs %v", k1, k2)
	}
	var n int
	if err := pool.QueryRow(ctx, `select count(*) from functions`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("rows = %d, want 1", n)
	}
	got, err := s.Get(ctx, k1.Hash)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, a) {
		t.Fatalf("stored contract changed: %+v", got)
	}
}

func TestByPath(t *testing.T) {
	s, pool := newTestStore(t)
	ctx := context.Background()
	a := loadFixture(t, "retry_a.json")
	c := loadFixture(t, "retry_c.json")

	ka, _, err := s.Put(ctx, a)
	if err != nil {
		t.Fatal(err)
	}
	kc, created, err := s.Put(ctx, c)
	if err != nil {
		t.Fatal(err)
	}
	if !created {
		t.Fatal("put c created = false")
	}
	if ka.Path != kc.Path || ka.Hash == kc.Hash {
		t.Fatalf("fixtures: a=%v c=%v", ka, kc)
	}
	var paths int
	if err := pool.QueryRow(ctx, `select count(distinct intent_path) from functions`).Scan(&paths); err != nil {
		t.Fatal(err)
	}
	if paths != 1 {
		t.Fatalf("distinct paths = %d, want 1", paths)
	}

	cases := []struct {
		name string
		path string
		want []contract.IntentKey
	}{
		{"both keys", "http/request/retry", []contract.IntentKey{ka, kc}},
		{"unknown path", "nope/nothing", nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := s.ByPath(ctx, tc.path)
			if err != nil {
				t.Fatal(err)
			}
			if len(got) != len(tc.want) {
				t.Fatalf("len = %d, want %d: %v", len(got), len(tc.want), got)
			}
			if !sort.SliceIsSorted(got, func(i, j int) bool { return got[i].Hash < got[j].Hash }) {
				t.Fatalf("not sorted by hash: %v", got)
			}
			for _, w := range tc.want {
				found := false
				for _, g := range got {
					if g == w {
						found = true
					}
				}
				if !found {
					t.Fatalf("missing %v in %v", w, got)
				}
			}
		})
	}
}

func TestGetNotFound(t *testing.T) {
	s, _ := newTestStore(t)
	_, err := s.Get(context.Background(), "0000000000000000000000000000000000000000000000000000000000000000")
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("err = %v, want ErrNotFound", err)
	}
}

func TestPutInvalidStoresNothing(t *testing.T) {
	s, pool := newTestStore(t)
	ctx := context.Background()
	cases := []struct {
		name string
		mut  func(*contract.Contract)
	}{
		{"empty verb", func(c *contract.Contract) { c.Verb = "" }},
		{"empty object", func(c *contract.Contract) { c.Object = "" }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := loadFixture(t, "retry_a.json")
			tc.mut(&c)
			if _, _, err := s.Put(ctx, c); err == nil {
				t.Fatal("expected error")
			}
			var n int
			if err := pool.QueryRow(ctx, `select count(*) from functions`).Scan(&n); err != nil {
				t.Fatal(err)
			}
			if n != 0 {
				t.Fatalf("rows = %d, want 0", n)
			}
		})
	}
}
