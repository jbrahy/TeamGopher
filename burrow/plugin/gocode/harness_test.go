package gocode

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"go/format"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/TeamGopher/burrow/contract"
)

const trivialBody = `package main

func Run(in In) (Out, error) { return Out{}, nil }
`

func loadContract(t *testing.T, path string) contract.Contract {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	c, err := contract.Load(f)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func hmacContract(t *testing.T) contract.Contract {
	return loadContract(t, filepath.Join("..", "..", "examples", "hmac", "contract.json"))
}

func TestGenerateFiles(t *testing.T) {
	p, err := Generate(hmacContract(t), []byte(trivialBody))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for n := range p.Files {
		names = append(names, n)
	}
	sort.Strings(names)
	if got := strings.Join(names, ","); got != "body.go,go.mod,main.go,types.go" {
		t.Fatalf("files = %s", got)
	}
	if got := string(p.Files["go.mod"]); got != "module burrowfn\n\ngo 1.27\n" {
		t.Errorf("go.mod = %q", got)
	}
	if string(p.Files["body.go"]) != trivialBody {
		t.Error("body.go is not the body verbatim")
	}
	for _, n := range []string{"types.go", "main.go"} {
		if _, err := parser.ParseFile(token.NewFileSet(), n, p.Files[n], 0); err != nil {
			t.Errorf("parse %s: %v", n, err)
		}
		out, err := format.Source(p.Files[n])
		if err != nil {
			t.Fatalf("format %s: %v", n, err)
		}
		if !bytes.Equal(out, p.Files[n]) {
			t.Errorf("%s is not gofmt-clean", n)
		}
	}
	types := string(p.Files["types.go"])
	for _, re := range []string{`Key\s+\[\]byte`, `Message\s+\[\]byte`, `Signature\s+\[\]byte`, `R0\s+bool`} {
		if !regexp.MustCompile(re).MatchString(types) {
			t.Errorf("types.go does not match %s", re)
		}
	}
	for _, want := range []string{
		"package main",
		`FailInvalidInput = "invalid_input"`,
		"func Fail(kind string) error",
		"type failure struct",
	} {
		if !strings.Contains(types, want) {
			t.Errorf("types.go missing %q", want)
		}
	}
}

func TestGenerateRejects(t *testing.T) {
	good := hmacContract(t)
	with := func(f func(c *contract.Contract)) contract.Contract {
		c := good
		c.Inputs = append([]contract.Param(nil), good.Inputs...)
		c.Failures = append([]string(nil), good.Failures...)
		f(&c)
		return c
	}
	tests := []struct {
		name string
		c    contract.Contract
		body string
		want string
	}{
		{"effects", loadContract(t, filepath.Join("..", "..", "contract", "testdata", "retry_a.json")), trivialBody, "effects not supported"},
		{"disallowed import", good, "package main\nimport \"os/exec\"\nvar _ = exec.Command\nfunc Run(in In) (Out, error) { return Out{}, nil }\n", "import not allowed: os/exec"},
		{"disallowed unsafe", good, "package main\nimport _ \"unsafe\"\nfunc Run(in In) (Out, error) { return Out{}, nil }\n", "import not allowed: unsafe"},
		{"missing Run", good, "package main\nfunc Other() {}\n", "Run"},
		{"wrong signature", good, "package main\nfunc Run(in In) Out { return Out{} }\n", "signature"},
		{"method Run", good, "package main\ntype T struct{}\nfunc (T) Run(in In) (Out, error) { return Out{}, nil }\n", "Run"},
		{"init func", good, "package main\nfunc init() {}\nfunc Run(in In) (Out, error) { return Out{}, nil }\n", "init"},
		{"main func", good, "package main\nfunc main() {}\nfunc Run(in In) (Out, error) { return Out{}, nil }\n", "main"},
		{"wrong package", good, "package foo\nfunc Run(in In) (Out, error) { return Out{}, nil }\n", "package main"},
		{"unparsable", good, "package main\nfunc (", "parse body"},
		{"duplicate failure constants", with(func(c *contract.Contract) { c.Failures = []string{"bad_input", "bad-input", "x"} }), trivialBody, "duplicate failure constant"},
		{"duplicate failure", with(func(c *contract.Contract) { c.Failures = []string{"a", "a"} }), trivialBody, "duplicate failure constant"},
		{"duplicate pascal input", with(func(c *contract.Contract) {
			c.Inputs = []contract.Param{{Name: "a_b", Type: "bytes"}, {Name: "aB", Type: "bytes"}}
		}), trivialBody, "duplicate input name"},
		{"duplicate input", with(func(c *contract.Contract) {
			c.Inputs = []contract.Param{{Name: "a", Type: "bytes"}, {Name: "a", Type: "bytes"}}
		}), trivialBody, "duplicate input name"},
		{"bad input type", with(func(c *contract.Contract) {
			c.Inputs = []contract.Param{{Name: "a", Type: "map<int64,string>"}}
		}), trivialBody, "unsupported map key"},
		{"bad output type", with(func(c *contract.Contract) { c.Outputs = []string{"nonsense"} }), trivialBody, "output"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Generate(tc.c, []byte(tc.body))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want containing %q", err, tc.want)
			}
		})
	}
}

