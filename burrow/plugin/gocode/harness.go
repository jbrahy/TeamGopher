package gocode

import (
	"bytes"
	"embed"
	"errors"
	"fmt"
	"go/ast"
	"go/format"
	"go/parser"
	"go/printer"
	"go/token"
	"strconv"
	"strings"
	"text/template"

	"github.com/TeamGopher/burrow/contract"
	"github.com/TeamGopher/burrow/plugin"
)

//go:embed templates/*.tmpl
var templateFS embed.FS

var templates = template.Must(template.ParseFS(templateFS, "templates/*.tmpl"))

// ModuleGo returns the go directive of the generated project's go.mod (for
// example "1.27"): the oldest toolchain that can build what Generate returns.
func ModuleGo() string {
	b, err := templateFS.ReadFile("templates/go.mod.tmpl")
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(b), "\n") {
		if f := strings.Fields(line); len(f) == 2 && f[0] == "go" {
			return f[1]
		}
	}
	return ""
}

// Project is a buildable Go module keyed by file name.
type Project = plugin.Project

type inputField struct {
	Field, Type, Tag string
	Optional         bool
}

type failConst struct{ Const, Value string }

type templateData struct {
	Package  string
	Inputs   []inputField
	Outputs  []string
	Failures []failConst
}

// ErrInput is matched by errors.Is for a Generate failure caused by its
// inputs: a contract with effects or unsupported types, or a body that breaks
// the rules. The error text is unchanged.
var ErrInput = plugin.ErrInput

// ErrContract is also matched when the contract, not the body, is at fault.
var ErrContract = plugin.ErrContract

// Generate returns the Go project that runs body against the contract: go.mod,
// types.go, body.go (the body verbatim) and main.go (the stdin/stdout harness).
// Output lists are never null: nil slices encode as [], nil maps as {} and nil
// bytes as an empty string at any depth; optional outputs stay null.
func Generate(c contract.Contract, body []byte) (Project, error) {
	return generate(c, body, false)
}

// generate is Generate; allowHelpers admits helper imports in body, which only GenerateBundle sets.
func generate(c contract.Contract, body []byte, allowHelpers bool) (Project, error) {
	if len(c.Effects) > 0 {
		return Project{}, plugin.InputError(errors.New("effects not supported"), true)
	}
	data, err := buildData(c)
	if err != nil {
		return Project{}, plugin.InputError(err, true)
	}
	data.Package = "main"
	if err := checkBodyWith(body, allowHelpers); err != nil {
		return Project{}, plugin.InputError(err, false)
	}
	files := map[string][]byte{"body.go": append([]byte(nil), body...)}
	for out, tmpl := range map[string]string{"go.mod": "go.mod.tmpl", "types.go": "types.go.tmpl", "main.go": "main.go.tmpl"} {
		var buf bytes.Buffer
		if err := templates.ExecuteTemplate(&buf, tmpl, data); err != nil {
			return Project{}, fmt.Errorf("render %s: %w", out, err)
		}
		src := buf.Bytes()
		if out != "go.mod" {
			if src, err = format.Source(src); err != nil {
				return Project{}, fmt.Errorf("format %s: %w", out, err)
			}
		}
		files[out] = src
	}
	return Project{Files: files}, nil
}

func buildData(c contract.Contract) (templateData, error) {
	var d templateData
	seen := map[string]bool{}
	for i, in := range c.Inputs {
		t, err := contract.ParseType(in.Type)
		if err != nil {
			return d, fmt.Errorf("input %d type: %w", i, err)
		}
		gt, err := GoType(t)
		if err != nil {
			return d, fmt.Errorf("input %d type: %w", i, err)
		}
		field := Pascal(in.Name)
		if seen[field] {
			return d, errors.New("duplicate input name")
		}
		seen[field] = true
		tag := strconv.Quote("json:" + strconv.Quote(in.Name))
		d.Inputs = append(d.Inputs, inputField{Field: field, Type: gt, Tag: tag, Optional: t.Kind == contract.KindOptional})
	}
	for i, o := range c.Outputs {
		t, err := contract.ParseType(o)
		if err != nil {
			return d, fmt.Errorf("output %d: %w", i, err)
		}
		gt, err := GoType(t)
		if err != nil {
			return d, fmt.Errorf("output %d: %w", i, err)
		}
		d.Outputs = append(d.Outputs, gt)
	}
	seen = map[string]bool{}
	for _, f := range c.Failures {
		name := FailConst(f)
		if seen[name] {
			return d, errors.New("duplicate failure constant")
		}
		seen[name] = true
		d.Failures = append(d.Failures, failConst{Const: name, Value: strconv.Quote(f)})
	}
	return d, nil
}

var disallowedImports = map[string]bool{
	"os/exec": true, "net": true, "net/http": true, "os": true,
	"syscall": true, "unsafe": true, "plugin": true, "runtime/debug": true,
}

// checkBody is a defense-in-depth lint; the sandbox container is the real boundary.
func checkBody(body []byte) error { return checkBodyWith(body, false) }

// checkBodyWith is checkBody; allowHelpers admits imports under burrowfn, still validated by the helper import parser;
// only bundle generation sets it.
func checkBodyWith(body []byte, allowHelpers bool) error {
	file, err := parser.ParseFile(token.NewFileSet(), "body.go", body, 0)
	if err != nil {
		return fmt.Errorf("parse body: %w", err)
	}
	if file.Name.Name != "main" {
		return errors.New("body must be in package main")
	}
	for _, imp := range file.Imports {
		path, err := strconv.Unquote(imp.Path.Value)
		if err != nil {
			return fmt.Errorf("parse body: bad import %s", imp.Path.Value)
		}
		if disallowedImports[path] {
			return fmt.Errorf("import not allowed: %s", path)
		}
		if isBurrowfn(path) {
			if !allowHelpers {
				return errors.New("body imports a helper; declare it in helpers")
			}
			if _, err := helperImports(body); err != nil {
				return err
			}
		}
	}
	var run *ast.FuncDecl
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Recv != nil {
			continue
		}
		switch fn.Name.Name {
		case "init":
			return errors.New("body must not declare func init")
		case "main":
			return errors.New("body must not declare func main")
		case "Run":
			run = fn
		}
	}
	if run == nil {
		return errors.New("body must declare func Run(in In) (Out, error)")
	}
	sig := *run
	sig.Body, sig.Doc = nil, nil
	var buf bytes.Buffer
	if err := printer.Fprint(&buf, token.NewFileSet(), &sig); err != nil {
		return fmt.Errorf("print Run signature: %w", err)
	}
	if buf.String() != "func Run(in In) (Out, error)" {
		return fmt.Errorf("func Run has wrong signature %q, want func Run(in In) (Out, error)", buf.String())
	}
	return nil
}
