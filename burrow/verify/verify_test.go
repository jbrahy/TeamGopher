package verify

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/TeamGopher/burrow/catalog"
	"github.com/TeamGopher/burrow/contract"
	"github.com/TeamGopher/burrow/plugin"
	"github.com/TeamGopher/burrow/plugin/gocode"
	"github.com/TeamGopher/burrow/vector"
)

func raws(vals ...string) []json.RawMessage {
	var out []json.RawMessage
	for _, v := range vals {
		out = append(out, json.RawMessage(v))
	}
	return out
}

func TestCanonical(t *testing.T) {
	tests := []struct {
		name string
		a, b string
		same bool
	}{
		{"key order", `{"a":1,"b":[2,3]}`, `{"b":[2,3],"a":1}`, true},
		{"whitespace", `{"a": 1}`, `{"a":1}`, true},
		{"1 vs 1.0", `1`, `1.0`, true},
		{"1 vs 1e0", `1`, `1e0`, true},
		{"100 vs 1e2", `100`, `1e2`, true},
		{"different numbers", `1`, `2`, false},
		{"1e20 vs written out", `1e20`, `100000000000000000000`, true},
		{"1e21 vs written out", `1e21`, `1000000000000000000000`, true},
		{"1e+21 as Go prints it vs written out", `1e+21`, `1000000000000000000000`, true},
		{"1e20 float vs Go output", `1e20`, `100000000000000000000.0`, true},
		{"negative zero vs zero", `-0`, `0`, true},
		{"negative zero float vs zero", `-0.0`, `0`, true},
		{"0.0 vs 0", `0.0`, `0`, true},
		{"1.5 vs 1.50", `1.5`, `1.50`, true},
		{"3.0e-5 vs 0.00003", `3.0e-5`, `0.00003`, true},
		{"large exact integral float", `1e22`, `1` + strings.Repeat("0", 22), true},
		{"float 1e300 is its exact value, not 10^300", `1e300`, `1` + strings.Repeat("0", 300), false},
		{"1e20 not 1e21", `1e20`, `1e21`, false},
		{"0.5 formats", `0.5`, `5e-1`, true},
		{"big ints stay exact", `9007199254740993`, `9007199254740992`, false},
		{"string vs number", `"1"`, `1`, false},
		{"nested", `{"x":{"b":1.0,"a":[1]}}`, `{"x":{"a":[1],"b":1}}`, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a, err := Canonical(json.RawMessage(tt.a))
			if err != nil {
				t.Fatal(err)
			}
			b, err := Canonical(json.RawMessage(tt.b))
			if err != nil {
				t.Fatal(err)
			}
			if (a == b) != tt.same {
				t.Errorf("Canonical(%s)=%s Canonical(%s)=%s same=%v want %v", tt.a, a, tt.b, b, a == b, tt.same)
			}
		})
	}
	if _, err := Canonical(json.RawMessage(`{`)); err == nil {
		t.Error("want error for invalid json")
	}
}

func TestCompare(t *testing.T) {
	tests := []struct {
		name   string
		expect vector.Expect
		got    gocode.Result
		pass   bool
	}{
		{"output equal", vector.Expect{Output: raws(`true`)}, gocode.Result{Output: raws(`true`)}, true},
		{"output number format", vector.Expect{Output: raws(`{"a":1,"b":2}`)}, gocode.Result{Output: raws(`{"b":2.0,"a":1}`)}, true},
		{"output differs", vector.Expect{Output: raws(`true`)}, gocode.Result{Output: raws(`false`)}, false},
		{"output count differs", vector.Expect{Output: raws(`1`, `2`)}, gocode.Result{Output: raws(`1`)}, false},
		{"output vs failure", vector.Expect{Output: raws(`true`)}, gocode.Result{Failure: "invalid_input"}, false},
		{"failure equal", vector.Expect{Failure: "invalid_input"}, gocode.Result{Failure: "invalid_input"}, true},
		{"failure differs", vector.Expect{Failure: "invalid_input"}, gocode.Result{Failure: "other"}, false},
		{"failure expected got output", vector.Expect{Failure: "invalid_input"}, gocode.Result{Output: raws(`true`)}, false},
		{"error is a failure", vector.Expect{Output: raws(`true`)}, gocode.Result{Error: "boom"}, false},
		{"error against expected failure", vector.Expect{Failure: "invalid_input"}, gocode.Result{Error: "boom"}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			v := vector.Vector{Name: "n", Expect: tt.expect}
			f, err := compare(v, tt.got)
			if err != nil {
				t.Fatal(err)
			}
			if (f == nil) != tt.pass {
				t.Fatalf("failure = %+v, want pass=%v", f, tt.pass)
			}
			if f != nil && (f.Name != "n" || f.Expected == "" || f.Actual == "") {
				t.Errorf("incomplete failure %+v", f)
			}
		})
	}
	f, _ := compare(vector.Vector{Name: "n", Expect: vector.Expect{Output: raws(`true`)}}, gocode.Result{Error: "boom"})
	if f == nil || !strings.Contains(f.Actual, "boom") {
		t.Errorf("error text not recorded: %+v", f)
	}
}