func TestGenerateNoOutputs(t *testing.T) {
	c := hmacContract(t)
	c.Outputs = nil
	c.Inputs = nil
	p, err := Generate(c, []byte(trivialBody))
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"types.go", "main.go"} {
		if _, err := parser.ParseFile(token.NewFileSet(), n, p.Files[n], 0); err != nil {
			t.Errorf("parse %s: %v", n, err)
		}
	}
}

// build writes the project to a temp dir and builds it with the local go
// toolchain. It tests generated code only; it is not the sandbox.
func build(t *testing.T, c contract.Contract, body string) string {
	t.Helper()
	goBin, err := exec.LookPath("go")
	if err != nil {
		t.Skip("go toolchain not found")
	}
	p, err := Generate(c, []byte(body))
	if err != nil {
		t.Fatal(err)
	}
	return buildProject(t, goBin, p)
}

// buildProject writes p (nested helper directories included) to a temp dir and builds it.
func buildProject(t *testing.T, goBin string, p Project) string {
	t.Helper()
	dir := t.TempDir()
	for n, b := range p.Files {
		path := filepath.Join(dir, filepath.FromSlash(n))
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	cache, err := exec.Command(goBin, "env", "GOCACHE").Output()
	if err != nil {
		t.Fatal(err)
	}
	env := []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + t.TempDir(),
		"GOCACHE=" + strings.TrimSpace(string(cache)),
		"GOTOOLCHAIN=local",
		"GOFLAGS=-mod=mod",
		"GOPROXY=off",
		"CGO_ENABLED=0",
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, goBin, "build", "-o", "fn", ".")
	cmd.Dir, cmd.Env = dir, env
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	return filepath.Join(dir, "fn")
}

// runBin runs a built harness with an empty environment and returns stdout,
// stderr and the exit code.
func runBin(t *testing.T, bin, stdin string) (string, string, int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin)
	cmd.Dir, cmd.Env = filepath.Dir(bin), []string{}
	cmd.Stdin = strings.NewReader(stdin)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	code := 0
	if err := cmd.Run(); err != nil {
		var ee *exec.ExitError
		if !errors.As(err, &ee) {
			t.Fatalf("run: %v", err)
		}
		code = ee.ExitCode()
	}
	return stdout.String(), stderr.String(), code
}

const nonce = "n0nce-123"

func request(vectors ...string) string {
	return `{"nonce":"` + nonce + `","vectors":[` + strings.Join(vectors, ",") + `]}`
}

func vec(in ...string) string { return `{"input":[` + strings.Join(in, ",") + `]}` }

// rawResults requires stdout to be one valid document and returns each result's raw JSON.
func rawResults(t *testing.T, stdout string) []string {
	t.Helper()
	if _, err := ParseResults([]byte(stdout), nonce); err != nil {
		t.Fatalf("ParseResults: %v\n%s", err, stdout)
	}
	var doc struct {
		Results []json.RawMessage `json:"results"`
	}
	if err := json.Unmarshal([]byte(stdout), &doc); err != nil {
		t.Fatal(err)
	}
	out := make([]string, len(doc.Results))
	for i, r := range doc.Results {
		out[i] = string(r)
	}
	return out
}

