package gocode

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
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

// buildAndRun writes the project to a temp dir, builds it with the local go
// toolchain and runs it with stdin. It tests generated code only; it is not
// the sandbox.
func buildAndRun(t *testing.T, c contract.Contract, body, stdin string) string {
	t.Helper()
	goBin, err := exec.LookPath("go")
	if err != nil {
		t.Skip("go toolchain not found")
	}
	p, err := Generate(c, []byte(body))
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	for n, b := range p.Files {
		if err := os.WriteFile(filepath.Join(dir, n), b, 0o600); err != nil {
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
	build := exec.CommandContext(ctx, goBin, "build", "-o", "fn", ".")
	build.Dir, build.Env = dir, env
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	run := exec.CommandContext(ctx, filepath.Join(dir, "fn"))
	run.Dir, run.Env = dir, []string{}
	run.Stdin = strings.NewReader(stdin)
	var stdout bytes.Buffer
	run.Stdout = &stdout
	if err := run.Run(); err != nil {
		t.Fatalf("run: %v", err)
	}
	return stdout.String()
}

const hmacBody = `package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"errors"
)

func Run(in In) (Out, error) {
	switch string(in.Key) {
	case "":
		return Out{}, Fail(FailInvalidInput)
	case "panic":
		panic("boom")
	case "err":
		return Out{}, errors.New("plain error")
	}
	m := hmac.New(sha256.New, in.Key)
	m.Write(in.Message)
	return Out{R0: hmac.Equal(m.Sum(nil), in.Signature)}, nil
}
`

func b64(b []byte) string { return base64.StdEncoding.EncodeToString(b) }

func TestHarnessRunsLocally(t *testing.T) {
	if testing.Short() {
		t.Skip("short mode")
	}
	key, msg := []byte("k"), []byte("hello")
	m := hmac.New(sha256.New, key)
	m.Write(msg)
	sig := m.Sum(nil)

	vec := func(extra string, in ...string) string {
		return `{` + extra + `"input":[` + strings.Join(in, ",") + `]}`
	}
	q := func(b []byte) string { return `"` + b64(b) + `"` }
	stdin := `{"vectors":[` + strings.Join([]string{
		vec(`"name":"valid","expect":true,`, q(key), q(msg), q(sig)),
		vec("", q(key), q(msg), q([]byte("nope"))),
		vec("", `5`, q(msg), q(sig)),
		vec("", q(nil), q(msg), q(sig)),
		vec("", q([]byte("panic")), q(msg), q(sig)),
		vec("", q([]byte("err")), q(msg), q(sig)),
		vec("", q(key)),
	}, ",") + `]}`

	got := buildAndRun(t, hmacContract(t), hmacBody, stdin)
	var doc struct {
		Results []json.RawMessage `json:"results"`
	}
	if err := json.Unmarshal([]byte(got), &doc); err != nil {
		t.Fatalf("stdout is not one json document: %v\n%s", err, got)
	}
	want := []string{
		`{"output":[true]}`,
		`{"output":[false]}`,
		`{"error":"decode input 0: `,
		`{"failure":"invalid_input"}`,
		`{"error":"panic: boom"}`,
		`{"error":"plain error"}`,
		`{"error":"decode input: want 3 values, got 1"}`,
	}
	if len(doc.Results) != len(want) {
		t.Fatalf("got %d results: %s", len(doc.Results), got)
	}
	for i, w := range want {
		g := string(doc.Results[i])
		if i == 2 {
			if !strings.HasPrefix(g, w) {
				t.Errorf("result %d = %s, want prefix %s", i, g, w)
			}
			continue
		}
		if g != w {
			t.Errorf("result %d = %s, want %s", i, g, w)
		}
	}
}

func TestHarnessEncodeError(t *testing.T) {
	if testing.Short() {
		t.Skip("short mode")
	}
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
	got := buildAndRun(t, c, body, `{"vectors":[{"input":[1.5]},{"input":[-1]}]}`)
	want := `{"results":[{"output":[1.5,"ok"]},{"error":"encode output: `
	if !strings.HasPrefix(strings.TrimSpace(got), want) || !strings.HasSuffix(strings.TrimSpace(got), `"}]}`) {
		t.Fatalf("got %s", got)
	}
}
