package plugin

import (
	"errors"
	"strings"
	"testing"
)

func TestInputErrorMatches(t *testing.T) {
	base := errors.New("boom")
	body := InputError(base, false)
	if !errors.Is(body, ErrInput) || errors.Is(body, ErrContract) || !errors.Is(body, base) {
		t.Fatalf("body error matches wrong: %v", body)
	}
	con := InputError(base, true)
	if !errors.Is(con, ErrInput) || !errors.Is(con, ErrContract) || !errors.Is(con, base) {
		t.Fatalf("contract error matches wrong: %v", con)
	}
	if body.Error() != "boom" {
		t.Fatalf("text %q", body.Error())
	}
	if ErrInput.Error() != "invalid generator input" || ErrContract.Error() != "invalid contract for generator" {
		t.Fatal("sentinel text changed")
	}
}

func TestValidProjectPath(t *testing.T) {
	h64 := strings.Repeat("a", 64)
	for _, p := range []string{"main.go", "go.mod", "h/" + h64 + "/body.go", "h/" + h64 + "/types.go"} {
		if !ValidProjectPath(p) {
			t.Errorf("%q refused", p)
		}
	}
	for _, p := range []string{"", ".", "h/" + h64 + "/x/body.go", "h/../main.go", "h/" + h64[:63] + "/body.go",
		"H/" + h64 + "/body.go", "/abs.go", "h/" + h64 + "/body.txt", "h/" + h64 + "/body.go\x00", "a\x00b.go",
		"a/b.go", "a\\b.go", "..", "x..y.go", "h/" + strings.Repeat("A", 64) + "/body.go", "h/" + h64 + "/.go",
		"h/" + h64 + "/../body.go", "h/" + h64 + "/", "h/" + h64 + "/a\\b.go",
		"h", "h/" + h64 + "/main.go", "h/" + h64 + "/x.go", "h/" + h64 + "/body_test.go"} {
		if ValidProjectPath(p) {
			t.Errorf("%q accepted", p)
		}
	}
}
