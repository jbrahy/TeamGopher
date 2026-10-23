package main

import (
	"bytes"
	"strings"
	"testing"
)

func TestRun(t *testing.T) {
	tests := []struct {
		name       string
		args       []string
		wantCode   int
		wantOut    string
		wantErrSub string
	}{
		{"success", []string{"key", "../../contract/testdata/retry_a.json"}, 0, "http/request/retry@", ""},
		{"no args", nil, 2, "", "usage: burrow key <contract.json>"},
		{"unknown subcommand", []string{"nope", "x"}, 2, "", "usage: burrow key <contract.json>"},
		{"missing file arg", []string{"key"}, 2, "", "usage: burrow key <contract.json>"},
		{"nonexistent file", []string{"key", "does-not-exist.json"}, 1, "", "burrow: "},
		{"invalid file", []string{"key", "main_test.go"}, 1, "", "burrow: "},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var out, errb bytes.Buffer
			code := run(tt.args, &out, &errb)
			if code != tt.wantCode {
				t.Fatalf("exit code = %d, want %d (stderr %q)", code, tt.wantCode, errb.String())
			}
			if !strings.HasPrefix(out.String(), tt.wantOut) {
				t.Errorf("stdout = %q, want prefix %q", out.String(), tt.wantOut)
			}
			if tt.wantCode != 0 && out.Len() != 0 {
				t.Errorf("stdout = %q, want empty on failure", out.String())
			}
			if !strings.Contains(errb.String(), tt.wantErrSub) {
				t.Errorf("stderr = %q, want substring %q", errb.String(), tt.wantErrSub)
			}
		})
	}
}
