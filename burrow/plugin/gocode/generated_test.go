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
No channels, select or %p. Do not declare Go predeclared names (such as max, min, len, append, error, any) at package level, do not refer to names starting with harness, and declare methods only on types you declare.
Package-level var initializers may not contain function literals and functions may not assign to package-level variables.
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

func TestLintGeneratedRejectsRound1(t *testing.T) {
	cases := []struct{ name, body, want string }{
		{"forged append", genS("func append[S ~[]E, E any](s S, e ...E) S { return s }\n"), "append"},
		{"forged recover", genS("func recover() any { return nil }\n"), "recover"},
		{"forged len var", genS("var len = 3\n"), "len"},
		{"forged true const", genS("const true = false\n"), "true"},
		{"forged type error", genS("type error int\n"), "error"},
		{"forged nil", genS("var nil = 1\n"), "nil"},
		{"forged max", genS("func max(a, b int) int { return a }\n"), "max"},
		{"harness call", genS("func g(s string) { if s == \"c\" { harnessFatal(\"bye\", nil) } }\n"), "harnessFatal"},
		{"harness ref", genS("var f = harnessEncode\n"), "harnessEncode"},
		{"harness selector", genS("type T struct{ harnessX int }\n"), "harnessX"},
		{"main ref", genS("func g() { main() }\n"), "main"},
		{"main local", genS("func g() { main := 1; _ = main }\n"), "main"},
		{"failure ref", genS("func g() error { return &failure{kind: \"x\"} }\n"), "failure"},
		{"chan type", genS("func g() { var c chan int; _ = c }\n"), "chan"},
		{"make chan", genS("func g() { c := make(chan int, 1); _ = c }\n"), "chan"},
		{"select", genS("func g(a, b <-chan int) { select { case <-a: case <-b: } }\n"), "chan"},
		{"send", genS("func g(c chan<- int) { c <- 1 }\n"), "chan"},
		{"close", genS("func g(x int) { close(nil) }\n"), "close"},
		{"%p", genS("func g() string { return fmt.Sprintf(\"%p\", new(int)) }\n", "fmt"), "%p"},
		{"%#p", genS("func g() string { return fmt.Sprintf(\"%#p\", new(int)) }\n", "fmt"), "%p"},
		{"%[1]p", genS("func g() string { return fmt.Sprintf(\"%[1]p\", new(int)) }\n", "fmt"), "%p"},
		{"%p escaped", genS("func g() string { return fmt.Sprintf(\"\\x25p\", new(int)) }\n", "fmt"), "%p"},
		{"%p raw", genS("var s = `%p`\n"), "%p"},
		{"global assign in func", genS("var calls int\nfunc g() { calls = 100 }\n"), "package-level variable"},
		{"global op-assign", genS("var calls int\nfunc g() { calls += 1 }\n"), "package-level variable"},
		{"global incdec", genS("var calls int\nfunc g() { calls++ }\n"), "package-level variable"},
		{"global map write", genS("var m = map[string]int{}\nfunc g() { m[\"a\"] = 1 }\n"), "package-level variable"},
		{"global field write", genS("type T struct{ a int }\nvar v T\nfunc g() { v.a = 1 }\n"), "package-level variable"},
		{"global range assign", genS("var k int\nfunc g() { for k = range 3 {} }\n"), "package-level variable"},
		{"global addr", genS("var calls int\nfunc g() *int { return &calls }\n"), "package-level variable"},
		{"global delete", genS("var m = map[string]int{}\nfunc g() { delete(m, \"a\") }\n"), "package-level variable"},
		{"global clear", genS("var m = map[string]int{}\nfunc g() { clear(m) }\n"), "package-level variable"},
		{"funclit initializer", genS("var calls int\nvar _ = func() int { calls = 100; return 0 }()\n"), "function literal"},
		{"funclit in composite", genS("var t = []func(){func() {}}\n"), "function literal"},
		{"method on foreign type", genS("func (s string) X() {}\n"), "receiver"},
		{"method on pointer foreign", genS("func (r *regexp.Regexp) X() {}\n", "regexp"), "receiver"},
		{"method on In", genS("func (i In) X() {}\n"), "In"},
	}
	for _, c := range cases {
		err := LintGenerated([]byte(c.body))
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

func TestLintGeneratedAllowsRound1(t *testing.T) {
	cases := map[string]string{
		"local shadow of builtin":    genS("func g() int { len := 3; return len }\n"),
		"local var write":            genS("func g() int { x := 1; x++; x += 2; return x }\n"),
		"global read":                genS("var t = map[string]int{\"a\": 1}\nfunc g() int { return t[\"a\"] }\n"),
		"global shadowed write":      genS("var x int\nfunc g() int { x := 1; x = 2; return x }\n"),
		"param shadows global":       genS("var x int\nfunc g(x int) int { x = 2; return x }\n"),
		"own type method":            genS("type T struct{ a int }\nfunc (t *T) X() { t.a = 1 }\nfunc (t T) Y() int { return t.a }\n"),
		"generic own type method":    genS("type L[E any] struct{ a []E }\nfunc (l *L[E]) X() {}\n"),
		"regexp global method call":  genS("var re = regexp.MustCompile(`a`)\nfunc g(s string) bool { return re.MatchString(s) }\n", "regexp"),
		"percent literal":            genS("func g() string { return fmt.Sprintf(\"100%%p\") }\n", "fmt"),
		"percent v":                  genS("func g() string { return fmt.Sprintf(\"%v %d\", 1, 2) }\n", "fmt"),
		"block comment linkname":     genS("/*go:linkname g runtime.nanotime*/\nfunc g() {}\n"),
		"identifier containing main": genS("func domain() {}\nvar mainly = 1\n"),
	}
	for name, body := range cases {
		if err := LintGenerated([]byte(body)); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func genS(rest string, imports ...string) string {
	var b strings.Builder
	b.WriteString("package main\n")
	for _, p := range imports {
		b.WriteString("import \"" + p + "\"\n")
	}
	return b.String() + rest + runFn
}

func TestExampleBodiesLintGenerated(t *testing.T) {
	for _, name := range []string{"slugify", "clamp"} {
		body, err := os.ReadFile(filepath.Join("..", "..", "examples", name, "body.go.txt"))
		if err != nil {
			t.Fatal(err)
		}
		if err := LintGenerated(body); err != nil {
			t.Errorf("%s: %v", name, err)
		}
		raw, err := os.ReadFile(filepath.Join("..", "..", "examples", name, "contract.json"))
		if err != nil {
			t.Fatal(err)
		}
		c, err := contract.Load(strings.NewReader(string(raw)))
		if err != nil {
			t.Fatal(err)
		}
		conv, err := GeneratedConventions(c)
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range []string{"R0"} {
			if !strings.Contains(conv, f) {
				t.Errorf("%s: conventions lack %s", name, f)
			}
		}
		fields := map[string][]string{"slugify": {"Text string"}, "clamp": {"Value int64", "Low int64", "High int64", "FailInvalidInput"}}[name]
		for _, f := range fields {
			if !strings.Contains(conv, f) {
				t.Errorf("%s: conventions lack %q:\n%s", name, f, conv)
			}
		}
	}
}

func TestLintGeneratedRefusesHelperImport(t *testing.T) {
	err := LintGenerated(genBody("import h \"burrowfn/h/"+strings.Repeat("a", 64)+"\"\n", "var _ = h.Run\n"))
	if !errors.Is(err, plugin.ErrInput) || !strings.Contains(err.Error(), "declare it in helpers") {
		t.Fatalf("err = %v, want ErrInput", err)
	}
}
