package plugin

import (
	"errors"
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
