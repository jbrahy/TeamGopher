package catalog

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func TestParseRef(t *testing.T) {
	full := strings.Repeat("ab", 32)
	tests := []struct {
		name       string
		ref        string
		wantFull   bool
		wantPath   string
		wantPrefix string
		wantErr    bool
	}{
		{"full hash", full, true, "", "", false},
		{"path and 12 hex", "http/request/retry@2199fcd9ca20", false, "http/request/retry", "2199fcd9ca20", false},
		{"path and full hash", "a/b@" + full, false, "a/b", full, false},
		{"empty", "", false, "", "", true},
		{"short prefix", "a/b@2199fcd9ca2", false, "", "", true},
		{"uppercase prefix", "a/b@2199FCD9CA20", false, "", "", true},
		{"uppercase full", strings.ToUpper(full), false, "", "", true},
		{"non hex prefix", "a/b@2199fcd9ca2g", false, "", "", true},
		{"no path", "@2199fcd9ca20", false, "", "", true},
		{"no at", "retry", false, "", "", true},
		{"prefix too long", "a/b@" + full + "0", false, "", "", true},
		{"wildcard", "a/b@2199fcd9ca2%", false, "", "", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			isFull, path, prefix, err := parseRef(tt.ref)
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tt.wantErr)
			}
			if err != nil {
				return
			}
			if isFull != tt.wantFull || path != tt.wantPath || prefix != tt.wantPrefix {
				t.Errorf("got (%v, %q, %q), want (%v, %q, %q)", isFull, path, prefix, tt.wantFull, tt.wantPath, tt.wantPrefix)
			}
		})
	}
}

func TestResolveKeyInvalidBeforeDB(t *testing.T) {
	s := &Store{} // nil pool: touching the DB would panic
	if _, err := s.ResolveKey(context.Background(), "nope"); err == nil {
		t.Fatal("want error")
	}
}

func TestResolveKey(t *testing.T) {
	s, _ := newTestStore(t)
	ctx := context.Background()
	key, _, err := s.Put(ctx, loadFixture(t, "retry_a.json"))
	if err != nil {
		t.Fatal(err)
	}

	for _, ref := range []string{key.Hash, key.String(), key.Path + "@" + key.Hash} {
		got, err := s.ResolveKey(ctx, ref)
		if err != nil || got != key.Hash {
			t.Errorf("ResolveKey(%q) = %q, %v; want %q", ref, got, err, key.Hash)
		}
	}

	for _, ref := range []string{
		strings.Repeat("0", 64),
		key.Path + "@" + strings.Repeat("0", 12),
		"other/path@" + key.Hash[:12],
	} {
		if _, err := s.ResolveKey(ctx, ref); !errors.Is(err, ErrNotFound) {
			t.Errorf("ResolveKey(%q) err = %v, want ErrNotFound", ref, err)
		}
	}
}

func TestResolveKeyAmbiguous(t *testing.T) {
	s, pool := newTestStore(t)
	ctx := context.Background()
	hashA := "aaaaaaaaaaaa" + strings.Repeat("0", 52)
	hashB := "aaaaaaaaaaaa" + strings.Repeat("1", 52)
	for _, h := range []string{hashA, hashB} {
		if _, err := pool.Exec(ctx,
			`insert into functions (intent_hash, intent_path, canonical, contract) values ($1, 'x/y/z', 'c', '{}')`, h); err != nil {
			t.Fatal(err)
		}
	}
	_, err := s.ResolveKey(ctx, "x/y/z@aaaaaaaaaaaa")
	if !errors.Is(err, ErrAmbiguousKey) || errors.Is(err, ErrNotFound) {
		t.Fatalf("err = %v, want ErrAmbiguousKey", err)
	}
	got, err := s.ResolveKey(ctx, "x/y/z@aaaaaaaaaaaa0")
	if err != nil || got != hashA {
		t.Fatalf("got %q, %v; want %q", got, err, hashA)
	}
}
