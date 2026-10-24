package gocode

import (
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/TeamGopher/burrow/contract"
	"github.com/TeamGopher/burrow/plugin"
)

const runFn = "\nfunc Run(in In) (Out, error) { return Out{}, nil }\n"

func genBody(imports, rest string) []byte {
	return []byte("package main\n" + imports + rest + runFn)
}

func TestLintGeneratedAllowsPure(t *testing.T) {
	for _, name := range []string{"trim", "hmac"} {
		body, err := os.ReadFile(filepath.Join("..", "..", "examples", name, "body.go.txt"))
		if err != nil {
			t.Fatal(err)
		}
		if err := LintGenerated(body); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	ok := genBody("import (\n\t\"fmt\"\n\t\"regexp\"\n\tf \"strings\"\n)\n",
		"var re = regexp.MustCompile(`^a+$`)\nfunc helper(s string) string { return fmt.Sprintf(\"%s\", f.TrimSpace(s)) }\n")
	if err := LintGenerated(ok); err != nil {
		t.Errorf("package-level initializer and Sprintf: %v", err)
	}
}

func TestLintGeneratedRejects(t *testing.T) {
	imp := func(p string) []byte { return genBody("import \""+p+"\"\n", "var _ = 1\n") }
	cases := []struct {
		name string
		body []byte
		want string
	}{
		{"time", imp("time"), "import not allowed for generated bodies: time"},
		{"math/rand", imp("math/rand"), "math/rand"},
		{"crypto/rand", imp("crypto/rand"), "crypto/rand"},
		{"io/ioutil", imp("io/ioutil"), "io/ioutil"},
		{"path/filepath", imp("path/filepath"), "path/filepath"},
		{"reflect", imp("reflect"), "reflect"},
		{"sync", imp("sync"), "sync"},
		{"runtime", imp("runtime"), "runtime"},
		{"io", imp("io"), "io"},
		{"bufio", imp("bufio"), "bufio"},
		{"embed blank", genBody("import _ \"embed\"\n", ""), "embed"},
		{"cgo", imp("C"), "C"},
		{"unsafe", imp("unsafe"), "unsafe"},
		{"os", imp("os"), "os"},
		{"os/exec", imp("os/exec"), "os/exec"},
		{"net", imp("net"), "net"},
		{"syscall", imp("syscall"), "syscall"},
		{"blank strings", genBody("import _ \"strings\"\n", ""), "blank"},
		{"dot strings", genBody("import . \"strings\"\n", "var _ = TrimSpace\n"), "dot"},
		{"go stmt", genBody("", "func g() { go func() {}() }\n"), "go statement"},
		{"go stmt nested", genBody("", "func g() { for { if true { go g() } } }\n"), "go statement"},
		{"Println", genBody("import \"fmt\"\n", "func g() { fmt.Println(\"x\") }\n"), "fmt.Println"},
		{"Printf", genBody("import \"fmt\"\n", "func g() { fmt.Printf(\"x\") }\n"), "fmt.Printf"},
		{"Print", genBody("import \"fmt\"\n", "func g() { fmt.Print(1) }\n"), "fmt.Print"},
		{"renamed Printf", genBody("import f \"fmt\"\n", "func g() { f.Printf(\"x\") }\n"), "Printf"},
		{"print value", genBody("import \"fmt\"\n", "var p = fmt.Println\n"), "fmt.Println"},
		{"Scan", genBody("import \"fmt\"\n", "func g() { var s string; fmt.Scan(&s) }\n"), "fmt.Scan"},
		{"Scanln", genBody("import \"fmt\"\n", "func g() { var s string; fmt.Scanln(&s) }\n"), "fmt.Scanln"},
		{"builtin println", genBody("", "func g() { println(\"x\") }\n"), "println"},
		{"builtin print", genBody("", "func g() { print(\"x\") }\n"), "print"},
		{"type In", genBody("", "type In struct{}\n"), "In"},
		{"type Out", genBody("", "type Out int\n"), "Out"},
		{"type failure", genBody("", "type failure struct{}\n"), "failure"},
		{"func Fail", genBody("", "func Fail(k string) error { return nil }\n"), "Fail"},
		{"func FailOther", genBody("", "func FailOther() {}\n"), "FailOther"},
		{"const FailX", genBody("", "const FailInvalidInput = \"x\"\n"), "FailInvalidInput"},
		{"var harnessX", genBody("", "var harnessX = 1\n"), "harnessX"},
		{"var grouped harness", genBody("", "var (\n\ta = 1\n\tharnessNull = 2\n)\n"), "harnessNull"},
		{"func harnessNorm", genBody("", "func harnessNorm() {}\n"), "harnessNorm"},
		{"var failure", genBody("", "var failure = 1\n"), "failure"},
		{"go:noinline", genBody("", "//go:noinline\nfunc g() {}\n"), "//go:"},
		{"go:build", []byte("//go:build ignore\n\npackage main" + runFn), "//go:"},
		{"go:linkname", genBody("import _ \"unsafe\"\n", "//go:linkname g runtime.nanotime\nfunc g() int64\n"), "unsafe"},
		{"go:embed", genBody("import \"embed\"\n", "//go:embed x\nvar s string\n"), "embed"},
		{"go: inside func", genBody("", "func g() {\n\t//go:nosplit\n}\n"), "//go:"},
		{"plus build", []byte("// +build ignore\n\npackage main" + runFn), "+build"},
		{"export", genBody("", "//export Foo\nfunc Foo() {}\n"), "//export"},
		{"line directive", genBody("", "//line x.go:1\nfunc g() {}\n"), "//line"},
		{"init", genBody("", "func init() {}\n"), "init"},
		{"main", genBody("", "func main() {}\n"), "main"},
		{"bad Run", []byte("package main\nfunc Run(in In) Out { return Out{} }\n"), "signature"},
		{"no Run", []byte("package main\n"), "Run"},
		{"parse error", []byte("package main\nfunc ("), "parse"},
		{"wrong package", []byte("package foo\n" + runFn), "package main"},
	}
	for _, c := range cases {
		err := LintGenerated(c.body)
		if err == nil {
			t.Errorf("%s: accepted", c.name)
			continue
		}
		if !errors.Is(err, plugin.ErrInput) {
			t.Errorf("%s: %v does not match ErrInput", c.name, err)
		}
		if !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: error %q lacks %q", c.name, err, c.want)
		}
	}
}

