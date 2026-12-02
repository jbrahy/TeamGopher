package seed

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeFile(t *testing.T, dir, name, content string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func good(t *testing.T) Entry {
	t.Helper()
	cat, err := LoadCatalog("testdata/good/catalog.json")
	if err != nil {
		t.Fatal(err)
	}
	es, err := LoadEntries("testdata/good", cat, "")
	if err != nil || len(es) != 1 {
		t.Fatalf("entries %d err %v", len(es), err)
	}
	return es[0]
}

func goodCatalog(t *testing.T) Catalog {
	t.Helper()
	cat, err := LoadCatalog("testdata/good/catalog.json")
	if err != nil {
		t.Fatal(err)
	}
	return cat
}

func mustFail(t *testing.T, errs []error, want string) {
	t.Helper()
	for _, e := range errs {
		if strings.Contains(e.Error(), want) {
			return
		}
	}
	t.Errorf("no error containing %q in %v", want, errs)
}

func TestGoodFixturePasses(t *testing.T) {
	if errs := CheckCatalog(goodCatalog(t)); len(errs) != 0 {
		t.Fatalf("catalog: %v", errs)
	}
	if errs := Check(good(t), true); len(errs) != 0 {
		t.Fatalf("entry: %v", errs)
	}
}

func TestLoadCatalogStrict(t *testing.T) {
	dir := t.TempDir()
	base := `{"version":1,"functions":[]}`
	cases := map[string]string{
		"unknown field": `{"version":1,"functions":[],"extra":1}`,
		"trailing data": base + ` {}`,
		"version 2":     `{"version":2,"functions":[]}`,
		"unknown row":   `{"version":1,"functions":[{"path":"a","bogus":1}]}`,
	}
	for name, body := range cases {
		if _, err := LoadCatalog(writeFile(t, dir, strings.ReplaceAll(name, " ", "_")+".json", body)); err == nil {
			t.Errorf("%s: want error", name)
		}
	}
	if _, err := LoadCatalog(writeFile(t, dir, "ok.json", base)); err != nil {
		t.Errorf("valid: %v", err)
	}
	if _, err := LoadCatalog(filepath.Join(dir, "missing.json")); err == nil {
		t.Error("missing file: want error")
	}
}

func row(path, verb, object string) Function {
	return Function{Path: path, Verb: verb, Object: object, Inputs: []Input{{Name: "text", Type: "string"}},
		Outputs: []string{"string"}, Failures: []string{}, Spec: "does a thing", Batch: 1, Tier: "sonnet"}
}

func TestCheckCatalogVocabulary(t *testing.T) {
	ok := row("string/snakecase/convert", "Convert", "String.SnakeCase")
	if errs := CheckCatalog(Catalog{Version: 1, Functions: []Function{ok}}); len(errs) != 0 {
		t.Fatalf("baseline: %v", errs)
	}
	with := func(mod func(f *Function)) []error {
		f := ok
		f.Inputs = append([]Input(nil), ok.Inputs...)
		mod(&f)
		return CheckCatalog(Catalog{Version: 1, Functions: []Function{f}})
	}
	mustFail(t, with(func(f *Function) { f.Verb = "Encode"; f.Path = "string/snakecase/encode" }), "verb")
	mustFail(t, with(func(f *Function) { f.Verb = "Add"; f.Path = "string/snakecase/add" }), "verb")
	mustFail(t, with(func(f *Function) { f.Verb = "Frobnicate"; f.Path = "string/snakecase/frobnicate" }), "verb")
	mustFail(t, with(func(f *Function) { f.Object = "String"; f.Path = "string/convert" }), "object")
	mustFail(t, with(func(f *Function) { f.Object = "A.B.C"; f.Path = "a/b/c/convert" }), "object")
	mustFail(t, with(func(f *Function) { f.Object = "Foo.Bar"; f.Path = "foo/bar/convert" }), "domain")
	mustFail(t, with(func(f *Function) { f.Inputs[0].Name = "camelCase" }), "snake_case")
	mustFail(t, with(func(f *Function) { f.Failures = []string{"timeout"} }), "failure")
	mustFail(t, with(func(f *Function) { f.Path = "string/other/convert" }), "path")
	mustFail(t, with(func(f *Function) { f.Batch = 49 }), "batch")
	mustFail(t, with(func(f *Function) { f.Batch = 0 }), "batch")
	mustFail(t, with(func(f *Function) { f.Tier = "haiku" }), "tier")
	mustFail(t, with(func(f *Function) { f.Spec = "" }), "spec")
	mustFail(t, with(func(f *Function) { f.Spec = "a \u2014 b" }), "em dash")
	mustFail(t, CheckCatalog(Catalog{Version: 2}), "version")

	dup := CheckCatalog(Catalog{Version: 1, Functions: []Function{ok, ok}})
	mustFail(t, dup, "duplicate")

	var cal []Function
	for i := 0; i < 4; i++ {
		f := ok
		f.Path = fmt.Sprintf("string/kebab%d/convert", i)
		f.Object = fmt.Sprintf("String.Kebab%d", i)
		f.Calibration = true
		cal = append(cal, f)
	}
	mustFail(t, CheckCatalog(Catalog{Version: 1, Functions: cal}), "calibration")
	if errs := CheckCatalog(Catalog{Version: 1, Functions: cal[:3]}); len(errs) != 0 {
		t.Errorf("3 calibration rows: %v", errs)
	}
}

func TestCheckContractMatchesCatalog(t *testing.T) {
	// A fixture with two inputs and an output, so order and type changes are observable.
	e := good(t)
	e.Inputs = []Input{{Name: "text", Type: "string"}, {Name: "limit", Type: "int64"}}
	e.Failures = []string{"invalid_input"}
	e.Outputs = []string{"string"}
	e.Contract = []byte(`{"verb":"Count","object":"Text.Words","inputs":[{"name":"text","type":"string"},{"name":"limit","type":"int64"}],
	"outputs":["string"],"effects":[],"traits":["one","two"],"failures":["invalid_input"]}`)
	e.Vectors = nil
	if errs := Check(e, false); len(errs) != 0 {
		t.Fatalf("baseline: %v", errs)
	}
	variant := func(old, new string) []error {
		c := e
		c.Contract = []byte(strings.Replace(string(e.Contract), old, new, 1))
		if string(c.Contract) == string(e.Contract) {
			t.Fatalf("replace %q had no effect", old)
		}
		return Check(c, false)
	}
	mustFail(t, variant(`"name":"limit","type":"int64"`, `"name":"limit","type":"float64"`), "input")
	mustFail(t, variant(`[{"name":"text","type":"string"},{"name":"limit","type":"int64"}]`,
		`[{"name":"limit","type":"int64"},{"name":"text","type":"string"}]`), "input")
	mustFail(t, variant(`"outputs":["string"]`, `"outputs":["bytes"]`), "output")
	mustFail(t, variant(`"failures":["invalid_input"]`, `"failures":["invalid_input","other"]`), "failures")
	mustFail(t, variant(`"effects":[]`, `"effects":["clock"]`), "effects")
	mustFail(t, variant(`"traits":["one","two"]`, `"traits":["a","b","c","d","e","f"]`), "traits")
	mustFail(t, variant(`"traits":["one","two"]`, `"traits":[]`), "traits")
	mustFail(t, variant(`"traits":["one","two"]`, `"traits":["Upper case"]`), "lowercase")
	mustFail(t, variant(`"traits":["one","two"]`, `"traits":["one two three four five six seven eight nine"]`), "words")
	mustFail(t, variant(`"verb":"Count"`, `"verb":"Compute"`), "verb")
	mustFail(t, variant(`"object":"Text.Words"`, `"object":"Text.Other"`), "object")
	mustFail(t, variant(`"name":"limit"`, `"name":"max"`), "input")

	d := e
	d.Path = "text/other/count"
	mustFail(t, Check(d, false), "key path")

	bad := e
	bad.Contract = []byte(`{"verb":"Count"`)
	mustFail(t, Check(bad, false), "contract")
}

func TestCheckVectorRules(t *testing.T) {
	e := good(t)
	var vs []map[string]any
	if err := json.Unmarshal(e.Vectors, &vs); err != nil {
		t.Fatal(err)
	}
	mk := func(n int, cat string) []map[string]any {
		var out []map[string]any
		for i := 0; i < n; i++ {
			out = append(out, map[string]any{"name": fmt.Sprintf("v%d", i), "category": cat,
				"input": []any{"hé"}, "expect": map[string]any{"output": []any{1}}})
		}
		return out
	}
	enc := func(v []map[string]any) Entry {
		c := e
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		c.Vectors = b
		return c
	}
	five := mk(5, "happy")
	five[0]["category"] = "edge"
	mustFail(t, Check(enc(five), false), "vectors")
	thirtyOne := mk(31, "happy")
	thirtyOne[0]["category"] = "edge"
	mustFail(t, Check(enc(thirtyOne), false), "vectors")
	six := mk(6, "happy")
	mustFail(t, Check(enc(six), false), "edge")
	six[0]["category"] = "edge"
	if errs := Check(enc(six), false); len(errs) != 0 {
		t.Errorf("6 vectors with edge: %v", errs)
	}
	noHappy := mk(6, "edge")
	mustFail(t, Check(enc(noHappy), false), "happy")

	ascii := mk(6, "happy")
	ascii[0]["category"] = "edge"
	for _, v := range ascii {
		v["input"] = []any{"abc"}
	}
	mustFail(t, Check(enc(ascii), false), "non-ascii")

	reject := mk(6, "happy")
	reject[0]["category"] = "edge"
	reject[1]["expect"] = map[string]any{"output": []any{"not an int"}}
	mustFail(t, Check(enc(reject), false), "vectors")

	// Failures declared: need two failure vectors.
	f := enc(six)
	f.Failures = []string{"invalid_input"}
	f.Contract = []byte(strings.Replace(string(e.Contract), `"failures": []`, `"failures": ["invalid_input"]`, 1))
	fv := mk(7, "happy")
	fv[0]["category"] = "edge"
	fv[1] = map[string]any{"name": "f1", "category": "failure", "input": []any{"hé"}, "expect": map[string]any{"failure": "invalid_input"}}
	one := enc(fv)
	one.Failures, one.Contract = f.Failures, f.Contract
	mustFail(t, Check(one, false), "failure vectors")
	fv[2] = map[string]any{"name": "f2", "category": "failure", "input": []any{"hé"}, "expect": map[string]any{"failure": "invalid_input"}}
	two := enc(fv)
	two.Failures, two.Contract = f.Failures, f.Contract
	if errs := Check(two, false); len(errs) != 0 {
		t.Errorf("two failure vectors: %v", errs)
	}

	// Non-ASCII is not required when no input holds a string.
	n := good(t)
	n.Inputs = []Input{{Name: "n", Type: "int64"}}
	n.Contract = []byte(`{"verb":"Count","object":"Text.Words","inputs":[{"name":"n","type":"int64"}],"outputs":["int64"],"effects":[],"traits":["one"],"failures":[]}`)
	var iv []map[string]any
	for i := 0; i < 6; i++ {
		cat := "happy"
		if i == 0 {
			cat = "edge"
		}
		iv = append(iv, map[string]any{"name": fmt.Sprintf("n%d", i), "category": cat, "input": []any{i}, "expect": map[string]any{"output": []any{i}}})
	}
	b, _ := json.Marshal(iv)
	n.Vectors = b
	if errs := Check(n, false); len(errs) != 0 {
		t.Errorf("int-only: %v", errs)
	}

	// Nested string types count as string inputs.
	l := n
	l.Inputs = []Input{{Name: "items", Type: "list<string>"}}
	l.Contract = []byte(`{"verb":"Count","object":"Text.Words","inputs":[{"name":"items","type":"list<string>"}],"outputs":["int64"],"effects":[],"traits":["one"],"failures":[]}`)
	var lv []map[string]any
	for i := 0; i < 6; i++ {
		cat := "happy"
		if i == 0 {
			cat = "edge"
		}
		lv = append(lv, map[string]any{"name": fmt.Sprintf("l%d", i), "category": cat, "input": []any{[]any{"a"}}, "expect": map[string]any{"output": []any{1}}})
	}
	b, _ = json.Marshal(lv)
	l.Vectors = b
	mustFail(t, Check(l, false), "non-ascii")
}

func TestCheckBodyRules(t *testing.T) {
	e := good(t)
	if errs := Check(e, true); len(errs) != 0 {
		t.Fatalf("baseline: %v", errs)
	}
	withBody := func(b string) Entry { c := e; c.Body = []byte(b); return c }
	withMutant := func(m string) Entry { c := e; c.Mutant = []byte(m); return c }

	mustFail(t, Check(withBody("package main\n\nimport \"os\"\n\n// Run reads the environment.\nfunc Run(in In) (Out, error) {\n\t_ = os.Args\n\treturn Out{}, nil\n}\n"), true), "body")
	mustFail(t, Check(withBody("package main\n\nimport \"time\"\n\n// Run reads the clock.\nfunc Run(in In) (Out, error) {\n\t_ = time.Now()\n\treturn Out{}, nil\n}\n"), true), "body")
	mustFail(t, Check(withMutant(string(e.Body)), true), "mutant")
	mustFail(t, Check(withMutant("package main\n\nimport \"os\"\n\n// Run is bad.\nfunc Run(in In) (Out, error) {\n\t_ = os.Args\n\treturn Out{}, nil\n}\n"), true), "mutant")

	// A 4 line difference is too many; 3 is allowed.
	body := "package main\n\nfunc Run(in In) (Out, error) {\n\ta := 1\n\tb := 2\n\tc := 3\n\td := 4\n\treturn Out{R0: int64(a + b + c + d)}, nil\n}\n"
	three := strings.Replace(strings.Replace(strings.Replace(body, "a := 1", "a := 5", 1), "b := 2", "b := 6", 1), "c := 3", "c := 7", 1)
	four := strings.Replace(three, "d := 4", "d := 8", 1)
	c := e
	c.Body = []byte(body)
	c.Mutant = []byte(three)
	if errs := Check(c, true); len(errs) != 0 {
		t.Errorf("3 line diff: %v", errs)
	}
	c.Mutant = []byte(four)
	mustFail(t, Check(c, true), "mutant differs in 4 lines")
}

func TestLineDiff(t *testing.T) {
	cases := []struct {
		a, b string
		want int
	}{
		{"a\nb\nc\n", "a\nb\nc\n", 0},
		{"a\nb\nc\n", "a\nX\nc\n", 1},
		{"a\nb\nc\n", "a\nc\n", 1},
		{"a\nc\n", "a\nb\nc\n", 1},
		{"a\nb\nc\n", "x\ny\nz\n", 3},
		{"a\nb\nc\nd\n", "a\nb\n", 2},
	}
	for _, c := range cases {
		if got := diffLines(c.a, c.b); got != c.want {
			t.Errorf("diffLines(%q,%q)=%d want %d", c.a, c.b, got, c.want)
		}
	}
}

func TestMissingFiles(t *testing.T) {
	cat := goodCatalog(t)
	dir := t.TempDir()
	es, err := LoadEntries(dir, cat, "")
	if err != nil || len(es) != 1 {
		t.Fatalf("load: %v %d", err, len(es))
	}
	if errs := Check(es[0], false); len(errs) != 0 {
		t.Errorf("incomplete: %v", errs)
	}
	errs := Check(es[0], true)
	for _, f := range []string{"contract.json", "vectors.json", "body.go.txt", "mutant.go.txt"} {
		mustFail(t, errs, f)
	}

	// Vectors come from the staging directory when given.
	stage := t.TempDir()
	src, err := os.ReadFile("testdata/good/text/words/count/vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, stage, "text/words/count/vectors.json", string(src))
	es, err = LoadEntries(dir, cat, stage)
	if err != nil || es[0].Vectors == nil {
		t.Fatalf("staged vectors not loaded: %v", err)
	}
	if es, _ = LoadEntries("testdata/good", cat, stage); es[0].Vectors == nil || es[0].Contract == nil {
		t.Error("staging dir should still read the other files from root")
	}

	// An empty file is present, not missing.
	writeFile(t, dir, "text/words/count/body.go.txt", "")
	es, _ = LoadEntries(dir, cat, "")
	if es[0].Body == nil {
		t.Error("empty body should be present")
	}

	// A path that escapes the root is refused.
	bad := cat
	bad.Functions = []Function{cat.Functions[0]}
	bad.Functions[0].Path = "../escape"
	if _, err := LoadEntries(dir, bad, ""); err == nil {
		t.Error("escaping path: want error")
	}
}

func ledger(t *testing.T, lines ...string) string {
	return writeFile(t, t.TempDir(), "ledger.jsonl", strings.Join(lines, "\n")+"\n")
}

const goodLine = `{"time":"2026-10-25T10:00:00Z","path":"text/words/count","batch":1,"event":"authored","role":"author","model":"sonnet","verdict":"","reason":""}`

func TestCheckLedger(t *testing.T) {
	if errs := CheckLedger(ledger(t, goodLine)); len(errs) != 0 {
		t.Errorf("good: %v", errs)
	}
	if errs := CheckLedger(writeFile(t, t.TempDir(), "l.jsonl", "")); len(errs) != 0 {
		t.Errorf("empty: %v", errs)
	}
	adj := `{"time":"2026-10-25T10:00:00Z","path":"p","batch":1,"event":"adjudicated","role":"adjudicator","model":"opus","verdict":"%s","reason":"%s"}`
	if errs := CheckLedger(ledger(t, goodLine, fmt.Sprintf(adj, "vector_wrong", "spec says 3"))); len(errs) != 0 {
		t.Errorf("good adjudicated: %v", errs)
	}
	mustFail(t, CheckLedger(ledger(t, strings.Replace(goodLine, `"authored"`, `"bogus"`, 1))), "event")
	mustFail(t, CheckLedger(ledger(t, strings.Replace(goodLine, `"author"`, `"boss"`, 1))), "role")
	mustFail(t, CheckLedger(ledger(t, strings.Replace(goodLine, `"sonnet"`, `"gpt"`, 1))), "model")
	mustFail(t, CheckLedger(ledger(t, strings.Replace(goodLine, `2026-10-25T10:00:00Z`, `yesterday`, 1))), "time")
	mustFail(t, CheckLedger(ledger(t, fmt.Sprintf(adj, "vector_wrong", ""))), "reason")
	mustFail(t, CheckLedger(ledger(t, fmt.Sprintf(adj, "nope", "because"))), "verdict")
	mustFail(t, CheckLedger(ledger(t, fmt.Sprintf(adj, "", "because"))), "verdict")
	mustFail(t, CheckLedger(ledger(t, strings.Replace(goodLine, `"authored"`, `"dropped"`, 1))), "reason")
	mustFail(t, CheckLedger(ledger(t, strings.Replace(goodLine, `"model"`, `"extra":1,"model"`, 1))), "line 1")
	mustFail(t, CheckLedger(ledger(t, goodLine+" {}")), "line 1")
	mustFail(t, CheckLedger(ledger(t, goodLine, "not json")), "line 2")
	mustFail(t, CheckLedger(ledger(t, goodLine, "", goodLine)), "line 2")
	mustFail(t, CheckLedger(filepath.Join(t.TempDir(), "absent.jsonl")), "ledger")
	for _, v := range []string{"vector_wrong", "body_wrong", "spec_ambiguous", "mutant_equivalent", "suite_weak"} {
		if errs := CheckLedger(ledger(t, fmt.Sprintf(adj, v, "r"))); len(errs) != 0 {
			t.Errorf("verdict %s: %v", v, errs)
		}
	}
}

func TestRepoLedgerIsValid(t *testing.T) {
	if errs := CheckLedger("../library/ledger.jsonl"); len(errs) != 0 {
		t.Errorf("library/ledger.jsonl: %v", errs)
	}
}

func TestLoadEntriesRejectsSymlinks(t *testing.T) {
	cat := goodCatalog(t)
	outside := writeFile(t, t.TempDir(), "outside.txt", "package main\n")

	// A symlinked file inside the entry directory.
	root := t.TempDir()
	writeFile(t, root, "text/words/count/contract.json", "{}")
	if err := os.Symlink(outside, filepath.Join(root, "text/words/count/body.go.txt")); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadEntries(root, cat, ""); err == nil {
		t.Error("symlinked file: want error")
	}

	// A symlinked directory in the path.
	root = t.TempDir()
	target := t.TempDir()
	writeFile(t, target, "count/contract.json", "{}")
	if err := os.MkdirAll(filepath.Join(root, "text"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(root, "text/words")); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadEntries(root, cat, ""); err == nil {
		t.Error("symlinked directory: want error")
	}

	// A symlinked vectors file in the staging tree.
	root = t.TempDir()
	stage := t.TempDir()
	if err := os.MkdirAll(filepath.Join(stage, "text/words/count"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(stage, "text/words/count/vectors.json")); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadEntries(root, cat, stage); err == nil {
		t.Error("symlinked staged vectors: want error")
	}

	// A directory where a file belongs.
	root = t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "text/words/count/body.go.txt"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadEntries(root, cat, ""); err == nil {
		t.Error("directory as file: want error")
	}
}

func TestOversizeFilesRefused(t *testing.T) {
	cat := goodCatalog(t)
	root := t.TempDir()
	big := strings.Repeat("a", maxFileBytes+1)
	writeFile(t, root, "text/words/count/body.go.txt", big)
	if _, err := LoadEntries(root, cat, ""); err == nil {
		t.Error("oversize body: want error")
	}
	writeFile(t, root, "text/words/count/body.go.txt", strings.Repeat("a", maxFileBytes))
	if _, err := LoadEntries(root, cat, ""); err != nil {
		t.Errorf("file at the cap: %v", err)
	}
	pad := `{"version":1,"functions":[],"x":"` + big + `"}`
	if _, err := LoadCatalog(writeFile(t, root, "big.json", pad)); err == nil {
		t.Error("oversize catalog: want error")
	}
}

func TestCheckCatalogValidateDeclaresNoFailures(t *testing.T) {
	f := row("luhn/number/validate", "Validate", "Luhn.Number")
	f.Outputs = []string{"bool"}
	if errs := CheckCatalog(Catalog{Version: 1, Functions: []Function{f}}); len(errs) != 0 {
		t.Fatalf("baseline: %v", errs)
	}
	f.Failures = []string{"invalid_input"}
	mustFail(t, CheckCatalog(Catalog{Version: 1, Functions: []Function{f}}), "predicate")
}

func TestMutantCosmeticDiffDoesNotCount(t *testing.T) {
	e := good(t)
	body := string(e.Body)
	for name, mut := range map[string]string{
		"comment only": strings.Replace(body, "// Run counts the words of the text.", "// Run counts words.", 1),
		"blank line":   strings.Replace(body, "func Run", "\nfunc Run", 1),
		"indent only":  strings.Replace(body, "\treturn", "\t\treturn", 1),
	} {
		c := e
		c.Mutant = []byte(mut)
		if mut == body {
			t.Fatalf("%s: no change", name)
		}
		mustFail(t, Check(c, true), "mutant differs in 0 lines")
	}
	if diffLines("a\n// x\nb\n", "a\n// y\nb\n") != 0 || diffLines("a\n\nb\n", "a\nb\n") != 0 {
		t.Error("comment and blank lines must not count")
	}
	if diffLines("a\nb\n", "a\nc\n") != 1 {
		t.Error("code line change must count")
	}
}

func TestCheckLedgerVerdictOnAnyEvent(t *testing.T) {
	bad := strings.Replace(goodLine, `"verdict":""`, `"verdict":"nonsense"`, 1)
	mustFail(t, CheckLedger(ledger(t, bad)), "verdict")
	ok := strings.Replace(goodLine, `"verdict":""`, `"verdict":"body_wrong"`, 1)
	if errs := CheckLedger(ledger(t, ok)); len(errs) != 0 {
		t.Errorf("known verdict on authored: %v", errs)
	}
}

func TestVectorErrorsDoNotEchoValues(t *testing.T) {
	e := good(t)
	secret := "123456789012345678901234567890"
	var vs []map[string]any
	if err := json.Unmarshal(e.Vectors, &vs); err != nil {
		t.Fatal(err)
	}
	raw := strings.Replace(string(e.Vectors), `"output": [
    0
   ]`, `"output": [
    `+secret+`
   ]`, 1)
	if raw == string(e.Vectors) {
		t.Fatal("fixture did not change")
	}
	e.Vectors = []byte(raw)
	errs := Check(e, false)
	if len(errs) == 0 {
		t.Fatal("want an error")
	}
	for _, err := range errs {
		if strings.Contains(err.Error(), secret) {
			t.Errorf("error echoes a vector value: %v", err)
		}
	}
	e.Vectors = []byte(`[{"name":"x","category":"happy","input":["` + secret + `"],"bogus":1}]`)
	for _, err := range Check(e, false) {
		if strings.Contains(err.Error(), secret) {
			t.Errorf("decode error echoes a vector value: %v", err)
		}
	}
}

func TestRealCatalog(t *testing.T) {
	cat, err := LoadCatalog(filepath.Join("..", "library", "catalog.json"))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range CheckCatalog(cat) {
		t.Error(e)
	}
	if len(cat.Functions) != 338 {
		t.Fatalf("%d rows, want 338", len(cat.Functions))
	}
	sizes := map[int]int{}
	var cal []string
	live := map[string]bool{"hmac/signature/validate": true, "string/whitespace/trim": true, "number/range/clamp": true, "string/slug/slugify": true}
	for _, f := range cat.Functions {
		sizes[f.Batch]++
		if f.Calibration {
			cal = append(cal, f.Path)
		}
		if live[f.Path] {
			t.Errorf("%s is a live example key path", f.Path)
		}
		if f.Dropped != "" {
			t.Errorf("%s is dropped", f.Path)
		}
		if f.Verb == "Validate" && len(f.Failures) != 0 {
			t.Errorf("%s: predicate with failures", f.Path)
		}
	}
	want := []int{7, 8, 7, 8, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7}
	for i, n := range want {
		if sizes[i+1] != n {
			t.Errorf("batch %d has %d rows, want %d", i+1, sizes[i+1], n)
		}
	}
	wantCal := "money/minorunits/format date/months/shift list/strings/chunk"
	if len(cal) != 3 || !strings.Contains(wantCal, cal[0]) || !strings.Contains(wantCal, cal[1]) || !strings.Contains(wantCal, cal[2]) {
		t.Errorf("calibration rows %v, want %s", cal, wantCal)
	}
}
