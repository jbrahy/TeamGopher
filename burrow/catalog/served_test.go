package catalog

import (
	"context"
	"errors"
	"testing"
)

// modelVerified stores an unconfirmed model suite and a verified go v1
// rendering against it.
func modelVerified(t *testing.T, s *Store, hash string) {
	t.Helper()
	if ins, err := s.PutModelVectors(context.Background(), hash, namedSuite("m"), "qwen/p1"); err != nil || !ins {
		t.Fatalf("put model vectors: %v %v", ins, err)
	}
	markVerified(t, s, hash)
}

func confirmModel(t *testing.T, s *Store, hash string) {
	t.Helper()
	if _, err := s.ConfirmVectors(context.Background(), hash, digestOf(t, s, hash), "http"); err != nil {
		t.Fatal(err)
	}
}

func TestVerifiedBodyHidesUnconfirmedModel(t *testing.T) {
	s, hash := storeWithFunction(t)
	ctx := context.Background()
	modelVerified(t, s, hash)
	if _, err := s.VerifiedBody(ctx, hash, "go"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unconfirmed model suite served: %v", err)
	}
	confirmModel(t, s, hash)
	r, err := s.VerifiedBody(ctx, hash, "go")
	if err != nil || r.Version != 1 {
		t.Fatalf("after confirm: %+v %v", r, err)
	}
}

func TestVerifiedBodyCallerUnchanged(t *testing.T) {
	s, hash := storeWithFunction(t)
	markVerified(t, s, hash)
	r, err := s.VerifiedBody(context.Background(), hash, "go")
	if err != nil || r.Version != 1 || r.Status != "verified" {
		t.Fatalf("caller suite: %+v %v", r, err)
	}
}

func TestHasServedGate(t *testing.T) {
	s, hash := storeWithFunction(t)
	ctx := context.Background()
	if has, err := s.HasServed(ctx, hash); err != nil || has {
		t.Fatalf("no rendering: %v %v", has, err)
	}
	modelVerified(t, s, hash)
	if has, err := s.HasServed(ctx, hash); err != nil || has {
		t.Fatalf("unconfirmed: %v %v", has, err)
	}
	if has, err := s.HasVerified(ctx, hash); err != nil || !has {
		t.Fatalf("HasVerified must stay ungated: %v %v", has, err)
	}
	confirmModel(t, s, hash)
	if has, err := s.HasServed(ctx, hash); err != nil || !has {
		t.Fatalf("confirmed: %v %v", has, err)
	}
	if _, err := s.HasServed(ctx, "bad"); err == nil {
		t.Fatal("bad hash accepted")
	}
}

func TestPendingBody(t *testing.T) {
	s, hash := storeWithFunction(t)
	ctx := context.Background()
	if _, err := s.PendingBody(ctx, hash, "go"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("nothing stored: %v", err)
	}
	modelVerified(t, s, hash)
	r, err := s.PendingBody(ctx, hash, "go")
	if err != nil || r.Version != 1 || r.Body != "package x" {
		t.Fatalf("unconfirmed: %+v %v", r, err)
	}
	if _, err := s.PendingBody(ctx, hash, "rust"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("other lang: %v", err)
	}
	if _, err := s.PendingBody(ctx, "bad", "go"); err == nil {
		t.Fatal("bad hash accepted")
	}
	if _, err := s.PendingBody(ctx, hash, "Bad Lang"); err == nil {
		t.Fatal("bad lang accepted")
	}
	confirmModel(t, s, hash)
	if _, err := s.PendingBody(ctx, hash, "go"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("after confirm: %v", err)
	}
	s2, hash2 := storeWithFunction(t)
	markVerified(t, s2, hash2)
	if _, err := s2.PendingBody(ctx, hash2, "go"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("caller suite: %v", err)
	}
}

func TestNearestSkipsUnconfirmed(t *testing.T) {
	s, hash := storeWithFunction(t)
	ctx := context.Background()
	modelVerified(t, s, hash)
	if err := s.SetEmbedding(ctx, hash, vec(1, 0, 0), fakeModel); err != nil {
		t.Fatal(err)
	}
	got, err := s.Nearest(ctx, vec(1, 0, 0), 10, fakeModel)
	if err != nil || len(got) != 0 {
		t.Fatalf("unconfirmed returned: %v %v", got, err)
	}
	confirmModel(t, s, hash)
	got, err = s.Nearest(ctx, vec(1, 0, 0), 10, fakeModel)
	if err != nil || len(got) != 1 || got[0].Key.Hash != hash {
		t.Fatalf("confirmed: %v %v", got, err)
	}
}

func TestNeedsEmbeddingSkipsUnconfirmed(t *testing.T) {
	s, hash := storeWithFunction(t)
	ctx := context.Background()
	modelVerified(t, s, hash)
	got, err := s.NeedsEmbedding(ctx, "fake-a")
	if err != nil || len(got) != 0 {
		t.Fatalf("unconfirmed listed: %v %v", got, err)
	}
	confirmModel(t, s, hash)
	got, err = s.NeedsEmbedding(ctx, "fake-a")
	if err != nil || len(got) != 1 || got[0] != hash {
		t.Fatalf("confirmed: %v %v", got, err)
	}
}

func TestRetiredNeverServed(t *testing.T) {
	s, hash := storeWithFunction(t)
	ctx := context.Background()
	modelVerified(t, s, hash)
	if err := s.PutVectors(ctx, hash, namedSuite("caller")); err != nil {
		t.Fatal(err)
	}
	if _, err := s.VerifiedBody(ctx, hash, "go"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("retired v1 served after supersede: %v", err)
	}
	if has, err := s.HasServed(ctx, hash); err != nil || has {
		t.Fatalf("HasServed after supersede: %v %v", has, err)
	}
	if st := rendStatuses(t, s, hash); st[1] != "retired" {
		t.Fatalf("statuses = %v", st)
	}
}