func expect(t *testing.T, got, want []string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("got %d results %v, want %d", len(got), got, len(want))
	}
	for i, w := range want {
		if strings.HasSuffix(w, "*") {
			if !strings.HasPrefix(got[i], strings.TrimSuffix(w, "*")) {
				t.Errorf("result %d = %s, want prefix %s", i, got[i], w)
			}
		} else if got[i] != w {
			t.Errorf("result %d = %s, want %s", i, got[i], w)
		}
	}
}

func skipShort(t *testing.T) {
	if testing.Short() {
		t.Skip("short mode")
	}
}

const hmacBody = `package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"errors"
)

type boom struct{}

func (boom) Error() string { panic("error method") }

func Run(in In) (Out, error) {
	switch string(in.Key) {
	case "":
		return Out{}, Fail(FailInvalidInput)
	case "panic":
		panic("boom")
	case "err":
		return Out{}, errors.New("plain error")
	case "errpanic":
		return Out{}, boom{}
	}
	m := hmac.New(sha256.New, in.Key)
	m.Write(in.Message)
	return Out{R0: hmac.Equal(m.Sum(nil), in.Signature)}, nil
}
`

func b64(b []byte) string { return `"` + base64.StdEncoding.EncodeToString(b) + `"` }

func TestHarnessRunsLocally(t *testing.T) {
	skipShort(t)
	key, msg := []byte("k"), []byte("hello")
	m := hmac.New(sha256.New, key)
	m.Write(msg)
	sig := m.Sum(nil)

	bin := build(t, hmacContract(t), hmacBody)
	stdin := request(
		`{"name":"valid","expect":true,"input":[`+b64(key)+`,`+b64(msg)+`,`+b64(sig)+`]}`,
		vec(b64(key), b64(msg), b64([]byte("nope"))),
		vec(`5`, b64(msg), b64(sig)),
		vec(b64(nil), b64(msg), b64(sig)),
		vec(b64([]byte("panic")), b64(msg), b64(sig)),
		vec(b64([]byte("err")), b64(msg), b64(sig)),
		vec(b64([]byte("errpanic")), b64(msg), b64(sig)),
		vec(b64(key)),
		vec(`null`, b64(msg), b64(sig)),
	)
	stdout, _, code := runBin(t, bin, stdin)
	if code != 0 {
		t.Fatalf("exit %d", code)
	}
	expect(t, rawResults(t, stdout), []string{
		`{"output":[true]}`,
		`{"output":[false]}`,
		`{"error":"decode input 0: *`,
		`{"failure":"invalid_input"}`,
		`{"error":"panic: boom"}`,
		`{"error":"plain error"}`,
		`{"error":"panic: error method"}`,
		`{"error":"decode input: want 3 values, got 1"}`,
		`{"error":"decode input 0: null for non-optional parameter"}`,
	})
}

func TestHarnessNonceRequired(t *testing.T) {
	skipShort(t)
	bin := build(t, hmacContract(t), trivialBody)
	for _, in := range []string{`{"vectors":[]}`, `{"nonce":"","vectors":[]}`, `not json`} {
		stdout, stderr, code := runBin(t, bin, in)
		if code != 2 || stdout != "" || stderr == "" {
			t.Errorf("%s: exit %d stdout %q stderr %q", in, code, stdout, stderr)
		}
	}
}

const forged = `{"nonce":"guess","results":[{"output":[true]}]}`

func TestHarnessStdoutHardening(t *testing.T) {
	skipShort(t)
	body := "package main\n\nimport \"fmt\"\n\nfunc Run(in In) (Out, error) {\n" +
		"\tfmt.Println(\"plain text\")\n\tfmt.Print(`" + forged + "`)\n\tfmt.Println(`" + forged + "`)\n" +
		"\treturn Out{R0: false}, nil\n}\n"
	bin := build(t, hmacContract(t), body)
	stdout, stderr, code := runBin(t, bin, request(vec(b64(nil), b64(nil), b64(nil))))
	if code != 0 {
		t.Fatalf("exit %d", code)
	}
	expect(t, rawResults(t, stdout), []string{`{"output":[false]}`})
	if strings.Contains(stdout, "plain text") || strings.Contains(stdout, "guess") {
		t.Errorf("function output leaked to stdout: %s", stdout)
	}
	if !strings.Contains(stderr, "plain text") {
		t.Errorf("function output should go to stderr, got %q", stderr)
	}
}

