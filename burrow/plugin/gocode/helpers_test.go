package gocode

import (
	"errors"
	"strings"
	"testing"

	"github.com/TeamGopher/burrow/contract"
	"github.com/TeamGopher/burrow/plugin"
)

var (
	hashA = strings.Repeat("a", 64)
	hashB = strings.Repeat("0", 63) + "b"
)

func helperBody(imports ...string) []byte {
	return []byte("package main\n\nimport (\n\t" + strings.Join(imports, "\n\t") + "\n)\n" + runFn)
}

func TestHelperImportsParses(t *testing.T) {
	body := helperBody(`"strings"`, `zed "burrowfn/h/`+hashA+`"`, `snake "burrowfn/h/`+hashB+`"`)
	got, err := HelperImports(body)
	if err != nil {
		t.Fatal(err)
	}
	want := []HelperImport{{Alias: "snake", Hash: hashB}, {Alias: "zed", Hash: hashA}}
	if len(got) != 2 || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("got %v, want %v", got, want)
	}
	got, err = HelperImports(helperBody(`"strings"`))
	if err != nil || len(got) != 0 {
		t.Fatalf("no helpers: %v %v", got, err)
	}
}

func TestHelperImportsRefusesBadPath(t *testing.T) {
	for _, p := range []string{"burrowfn", "burrowfn/x", "burrowfn/h/", "burrowfn/h/" + hashA[:63],
		"burrowfn/h/" + hashA + "a", "burrowfn/h/" + strings.Repeat("A", 64), "burrowfn/h/" + hashA + "/sub"} {
		_, err := HelperImports(helperBody(`h "` + p + `"`))
		if !errors.Is(err, plugin.ErrInput) || !strings.Contains(err.Error(), "is not allowed") {
			t.Errorf("%s: err = %v, want ErrInput is not allowed", p, err)
		}
	}
}

func TestHelperImportsAliasRules(t *testing.T) {
	path := `"burrowfn/h/` + hashA + `"`
	cases := map[string]string{"": "must have an alias", "_": "is not allowed", ".": "is not allowed"}
	for _, a := range []string{"In", "Out", "FailX", "failure", "harnessA", "len", "string", "main", "helper", "Run"} {
		cases[a] = "is reserved"
	}
	for a, frag := range cases {
		_, err := HelperImports(helperBody(strings.TrimSpace(a + " " + path)))
		if !errors.Is(err, plugin.ErrInput) || !strings.Contains(err.Error(), frag) {
			t.Errorf("alias %q: err = %v, want ErrInput %q", a, err, frag)
		}
	}
	_, err := HelperImports(helperBody(`x "burrowfn/h/`+hashA+`"`, `x "burrowfn/h/`+hashB+`"`))
	if !errors.Is(err, plugin.ErrInput) || !strings.Contains(err.Error(), "is repeated") {
		t.Errorf("repeated alias: err = %v, want ErrInput is repeated", err)
	}
	if _, err := HelperImports(helperBody(`snake_case "burrowfn/h/` + hashA + `"`)); err != nil {
		t.Errorf("good alias: %v", err)
	}
}

func TestHelperImportsDuplicateHash(t *testing.T) {
	_, err := HelperImports(helperBody(`a "burrowfn/h/`+hashA+`"`, `b "burrowfn/h/`+hashA+`"`))
	if !errors.Is(err, plugin.ErrInput) {
		t.Fatalf("err = %v, want ErrInput", err)
	}
}

func TestCheckHelperImportsExactSet(t *testing.T) {
	body := helperBody(`a "burrowfn/h/`+hashA+`"`, `b "burrowfn/h/`+hashB+`"`)
	if _, err := CheckHelperImports(body, []string{hashB, hashA}); err != nil {
		t.Fatalf("equal sets: %v", err)
	}
	_, err := CheckHelperImports(body, []string{hashA})
	if !errors.Is(err, plugin.ErrInput) || !strings.Contains(err.Error(), hashB[:12]) {
		t.Errorf("undeclared import: %v", err)
	}
	_, err = CheckHelperImports(helperBody(`a "burrowfn/h/`+hashA+`"`), []string{hashA, hashB})
	if !errors.Is(err, plugin.ErrInput) || !strings.Contains(err.Error(), hashB[:12]) {
		t.Errorf("declared not imported: %v", err)
	}
	_, err = CheckHelperImports(helperBody(`a "burrowfn/h/`+hashA+`"`), []string{hashA, hashA})
	if !errors.Is(err, plugin.ErrInput) || !strings.Contains(err.Error(), "helpers[1] is repeated") {
		t.Errorf("declared twice: %v", err)
	}
	if _, err = CheckHelperImports(helperBody(`"strings"`), nil); err != nil {
		t.Errorf("none: %v", err)
	}
}

func TestCheckBodyRefusesHelperImport(t *testing.T) {
	c := contract.Contract{Verb: "Convert", Object: "String.X", Inputs: []contract.Param{{Name: "text", Type: "string"}},
		Outputs: []string{"string"}}
	_, err := Generate(c, helperBody(`h "burrowfn/h/`+hashA+`"`))
	if !errors.Is(err, plugin.ErrInput) || !strings.Contains(err.Error(), "body imports a helper; declare it in helpers") {
		t.Fatalf("err = %v", err)
	}
	if err := checkBodyWith(helperBody(`h "burrowfn/h/`+hashA+`"`), true); err != nil {
		t.Errorf("bundle mode: %v", err)
	}
}

func TestCheckBodyWithValidatesHelperPaths(t *testing.T) {
	for _, imp := range []string{`h "burrowfn/x"`, `h "burrowfn/h/` + hashA[:63] + `"`, `_ "burrowfn/h/` + hashA + `"`} {
		if err := checkBodyWith(helperBody(imp), true); err == nil {
			t.Errorf("%s: bundle mode accepted it", imp)
		}
	}
}

// The refusal of an import under burrowfn echoes at most 80 characters of the client's path, with a marker when it cut.
func TestHelperImportsRefusalCapsTheEcho(t *testing.T) {
	long := "burrowfn/" + strings.Repeat("x", 200)
	_, err := HelperImports(helperBody(`h "` + long + `"`))
	if !errors.Is(err, plugin.ErrInput) {
		t.Fatalf("err = %v", err)
	}
	msg := err.Error()
	if strings.Contains(msg, long) || strings.Contains(msg, strings.Repeat("x", 100)) || !strings.HasSuffix(msg, "... is not allowed") {
		t.Fatalf("message %q", msg)
	}
	if want := "import " + long[:80] + "... is not allowed"; msg != want {
		t.Fatalf("message %q, want %q", msg, want)
	}
	// a short path is echoed whole, as before
	if _, err := HelperImports(helperBody(`h "burrowfn/x"`)); err == nil || err.Error() != "import burrowfn/x is not allowed" {
		t.Fatalf("short path: %v", err)
	}
}
