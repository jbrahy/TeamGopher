package gocode

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/TeamGopher/burrow/contract"
	"github.com/TeamGopher/burrow/plugin"
)

// typesGoldenHMAC is the sha256 of types.go for examples/hmac/contract.json, measured before the template gained
// its package name.
const typesGoldenHMAC = "45041408afd953ab853ee6e3ae3776be25e4b7c7ac643b165c71f41e2823fda5"

func exampleBody(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "examples", name, "body.go.txt"))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestTypesTemplateMainGolden(t *testing.T) {
	p, err := Generate(hmacContract(t), []byte(trivialBody))
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(p.Files["types.go"])
	if got := hex.EncodeToString(sum[:]); got != typesGoldenHMAC {
		t.Fatalf("types.go sha256 = %s, want %s", got, typesGoldenHMAC)
	}
}

func TestGenerateBundleNoHelpersEqualsGenerate(t *testing.T) {
	for _, name := range []string{"hmac", "trim"} {
		c := loadContract(t, filepath.Join("..", "..", "examples", name, "contract.json"))
		body := exampleBody(t, name)
		want, err := Generate(c, body)
		if err != nil {
			t.Fatal(err)
		}
		for _, helpers := range [][]HelperSource{nil, {}} {
			got, err := GenerateBundle(c, body, helpers)
			if err != nil {
				t.Fatal(err)
			}
			if len(got.Files) != 4 {
				t.Errorf("%s: %d files, want 4", name, len(got.Files))
			}
			for f, w := range want.Files {
				if !bytes.Equal(got.Files[f], w) {
					t.Errorf("%s: %s differs from Generate", name, f)
				}
			}
		}
	}
}

func TestRenamePackageOnlyClause(t *testing.T) {
	cases := []string{
		"package main\n\nvar s = \"package main\"\n",
		"// package main is the entry\n/* package main */\npackage main\n\nvar s = `package main`\n",
		"package main // x\n\nvar s = \"package main\"\n",
		"package\tmain\n\nfunc f() {}\n",
		"\ufeffpackage main\n\nfunc f() {}\n",
		"package main\r\n\r\nvar s = \"package main\"\r\n",
		"package /* c */ main\n\nfunc f() {}\n",
	}
	for _, in := range cases {
		out, err := RenamePackage([]byte(in), "helper")
		if err != nil {
			t.Fatalf("%q: %v", in, err)
		}
		if bytes.Count(out, []byte("helper")) != 1 {
			t.Errorf("%q: renamed %d times: %q", in, bytes.Count(out, []byte("helper")), out)
		}
		if got := strings.Replace(string(out), "helper", "main", 1); got != in {
			t.Errorf("%q: other bytes changed: %q", in, out)
		}
	}
	if _, err := RenamePackage([]byte("func f() {}\n"), "helper"); err == nil {
		t.Error("body without a package clause accepted")
	}
}

func TestRenamePackageRoundTrip(t *testing.T) {
	in := []byte("// head\npackage main // tail\n\nvar s = \"package main\"\n")
	renamed, err := RenamePackage(in, HelperPackage)
	if err != nil {
		t.Fatal(err)
	}
	back, err := UnrenamePackage(renamed, HelperPackage)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(back, in) {
		t.Errorf("round trip changed the body: %q", back)
	}
	if _, err := UnrenamePackage(in, HelperPackage); err == nil {
		t.Error("unrename accepted a clause that is not the old name")
	}
	if _, err := RenamePackage(renamed, "other"); err == nil {
		t.Error("rename accepted a clause that is not main")
	}
}

func TestRenamePackageRefusesBadName(t *testing.T) {
	for _, name := range []string{"x y; import \"os\"", "_", "", "1a", "a-b", "x\n"} {
		if _, err := RenamePackage([]byte("package main\n"), name); err == nil {
			t.Errorf("name %q accepted", name)
		}
	}
}