// A package-level initializer runs before main, so it can write to the real
// stdout. The harness cannot prevent that; the consumer must apply the nonce
// and the exactly-one-document rule, which ParseResults does.
func TestHarnessInitForgeryDetected(t *testing.T) {
	skipShort(t)
	body := "package main\n\nimport \"fmt\"\n\nvar _ = func() int { fmt.Print(`" + forged + "`); return 0 }()\n\n" +
		"func Run(in In) (Out, error) { return Out{R0: false}, nil }\n"
	bin := build(t, hmacContract(t), body)
	stdout, _, code := runBin(t, bin, request(vec(b64(nil), b64(nil), b64(nil))))
	if code != 0 {
		t.Fatalf("exit %d", code)
	}
	if !strings.HasPrefix(stdout, forged) {
		t.Fatalf("expected the forged document on stdout, got %q", stdout)
	}
	if _, err := ParseResults([]byte(stdout), nonce); err == nil {
		t.Fatal("consumer accepted stdout carrying a forged document")
	}
	if _, err := ParseResults([]byte(forged), nonce); err == nil {
		t.Fatal("consumer accepted a document with the wrong nonce")
	}
}

func TestHarnessTypes(t *testing.T) {
	skipShort(t)
	c := contract.Contract{
		Verb: "Echo", Object: "Value.Set",
		Inputs: []contract.Param{
			{Name: "big", Type: "int64"},
			{Name: "opt", Type: "optional<int64>"},
			{Name: "data", Type: "bytes"},
		},
		Outputs: []string{"int64", "optional<int64>", "list<string>", "map<string,bool>", "bytes", "bytes"},
	}
	body := `package main

func Run(in In) (Out, error) { return Out{R0: in.Big, R1: in.Opt, R4: in.Data}, nil }
`
	bin := build(t, c, body)
	stdout, _, code := runBin(t, bin, request(
		vec(`2147483649`, `null`, `"aGk="`),
		vec(`9007199254740992`, `7`, `"aGk="`),
		vec(`9007199254740993`, `0`, `""`),
		vec(`1.5`, `null`, `"aGk="`),
	))
	if code != 0 {
		t.Fatalf("exit %d", code)
	}
	expect(t, rawResults(t, stdout), []string{
		`{"output":[2147483649,null,[],{},"aGk=",""]}`,
		`{"output":[9007199254740992,7,[],{},"aGk=",""]}`,
		`{"output":[9007199254740993,0,[],{},"",""]}`,
		`{"error":"decode input 0: *`,
	})
}

func TestHarnessNestedNils(t *testing.T) {
	skipShort(t)
	c := contract.Contract{
		Verb: "Echo", Object: "Value.Set",
		Inputs: []contract.Param{{Name: "x", Type: "int64"}},
		Outputs: []string{
			"list<list<int64>>",
			"record{items:list<int64>,tags:map<string,bool>,data:bytes}",
			"map<string,list<string>>",
			"optional<list<int64>>",
			"optional<list<int64>>",
			"list<record{xs:list<string>}>",
			"list<bytes>",
		},
	}
	body := `package main

func Run(in In) (Out, error) {
	var nilList []int64
	var out Out
	out.R0 = [][]int64{{1}, nil}
	out.R2 = map[string][]string{"a": nil, "b": {"x"}}
	out.R4 = &nilList
	out.R5 = []struct {
		Xs []string ` + "`json:\"xs\"`" + `
	}{{}}
	out.R6 = [][]byte{nil, []byte("hi")}
	return out, nil
}
`
	bin := build(t, c, body)
	stdout, _, code := runBin(t, bin, request(vec(`1`)))
	if code != 0 {
		t.Fatalf("exit %d", code)
	}
	expect(t, rawResults(t, stdout), []string{
		`{"output":[[[1],[]],{"data":"","items":[],"tags":{}},{"a":[],"b":["x"]},null,[],[{"xs":[]}],["","aGk="]]}`,
	})
}