func TestGeneratedConventionsPinned(t *testing.T) {
	c := loadContract(t, filepath.Join("..", "..", "examples", "hmac", "contract.json"))
	got, err := GeneratedConventions(c)
	if err != nil {
		t.Fatal(err)
	}
	base, err := Lang{}.Conventions(c)
	if err != nil {
		t.Fatal(err)
	}
	want := base + `
Write the complete file body.go: the line "package main", the imports, func Run and any helpers.
The types In and Out, the function Fail and the Fail constants already exist in the package: do not declare them,
and do not declare any name starting with Fail or harness, or the names failure, In or Out.
Allowed imports, and no others: bytes, cmp, container/heap, container/list, crypto/hmac, crypto/md5, crypto/sha1, crypto/sha256, crypto/sha512, crypto/subtle, encoding/base64, encoding/binary, encoding/hex, encoding/json, errors, fmt, hash/crc32, hash/fnv, maps, math, math/big, math/bits, regexp, slices, sort, strconv, strings, unicode, unicode/utf16, unicode/utf8.
No goroutines, no printing, no package-level variables that change after initialization, no comments.
The function must be deterministic: the same input always gives the same output.
`
	if got != want {
		t.Errorf("conventions differ:\n%s\n--- want ---\n%s", got, want)
	}
	if _, err := GeneratedConventions(contract.Contract{Inputs: []contract.Param{{Name: "x", Type: "nope"}}}); err == nil {
		t.Error("bad contract accepted")
	}
}

func TestGeneratedImportsSorted(t *testing.T) {
	if !sort.StringsAreSorted(GeneratedImports) {
		t.Error("GeneratedImports not sorted")
	}
	for _, p := range GeneratedImports {
		if disallowedImports[p] {
			t.Errorf("%s is in disallowedImports", p)
		}
	}
	for i := 1; i < len(GeneratedImports); i++ {
		if GeneratedImports[i] == GeneratedImports[i-1] {
			t.Errorf("duplicate %s", GeneratedImports[i])
		}
	}
}