func TestBehaviorHash(t *testing.T) {
	a := []gocode.Result{{Output: raws(`true`)}, {Failure: "invalid_input"}}
	b := []gocode.Result{{Output: raws(`true`)}, {Failure: "invalid_input"}}
	h1, err := behaviorHash(a)
	if err != nil {
		t.Fatal(err)
	}
	h2, _ := behaviorHash(b)
	if h1 != h2 || len(h1) != 64 {
		t.Errorf("hashes %q %q", h1, h2)
	}
	// Number formatting does not change the hash.
	h3, _ := behaviorHash([]gocode.Result{{Output: raws(`true`)}, {Failure: "invalid_input"}})
	if h3 != h1 {
		t.Error("same results hash differently")
	}
	n1, _ := behaviorHash([]gocode.Result{{Output: raws(`1`)}})
	n2, _ := behaviorHash([]gocode.Result{{Output: raws(`1.0`)}})
	if n1 != n2 {
		t.Error("number formatting changed the hash")
	}
	// Order and content matter.
	h4, _ := behaviorHash([]gocode.Result{{Failure: "invalid_input"}, {Output: raws(`true`)}})
	if h4 == h1 {
		t.Error("order does not matter")
	}
	h5, _ := behaviorHash([]gocode.Result{{Output: raws(`false`)}, {Failure: "invalid_input"}})
	if h5 == h1 {
		t.Error("content does not matter")
	}
}

func TestEvaluate(t *testing.T) {
	suite := vector.Suite{
		{Name: "one", Expect: vector.Expect{Output: raws(`true`)}},
		{Name: "two", Expect: vector.Expect{Failure: "invalid_input"}},
	}
	hash, fails, err := evaluate(suite, []gocode.Result{{Output: raws(`true`)}, {Failure: "invalid_input"}})
	if err != nil || len(fails) != 0 || len(hash) != 64 {
		t.Fatalf("hash=%q fails=%v err=%v", hash, fails, err)
	}
	_, fails, err = evaluate(suite, []gocode.Result{{Output: raws(`false`)}, {Failure: "invalid_input"}})
	if err != nil || len(fails) != 1 || fails[0].Name != "one" {
		t.Fatalf("fails=%v err=%v", fails, err)
	}
	if _, _, err := evaluate(suite, []gocode.Result{{Output: raws(`true`)}}); err == nil {
		t.Error("want error for result count mismatch")
	}
}

func TestBuildStdin(t *testing.T) {
	suite := vector.Suite{
		{Name: "one", Input: raws(`"a"`, `1`), Expect: vector.Expect{Output: raws(`true`)}},
	}
	b, err := buildStdin("abc", suite)
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != `{"nonce":"abc","vectors":[{"input":["a",1]}]}` {
		t.Errorf("stdin = %s", b)
	}
	if strings.Contains(string(b), "expect") || strings.Contains(string(b), "true") {
		t.Error("expectations leaked into stdin")
	}
}

func TestNewNonce(t *testing.T) {
	a, err := newNonce()
	if err != nil {
		t.Fatal(err)
	}
	b, _ := newNonce()
	if len(a) != 32 || a == b {
		t.Errorf("nonces %q %q", a, b)
	}
}

func TestFailuresError(t *testing.T) {
	long := strings.Repeat("é", 300)
	err := error(&Failures{Items: []VectorFailure{
		{Name: "v1", Expected: "output [true]", Actual: "output [false]"},
		{Name: "v2", Expected: long, Actual: "error: boom"},
	}})
	var f *Failures
	if !errors.As(err, &f) {
		t.Fatal("not *Failures")
	}
	msg := err.Error()
	for _, want := range []string{"2 vectors failed", "v1", "expected output [true]", "actual output [false]", "v2", "boom"} {
		if !strings.Contains(msg, want) {
			t.Errorf("message missing %q: %s", want, msg)
		}
	}
	if !utf8.ValidString(msg) {
		t.Error("message is not valid utf-8")
	}
	if strings.Contains(msg, long) {
		t.Error("long text not capped")
	}
}

func TestCap(t *testing.T) {
	if got := capText("short"); got != "short" {
		t.Errorf("got %q", got)
	}
	got := capText(strings.Repeat("a", 500))
	if len(got) > maxText+3 || !strings.HasSuffix(got, "...") {
		t.Errorf("len %d: %q", len(got), got)
	}
	got = capText(strings.Repeat("é", 300))
	if !utf8.ValidString(got) {
		t.Error("split a rune")
	}
}