const (
	bundleHashA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	bundleHashB = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

func textContract() contract.Contract {
	return contract.Contract{Verb: "Convert", Object: "String.Thing", Inputs: []contract.Param{{Name: "text", Type: "string"}},
		Outputs: []string{"string"}}
}

func rootImporting(hashes ...string) []byte {
	var imps []string
	for i, h := range hashes {
		imps = append(imps, string(rune('a'+i))+` "burrowfn/h/`+h+`"`)
	}
	return helperBody(imps...)
}

func TestGenerateBundleLayout(t *testing.T) {
	helperBodyA := []byte("package main\n\nfunc Run(in In) (Out, error) { return Out{R0: in.Text}, nil }\n")
	hc := textContract()
	p, err := GenerateBundle(textContract(), rootImporting(bundleHashA), []HelperSource{{Hash: bundleHashA, Contract: hc, Body: helperBodyA}})
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for n := range p.Files {
		names = append(names, n)
	}
	sort.Strings(names)
	want := []string{"body.go", "go.mod", "h/" + bundleHashA + "/body.go", "h/" + bundleHashA + "/types.go", "main.go", "types.go"}
	if strings.Join(names, ",") != strings.Join(want, ",") {
		t.Fatalf("files = %v, want %v", names, want)
	}
	if got := string(p.Files["h/"+bundleHashA+"/body.go"]); got != strings.Replace(string(helperBodyA), "package main", "package helper", 1) {
		t.Errorf("helper body = %q", got)
	}
	if !bytes.HasPrefix(p.Files["h/"+bundleHashA+"/types.go"], []byte("package helper\n")) {
		t.Errorf("helper glue does not start with package helper: %.40q", p.Files["h/"+bundleHashA+"/types.go"])
	}
	if !bytes.HasPrefix(p.Files["types.go"], []byte("package main\n")) {
		t.Error("root glue is not package main")
	}
}

func TestGenerateBundleUnresolvedImport(t *testing.T) {
	hb := []byte("package main\n\nfunc Run(in In) (Out, error) { return Out{}, nil }\n")
	src := HelperSource{Hash: bundleHashA, Contract: textContract(), Body: hb}
	_, err := GenerateBundle(textContract(), rootImporting(bundleHashB), []HelperSource{src})
	if !errors.Is(err, plugin.ErrInput) || !strings.Contains(err.Error(), bundleHashB[:12]) {
		t.Errorf("root import of an unknown helper: %v", err)
	}
	src.Body = rootImporting(bundleHashB)
	_, err = GenerateBundle(textContract(), rootImporting(bundleHashA), []HelperSource{src})
	if !errors.Is(err, plugin.ErrInput) || !strings.Contains(err.Error(), bundleHashB[:12]) {
		t.Errorf("helper import of an unknown helper: %v", err)
	}
	_, err = GenerateBundle(textContract(), rootImporting(bundleHashA), nil)
	if !errors.Is(err, plugin.ErrInput) {
		t.Errorf("no helpers given: %v", err)
	}
	for _, h := range []string{"short", strings.ToUpper(bundleHashA), bundleHashA + "a"} {
		_, err = GenerateBundle(textContract(), rootImporting(bundleHashA), []HelperSource{{Hash: h, Contract: textContract(), Body: hb}})
		if !errors.Is(err, plugin.ErrInput) || !strings.Contains(err.Error(), "malformed") {
			t.Errorf("malformed hash %q: %v", h, err)
		}
	}
}

func TestGenerateBundleDuplicateHash(t *testing.T) {
	hb := []byte("package main\n\nfunc Run(in In) (Out, error) { return Out{}, nil }\n")
	src := HelperSource{Hash: bundleHashA, Contract: textContract(), Body: hb}
	_, err := GenerateBundle(textContract(), rootImporting(bundleHashA), []HelperSource{src, src})
	if !errors.Is(err, plugin.ErrInput) || !strings.Contains(err.Error(), "given twice") {
		t.Fatalf("err = %v", err)
	}
}

func TestGenerateBundleHelperLint(t *testing.T) {
	for name, hb := range map[string]string{
		"init":      "package main\n\nfunc init() {}\nfunc Run(in In) (Out, error) { return Out{}, nil }\n",
		"os":        "package main\n\nimport \"os\"\n\nvar _ = os.Args\nfunc Run(in In) (Out, error) { return Out{}, nil }\n",
		"notmain":   "package helper\n\nfunc Run(in In) (Out, error) { return Out{}, nil }\n",
		"badimport": "package main\n\nimport h \"burrowfn/x\"\n\nfunc Run(in In) (Out, error) { return Out{}, nil }\n",
	} {
		_, err := GenerateBundle(textContract(), rootImporting(bundleHashA),
			[]HelperSource{{Hash: bundleHashA, Contract: textContract(), Body: []byte(hb)}})
		if !errors.Is(err, plugin.ErrInput) {
			t.Errorf("%s: err = %v, want ErrInput", name, err)
		}
	}
}

func TestGenerateBundleHelperEffects(t *testing.T) {
	hc := textContract()
	hc.Effects = []string{"net.http"}
	hb := []byte("package main\n\nfunc Run(in In) (Out, error) { return Out{}, nil }\n")
	_, err := GenerateBundle(textContract(), rootImporting(bundleHashA), []HelperSource{{Hash: bundleHashA, Contract: hc, Body: hb}})
	if !errors.Is(err, plugin.ErrInput) || !strings.Contains(err.Error(), "effects not supported") {
		t.Fatalf("err = %v", err)
	}
}
