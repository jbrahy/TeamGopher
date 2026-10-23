package contract

import (
	"os"
	"regexp"
	"strings"
	"testing"
)

func loadFixture(t *testing.T, path string) Contract {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	c, err := Load(f)
	if err != nil {
		t.Fatalf("load %s: %v", path, err)
	}
	return c
}

func keyOf(t *testing.T, path string) IntentKey {
	t.Helper()
	c := loadFixture(t, path)
	k, err := c.Key()
	if err != nil {
		t.Fatalf("key %s: %v", path, err)
	}
	return k
}

func TestKey(t *testing.T) {
	a := keyOf(t, "testdata/retry_a.json")
	b := keyOf(t, "testdata/retry_b.json")
	c := keyOf(t, "testdata/retry_c.json")

	if a.Path != "http/request/retry" {
		t.Errorf("path = %q", a.Path)
	}
	if a != b {
		t.Errorf("a and b differ: %v vs %v", a, b)
	}
	if a.Hash == c.Hash {
		t.Error("a and c hashes are equal")
	}
	if a.Path != c.Path {
		t.Errorf("paths differ: %q vs %q", a.Path, c.Path)
	}
	if !regexp.MustCompile(`^[0-9a-f]{64}$`).MatchString(a.Hash) {
		t.Errorf("hash = %q", a.Hash)
	}
	if want := a.Path + "@" + a.Hash[:12]; a.String() != want {
		t.Errorf("String() = %q, want %q", a.String(), want)
	}
}

func TestKeyDifferentVerbChangesPath(t *testing.T) {
	c := loadFixture(t, "testdata/retry_a.json")
	c.Verb = "throttle"
	k, err := c.Key()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(k.Path, "/throttle") || k.Path == "http/request/retry" {
		t.Errorf("path = %q", k.Path)
	}
}

func TestKeyInvalid(t *testing.T) {
	if _, err := (Contract{}).Key(); err == nil {
		t.Error("expected error")
	}
}