func TestCanonicalNumberForms(t *testing.T) {
	tests := map[string]string{
		`1e20`:                   `100000000000000000000`,
		`100000000000000000000`:  `100000000000000000000`,
		`1e21`:                   `1000000000000000000000`,
		`1e+21`:                  `1000000000000000000000`,
		`1000000000000000000000`: `1000000000000000000000`,
		`-0`:                     `0`,
		`0`:                      `0`,
		`0.0`:                    `0`,
		`-0.0`:                   `0`,
		`1.5`:                    `1.5`,
		`1.50`:                   `1.5`,
		`3.0e-5`:                 `3e-05`,
		`-2e22`:                  `-20000000000000000000000`,
		`9007199254740993`:       `9007199254740993`,
	}
	for in, want := range tests {
		got, err := Canonical(json.RawMessage(in))
		if err != nil {
			t.Fatalf("%s: %v", in, err)
		}
		if got != want {
			t.Errorf("canonical(%s) = %s, want %s", in, got, want)
		}
	}
}

func TestBehaviorHashHMACExpectations(t *testing.T) {
	for _, tc := range []struct{ dir, prefix string }{
		{"hmac", "e85f251f9958"},
		{"trim", "fe415bcae6e6"},
	} {
		t.Run(tc.dir, func(t *testing.T) {
			f, err := os.Open(filepath.Join(examplesDir(), tc.dir, "vectors.json"))
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			suite, err := vector.Load(f)
			if err != nil {
				t.Fatal(err)
			}
			var results []gocode.Result
			for _, v := range suite {
				results = append(results, gocode.Result{Output: v.Expect.Output, Failure: v.Expect.Failure})
			}
			got, err := behaviorHash(results)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.HasPrefix(got, tc.prefix) {
				t.Fatalf("hash %s, want prefix %s", got[:12], tc.prefix)
			}
		})
	}
}

func TestDecideBehaviorMismatch(t *testing.T) {
	fail := []VectorFailure{{Name: "v"}}
	cases := []struct {
		name, behavior, expect string
		fails                  []VectorFailure
		status                 string
		err                    error
	}{
		{"equal", "aa", "aa", nil, "verified", nil},
		{"empty expect", "aa", "", nil, "verified", nil},
		{"differs", "aa", "bb", nil, "candidate", ErrBehaviorMismatch},
		{"fails win", "aa", "bb", fail, "candidate", nil},
		{"fails no expect", "aa", "", fail, "candidate", nil},
	}
	for _, c := range cases {
		status, err := decide(c.behavior, c.expect, c.fails)
		if status != c.status || !errors.Is(err, c.err) {
			t.Errorf("%s: status %q err %v", c.name, status, err)
		}
	}
}

func TestBuildProjectWithHelpers(t *testing.T) {
	c := contract.Contract{Verb: "Convert", Object: "String.Root", Inputs: []contract.Param{{Name: "text", Type: "string"}},
		Outputs: []string{"string"}}
	hash := strings.Repeat("a", 64)
	body := []byte("package main\n\nimport h \"burrowfn/h/" + hash + "\"\n\nfunc Run(in In) (Out, error) {\n\to, err := h.Run(h.In{Text: in.Text})\n\treturn Out{R0: o.R0}, err\n}\n")
	hbody := []byte("package main\n\nfunc Run(in In) (Out, error) { return Out{R0: in.Text}, nil }\n")
	opt := Options{Helpers: []gocode.HelperSource{{Hash: hash, Contract: c, Body: hbody}}, Pins: []catalog.HelperPin{{Hash: hash}}}
	proj, err := buildProject(gocode.Lang{}, c, body, opt)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := proj.Files["h/"+hash+"/body.go"]; !ok {
		t.Fatalf("project lacks the helper body: %v", proj.Files)
	}
	// a plain body takes the Lang path, where a helper import is refused
	if _, err := buildProject(gocode.Lang{}, c, body, Options{}); !errors.Is(err, plugin.ErrInput) {
		t.Fatalf("plain build of a helper import: %v", err)
	}
	// helpers are Go only
	if _, err := buildProject(namedLang{"python"}, c, body, opt); !errors.Is(err, plugin.ErrInput) {
		t.Fatalf("non-go build with helpers: %v", err)
	}
}

type namedLang struct{ name string }

func (n namedLang) Name() string                                { return n.name }
func (namedLang) BodyFile() string                              { return "body" }
func (namedLang) Lint([]byte) error                             { return nil }
func (namedLang) Spec() plugin.RunSpec                          { return plugin.RunSpec{} }
func (namedLang) Conventions(contract.Contract) (string, error) { return "", nil }
func (namedLang) Generate(contract.Contract, []byte) (plugin.Project, error) {
	return plugin.Project{}, nil
}
