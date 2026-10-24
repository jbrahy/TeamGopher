package gocode

import (
	"strings"
	"testing"
)

func TestParseResults(t *testing.T) {
	const doc = `{"nonce":"n1","results":[{"output":[true]},{"failure":"bad"},{"error":"x"}]}`
	got, err := ParseResults([]byte(doc+"\n"), "n1")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 || string(got[0].Output[0]) != "true" || got[1].Failure != "bad" || got[2].Error != "x" {
		t.Fatalf("got %+v", got)
	}
	tests := []struct{ name, in, nonce, want string }{
		{"wrong nonce", doc, "n2", "nonce mismatch"},
		{"empty nonce", `{"nonce":"","results":[]}`, "", "nonce mismatch"},
		{"trailing data", doc + "\nhello", "n1", "trailing data"},
		{"two documents", doc + "\n" + doc, "n1", "trailing data"},
		{"leading text", "hello\n" + doc, "n1", "decode harness output"},
		{"empty", "", "n1", "empty"},
		{"whitespace", " \n", "n1", "empty"},
		{"bom", "\ufeff" + doc, "n1", "decode harness output"},
		{"null results", `{"nonce":"n1","results":null}`, "n1", "no results"},
		{"no results", `{"nonce":"n1"}`, "n1", "no results"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParseResults([]byte(tc.in), tc.nonce)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want containing %q", err, tc.want)
			}
		})
	}
}
