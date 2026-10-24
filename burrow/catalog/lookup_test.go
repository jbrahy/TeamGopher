package catalog

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/TeamGopher/burrow/contract"
)

const fakeModel = "fake-model"

type fakeEmbedder struct {
	calls int
	model string
	vec   []float32
	err   error
	role  Role
	text  string
}

func (f *fakeEmbedder) Model() string {
	if f.model == "" {
		return fakeModel
	}
	return f.model
}

func (f *fakeEmbedder) Embed(ctx context.Context, text string, role Role) ([]float32, error) {
	f.calls++
	f.role, f.text = role, text
	return f.vec, f.err
}

type fakeVerifier struct {
	calls   int
	approve map[string]bool
	err     error
}

func (f *fakeVerifier) Verify(ctx context.Context, want, candidate contract.Contract) (bool, error) {
	f.calls++
	if f.err != nil {
		return false, f.err
	}
	k, err := candidate.Key()
	if err != nil {
		return false, err
	}
	return f.approve[k.Hash], nil
}

// seedCandidates stores three distinct functions embedded at 0, 45 and 90
// degrees from (1,0,0), so Nearest((1,0,0)) returns them in that order.
func seedCandidates(t *testing.T, s *Store) []contract.IntentKey {
	t.Helper()
	ctx := context.Background()
	var keys []contract.IntentKey
	for i, v := range [][]float32{vec(1, 0, 0), vec(1, 1, 0), vec(0, 1, 0)} {
		c := loadFixture(t, "retry_a.json")
		c.Verb, c.Object = "cand"+string(rune('a'+i)), "cand.row"
		k, created, err := s.Put(ctx, c)
		if err != nil || !created {
			t.Fatalf("put: created=%v err=%v", created, err)
		}
		if err := s.SetEmbedding(ctx, k.Hash, v, fakeModel); err != nil {
			t.Fatal(err)
		}
		markVerified(t, s, k.Hash)
		keys = append(keys, k)
	}
	return keys
}

func wantNotInCatalog(t *testing.T) contract.Contract {
	t.Helper()
	w := loadFixture(t, "retry_a.json")
	w.Verb, w.Object = "wanted", "missing.thing"
	return w
}

func TestLookupExactHit(t *testing.T) {
	s, _ := newTestStore(t)
	ctx := context.Background()
	want := loadFixture(t, "retry_a.json")
	key, _, err := s.Put(ctx, want)
	if err != nil {
		t.Fatal(err)
	}

	e, v := &fakeEmbedder{}, &fakeVerifier{}
	got, err := s.Lookup(ctx, e, v, want)
	if err != nil {
		t.Fatal(err)
	}
	if got.Outcome != OutcomeExact || got.Key != key {
		t.Fatalf("got %+v, want exact %v", got, key)
	}
	if e.calls != 0 || v.calls != 0 {
		t.Fatalf("calls: embedder %d verifier %d, want 0 0", e.calls, v.calls)
	}

	got, err = s.Lookup(ctx, nil, nil, want)
	if err != nil || got.Outcome != OutcomeExact {
		t.Fatalf("nil deps: %+v, %v", got, err)
	}
}

func TestLookupVerifiedStopsAtFirstApproval(t *testing.T) {
	s, _ := newTestStore(t)
	ctx := context.Background()
	keys := seedCandidates(t, s)

	e := &fakeEmbedder{vec: vec(1, 0, 0)}
	v := &fakeVerifier{approve: map[string]bool{keys[1].Hash: true, keys[2].Hash: true}}
	got, err := s.Lookup(ctx, e, v, wantNotInCatalog(t))
	if err != nil {
		t.Fatal(err)
	}
	if got.Outcome != OutcomeVerified || got.Key != keys[1] {
		t.Fatalf("got %+v, want verified %v", got, keys[1])
	}
	if !reflect.DeepEqual(got.Considered, keys[:2]) {
		t.Fatalf("considered = %v, want %v", got.Considered, keys[:2])
	}
	if v.calls != 2 || e.calls != 1 {
		t.Fatalf("calls: verifier %d embedder %d, want 2 1", v.calls, e.calls)
	}
	canonical, err := wantNotInCatalog(t).Canonical()
	if err != nil {
		t.Fatal(err)
	}
	if e.role != RoleQuery || e.text != canonical {
		t.Fatalf("embedded %q with role %d, want canonical form with RoleQuery", e.text, e.role)
	}
}

func TestLookupNone(t *testing.T) {
	s, _ := newTestStore(t)
	ctx := context.Background()
	keys := seedCandidates(t, s)

	v := &fakeVerifier{}
	got, err := s.Lookup(ctx, &fakeEmbedder{vec: vec(1, 0, 0)}, v, wantNotInCatalog(t))
	if err != nil {
		t.Fatal(err)
	}
	if got.Outcome != OutcomeNone || got.Key != (contract.IntentKey{}) {
		t.Fatalf("got %+v, want none", got)
	}
	if !reflect.DeepEqual(got.Considered, keys) {
		t.Fatalf("considered = %v, want %v", got.Considered, keys)
	}
	if v.calls != 3 {
		t.Fatalf("verifier calls = %d, want 3", v.calls)
	}
}