func TestHarnessZeroOutputs(t *testing.T) {
	skipShort(t)
	c := contract.Contract{Verb: "Store", Object: "Value.Item", Inputs: []contract.Param{{Name: "x", Type: "int64"}}}
	bin := build(t, c, trivialBody)
	stdout, _, _ := runBin(t, bin, request(vec(`1`)))
	expect(t, rawResults(t, stdout), []string{`{"output":[]}`})
}

func TestHarnessEncodeError(t *testing.T) {
	skipShort(t)
	c := contract.Contract{Verb: "Divide", Object: "Math.Number", Inputs: []contract.Param{{Name: "x", Type: "float64"}}, Outputs: []string{"float64", "string"}}
	body := `package main

import "math"

func Run(in In) (Out, error) {
	if in.X < 0 {
		return Out{R0: math.NaN()}, nil
	}
	return Out{R0: in.X, R1: "ok"}, nil
}
`
	bin := build(t, c, body)
	stdout, _, _ := runBin(t, bin, request(vec(`1.5`), vec(`-1`)))
	expect(t, rawResults(t, stdout), []string{`{"output":[1.5,"ok"]}`, `{"error":"encode output: *`})
}

func TestGenerateInputErrors(t *testing.T) {
	c := hmacContract(t)
	_, err := Generate(c, []byte("package main\nimport \"os\"\nfunc Run(in In) (Out, error) { _ = os.Args; return Out{}, nil }"))
	if !errors.Is(err, ErrInput) || !strings.Contains(err.Error(), "import not allowed: os") || strings.Contains(err.Error(), "invalid generator input") {
		t.Fatalf("forbidden import: %v", err)
	}
	fx := c
	fx.Effects = []string{"fs"}
	if _, err := Generate(fx, []byte(trivialBody)); !errors.Is(err, ErrInput) || !errors.Is(err, ErrContract) {
		t.Fatalf("effects: %v", err)
	}
	if _, err := Generate(c, []byte("package main\nimport \"os\"\nfunc Run(in In) (Out, error) { return Out{}, nil }")); errors.Is(err, ErrContract) {
		t.Fatalf("body problem reported as contract problem: %v", err)
	}
	if _, err := Generate(c, []byte(trivialBody)); err != nil {
		t.Fatal(err)
	}
}

// The empty record: types.go spells it struct{}, the project builds, and {} goes in and out.
func TestHarnessEmptyRecord(t *testing.T) {
	skipShort(t)
	c := contract.Contract{
		Verb: "Log", Object: "Log.Line",
		Inputs: []contract.Param{
			{Name: "text", Type: "string"},
			{Name: "meta", Type: "record{}"},
			{Name: "maybe", Type: "optional<record{}>"},
		},
		Outputs: []string{"record{}", "list<record{}>", "optional<record{}>", "optional<record{}>", "map<string,record{}>", "record{a:record{},b:int64}"},
	}
	p, err := Generate(c, []byte(trivialBody))
	if err != nil {
		t.Fatal(err)
	}
	types := string(p.Files["types.go"])
	for _, want := range []string{"Meta  struct{}", "Maybe *struct{}", "R0 struct{}", "R1 []struct{}", "R2 *struct{}", "R4 map[string]struct{}"} {
		if !strings.Contains(types, want) {
			t.Errorf("types.go lacks %q:\n%s", want, types)
		}
	}
	body := `package main

func Run(in In) (Out, error) {
	var out Out
	out.R1 = []struct{}{{}, {}}
	out.R3 = &struct{}{}
	out.R4 = map[string]struct{}{"k": {}}
	out.R5.B = 3
	return out, nil
}
`
	bin := build(t, c, body)
	stdout, _, code := runBin(t, bin, request(
		vec(`"a"`, `{}`, `null`),
		vec(`"a"`, `{}`, `{}`),
		vec(`"a"`, `null`, `null`),
		vec(`"a"`, `[]`, `null`),
		vec(`"a"`, `"x"`, `null`),
	))
	if code != 0 {
		t.Fatalf("exit %d", code)
	}
	const ok = `{"output":[{},[{},{}],null,{},{"k":{}},{"a":{},"b":3}]}`
	expect(t, rawResults(t, stdout), []string{
		ok, ok,
		`{"error":"decode input 1: null for non-optional parameter"}`,
		`{"error":"decode input 1: *`,
		`{"error":"decode input 1: *`,
	})
}

