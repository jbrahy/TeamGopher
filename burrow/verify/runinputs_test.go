package verify

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"testing"

	"github.com/TeamGopher/burrow/plugin"
	"github.com/TeamGopher/burrow/plugin/gocode"
)

// scriptedRunner records stdin and answers with a canned results body; %s in
// reply is the request nonce unless nonce is set.
type scriptedRunner struct {
	stdin   []byte
	nonce   string
	results string
}

func (s *scriptedRunner) RunSpec(_ context.Context, _ plugin.RunSpec, _ plugin.Project, stdin []byte) ([]byte, error) {
	s.stdin = stdin
	var req struct {
		Nonce string `json:"nonce"`
	}
	if err := json.Unmarshal(stdin, &req); err != nil {
		return nil, err
	}
	n := req.Nonce
	if s.nonce != "" {
		n = s.nonce
	}
	return []byte(fmt.Sprintf(`{"nonce":%q,"results":%s}`, n, s.results)), nil
}

func raw(vals ...string) []json.RawMessage {
	var out []json.RawMessage
	for _, v := range vals {
		out = append(out, json.RawMessage(v))
	}
	return out
}

func TestRunInputsOrderAndNonce(t *testing.T) {
	r := &scriptedRunner{results: `[{"output":[1]},{"failure":"bad"},{"error":"boom"}]`}
	inputs := [][]json.RawMessage{raw(`"a"`, `1`), raw(`"b"`, `2`), raw(`"c"`, `3`)}
	res, err := RunInputs(context.Background(), r, gocode.Lang{}, plugin.Project{}, inputs)
	if err != nil {
		t.Fatal(err)
	}
	if len(res) != 3 || string(res[0].Output[0]) != "1" || res[1].Failure != "bad" || res[2].Error != "boom" {
		t.Fatalf("results out of order: %+v", res)
	}
	var req map[string]json.RawMessage
	if err := json.Unmarshal(r.stdin, &req); err != nil {
		t.Fatal(err)
	}
	if len(req) != 2 {
		t.Fatalf("stdin carries more than nonce and vectors: %s", r.stdin)
	}
	var nonce string
	_ = json.Unmarshal(req["nonce"], &nonce)
	if !regexp.MustCompile(`^[0-9a-f]{32}$`).MatchString(nonce) {
		t.Fatalf("nonce %q is not 32 hex", nonce)
	}
	want := `[{"input":["a",1]},{"input":["b",2]},{"input":["c",3]}]`
	if string(req["vectors"]) != want {
		t.Fatalf("vectors %s, want %s", req["vectors"], want)
	}
	// a second run uses a fresh nonce
	first := nonce
	if _, err := RunInputs(context.Background(), r, gocode.Lang{}, plugin.Project{}, inputs); err != nil {
		t.Fatal(err)
	}
	_ = json.Unmarshal(r.stdin, &req)
	_ = json.Unmarshal(req["nonce"], &nonce)
	if nonce == first {
		t.Fatal("nonce reused")
	}
}

func TestRunInputsParseError(t *testing.T) {
	r := &scriptedRunner{nonce: strings.Repeat("0", 32), results: `[]`}
	_, err := RunInputs(context.Background(), r, gocode.Lang{}, plugin.Project{}, [][]json.RawMessage{raw(`1`)})
	if err == nil || !strings.Contains(err.Error(), "nonce") {
		t.Fatalf("want nonce error, got %v", err)
	}
}

func TestDescribeForms(t *testing.T) {
	cases := []struct {
		r    gocode.Result
		want string
	}{
		{gocode.Result{Error: "x"}, "error: x"},
		{gocode.Result{Failure: "k"}, "failure k"},
		{gocode.Result{Output: raw(`1`, `"a"`)}, `output [1,"a"]`},
		{gocode.Result{}, "output []"},
	}
	for _, c := range cases {
		got, err := Describe(c.r)
		if err != nil || got != c.want {
			t.Fatalf("Describe(%+v) = %q, %v; want %q", c.r, got, err, c.want)
		}
	}
	eq := func(a, b gocode.Result) {
		t.Helper()
		da, _ := Describe(a)
		db, _ := Describe(b)
		if da != db {
			t.Fatalf("%q != %q", da, db)
		}
	}
	eq(gocode.Result{Output: raw(`1.0`)}, gocode.Result{Output: raw(`1`)})
	eq(gocode.Result{Output: raw(`-0`)}, gocode.Result{Output: raw(`0`)})
	a, _ := Describe(gocode.Result{Output: raw(`1`)})
	b, _ := Describe(gocode.Result{Output: raw(`2`)})
	if a == b {
		t.Fatal("different outputs describe equal")
	}
}