func TestLookupNoneOnEmptyCatalog(t *testing.T) {
	s, _ := newTestStore(t)
	got, err := s.Lookup(context.Background(), &fakeEmbedder{vec: vec(1)}, &fakeVerifier{}, wantNotInCatalog(t))
	if err != nil {
		t.Fatal(err)
	}
	if got.Outcome != OutcomeNone || len(got.Considered) != 0 {
		t.Fatalf("got %+v, want none with nothing considered", got)
	}
}

func TestLookupErrors(t *testing.T) {
	errBoom := errors.New("boom")
	tests := []struct {
		name    string
		e       Embedder
		v       Verifier
		want    func(t *testing.T) contract.Contract
		wantErr error // nil means any non-nil error
	}{
		{"embedder error", &fakeEmbedder{err: errBoom}, &fakeVerifier{}, wantNotInCatalog, errBoom},
		{"verifier error", &fakeEmbedder{vec: vec(1, 0, 0)}, &fakeVerifier{err: errBoom}, wantNotInCatalog, errBoom},
		{"bad embedding length", &fakeEmbedder{vec: []float32{1}}, &fakeVerifier{}, wantNotInCatalog, nil},
		{"invalid contract", &fakeEmbedder{}, &fakeVerifier{}, func(*testing.T) contract.Contract { return contract.Contract{} }, nil},
		{"nil embedder", nil, &fakeVerifier{}, wantNotInCatalog, nil},
		{"nil verifier", &fakeEmbedder{vec: vec(1, 0, 0)}, nil, wantNotInCatalog, nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s, _ := newTestStore(t)
			seedCandidates(t, s)
			got, err := s.Lookup(context.Background(), tc.e, tc.v, tc.want(t))
			if err == nil {
				t.Fatalf("err = nil, result %+v", got)
			}
			if tc.wantErr != nil && !errors.Is(err, tc.wantErr) {
				t.Fatalf("err = %v, want wrapping %v", err, tc.wantErr)
			}
		})
	}
}

func TestLookupRejectsBadModelBeforeDB(t *testing.T) {
	s := NewStore(nil) // a nil pool panics if touched
	for _, m := range []string{"Upper", "has space", "-lead", strings.Repeat("a", 65)} {
		e := &fakeEmbedder{model: m, vec: vec(1)}
		if _, err := s.Lookup(context.Background(), e, &fakeVerifier{}, wantNotInCatalog(t)); err == nil {
			t.Fatalf("model %q: expected error", m)
		}
		if e.calls != 0 {
			t.Fatalf("model %q: embedder called", m)
		}
	}
	if _, err := s.Lookup(context.Background(), emptyModelEmbedder{}, &fakeVerifier{}, wantNotInCatalog(t)); err == nil {
		t.Fatal("empty model: expected error")
	}
}

func TestLookupBadModelBeatsExactHit(t *testing.T) {
	s, _ := newTestStore(t)
	ctx := context.Background()
	want := loadFixture(t, "retry_a.json")
	if _, _, err := s.Put(ctx, want); err != nil {
		t.Fatal(err)
	}
	e := &fakeEmbedder{model: "Bad Model", vec: vec(1)}
	res, err := s.Lookup(ctx, e, &fakeVerifier{}, want)
	if err == nil || !strings.Contains(err.Error(), "lookup embedder") {
		t.Fatalf("got %+v, %v; want a lookup embedder error", res, err)
	}
	if res.Outcome != 0 {
		t.Fatalf("outcome %v on error, want zero", res.Outcome)
	}
}

type emptyModelEmbedder struct{}

func (emptyModelEmbedder) Model() string { return "" }
func (emptyModelEmbedder) Embed(context.Context, string, Role) ([]float32, error) {
	return vec(1), nil
}

func TestOutcomeString(t *testing.T) {
	for o, s := range map[Outcome]string{OutcomeExact: "exact", OutcomeVerified: "verified", OutcomeNone: "none"} {
		if o.String() != s {
			t.Errorf("%d.String() = %q, want %q", int(o), o.String(), s)
		}
	}
}

type hookVerifier func(ctx context.Context) (bool, error)

func (h hookVerifier) Verify(ctx context.Context, _, _ contract.Contract) (bool, error) {
	return h(ctx)
}

func TestLookupCandidateVanishingIsNotNotFound(t *testing.T) {
	s, pool := newTestStore(t)
	ctx := context.Background()
	keys := seedCandidates(t, s)
	v := hookVerifier(func(ctx context.Context) (bool, error) {
		for _, q := range []string{
			`delete from renderings where intent_hash = $1`,
			`delete from test_vectors where intent_hash = $1`,
			`delete from functions where intent_hash = $1`,
		} {
			if _, err := pool.Exec(ctx, q, keys[1].Hash); err != nil {
				return false, err
			}
		}
		return false, nil
	})
	_, err := s.Lookup(ctx, &fakeEmbedder{vec: vec(1, 0, 0)}, v, wantNotInCatalog(t))
	if !errors.Is(err, ErrMatchedMissing) || errors.Is(err, ErrNotFound) {
		t.Fatalf("err = %v, want ErrMatchedMissing and not ErrNotFound", err)
	}
}