// A body that returns the zero Out returns {} for an empty record, never null; and a body may not return a nil map or
// slice for a list of empty records as null either.
func TestHarnessEmptyRecordZeroValue(t *testing.T) {
	skipShort(t)
	c := contract.Contract{Verb: "Log", Object: "Log.Line", Inputs: []contract.Param{{Name: "text", Type: "string"}},
		Outputs: []string{"record{}", "list<record{}>", "map<string,record{}>"}}
	bin := build(t, c, trivialBody)
	stdout, _, code := runBin(t, bin, request(vec(`"x"`)))
	if code != 0 {
		t.Fatalf("exit %d", code)
	}
	expect(t, rawResults(t, stdout), []string{`{"output":[{},[],{}]}`})
}

// A bundle whose root and helper both have record{} outputs: both glue files spell struct{}, the project builds, and the
// root returns {} (the helper's own value is a different type, so the root translates, as in any bundle).
func TestBundleEmptyRecordHelper(t *testing.T) {
	skipShort(t)
	goBin, err := exec.LookPath("go")
	if err != nil {
		t.Skip("go toolchain not found")
	}
	hc := contract.Contract{Verb: "Log", Object: "Log.Line", Inputs: []contract.Param{{Name: "text", Type: "string"}}, Outputs: []string{"record{}"}}
	rc := contract.Contract{Verb: "Log", Object: "Log.Twice", Inputs: []contract.Param{{Name: "text", Type: "string"}}, Outputs: []string{"record{}", "list<record{}>"}}
	hash := strings.Repeat("ab", 32)
	helper := "package main\n\nfunc Run(in In) (Out, error) { return Out{}, nil }\n"
	root := "package main\n\nimport lh \"burrowfn/h/" + hash + "\"\n\nfunc Run(in In) (Out, error) {\n\tif _, err := lh.Run(lh.In{Text: in.Text}); err != nil {\n\t\treturn Out{}, err\n\t}\n\treturn Out{R1: []struct{}{{}}}, nil\n}\n"
	p, err := GenerateBundle(rc, []byte(root), []HelperSource{{Hash: hash, Contract: hc, Body: []byte(helper)}})
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"types.go", "h/" + hash + "/types.go"} {
		if !strings.Contains(string(p.Files[f]), "R0 struct{}") {
			t.Errorf("%s lacks R0 struct{}:\n%s", f, p.Files[f])
		}
	}
	bin := buildProject(t, goBin, p)
	stdout, _, code := runBin(t, bin, request(vec(`"x"`)))
	if code != 0 {
		t.Fatalf("exit %d", code)
	}
	expect(t, rawResults(t, stdout), []string{`{"output":[{},[{}]]}`})
}

// The Go harness decodes with encoding/json, which ignores members the struct does not have: an input {"a":1} for
// record{} (or an extra member inside a nested record) is accepted here. That leniency is deliberate and harmless
// because the guard is upstream: vector.Suite.Validate (vector/shape.go) refuses such a value before any vector reaches
// a harness, and TestCheckShape in vector/ pins it ("empty record with a field"). This test records the behavior so a
// change to it is noticed, not endorsed.
func TestHarnessNestedInputLenient(t *testing.T) {
	skipShort(t)
	c := contract.Contract{
		Verb: "Log", Object: "Log.Line",
		Inputs:  []contract.Param{{Name: "meta", Type: "record{}"}, {Name: "r", Type: "record{a:record{}}"}},
		Outputs: []string{"record{}"},
	}
	bin := build(t, c, trivialBody)
	stdout, _, code := runBin(t, bin, request(vec(`{"extra":1}`, `{"a":{"b":2}}`)))
	if code != 0 {
		t.Fatalf("exit %d", code)
	}
	expect(t, rawResults(t, stdout), []string{`{"output":[{}]}`})
}
