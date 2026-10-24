package rustcode

import (
	"bytes"
	"embed"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"text/template"

	"github.com/TeamGopher/burrow/contract"
	"github.com/TeamGopher/burrow/plugin"
)

//go:embed templates/*.tmpl
var templateFS embed.FS

var templates = template.Must(template.ParseFS(templateFS, "templates/*.tmpl"))

type failConst struct{ Const, Value string }

type outputExpr struct {
	Access string // r, or r.0, r.1, ...
	Encode string
}

type templateData struct {
	Structs  string
	Params   []string // Rust parameter names, in order
	Types    []string // Rust parameter types
	Decodes  []string // decode expression per input
	Outputs  []outputExpr
	OutTypes []string
	RetType  string // the T of Result<T, BurrowError>
	Failures []failConst
}

// Generate returns the Rust project that runs body against the contract:
// main.rs (the harness, with include!("body.rs")) and body.rs (the body
// verbatim).
func Generate(c contract.Contract, body []byte) (plugin.Project, error) {
	if len(c.Effects) > 0 {
		return plugin.Project{}, plugin.InputError(errors.New("effects not supported"), true)
	}
	data, err := buildData(c)
	if err != nil {
		return plugin.Project{}, plugin.InputError(err, true)
	}
	if err := lint(body); err != nil {
		return plugin.Project{}, plugin.InputError(err, false)
	}
	var buf bytes.Buffer
	if err := templates.ExecuteTemplate(&buf, "main.rs.tmpl", data); err != nil {
		return plugin.Project{}, fmt.Errorf("render main.rs: %w", err)
	}
	return plugin.Project{Files: map[string][]byte{
		"main.rs": buf.Bytes(),
		"body.rs": append([]byte(nil), body...),
	}}, nil
}

func buildData(c contract.Contract) (templateData, error) {
	var d templateData
	ts := NewTypes()
	seen := map[string]bool{}
	var inTypes, outTypes []contract.Type
	for i, in := range c.Inputs {
		t, err := contract.ParseType(in.Type)
		if err != nil {
			return d, fmt.Errorf("input %d type: %w", i, err)
		}
		rt, err := ts.RustType(t)
		if err != nil {
			return d, fmt.Errorf("input %d type: %w", i, err)
		}
		name := VarName(in.Name)
		if seen[name] {
			return d, errors.New("duplicate input name")
		}
		seen[name] = true
		d.Params = append(d.Params, name)
		d.Types = append(d.Types, rt)
		inTypes = append(inTypes, t)
	}
	for i, o := range c.Outputs {
		t, err := contract.ParseType(o)
		if err != nil {
			return d, fmt.Errorf("output %d: %w", i, err)
		}
		rt, err := ts.RustType(t)
		if err != nil {
			return d, fmt.Errorf("output %d: %w", i, err)
		}
		d.OutTypes = append(d.OutTypes, rt)
		outTypes = append(outTypes, t)
	}
	for i, t := range inTypes {
		e, err := ts.rustDecodeExpr(t)
		if err != nil {
			return d, fmt.Errorf("input %d type: %w", i, err)
		}
		d.Decodes = append(d.Decodes, e)
	}
	for i, t := range outTypes {
		e, err := ts.rustEncodeExpr(t)
		if err != nil {
			return d, fmt.Errorf("output %d: %w", i, err)
		}
		access := "r"
		if len(outTypes) > 1 {
			access = "r." + strconv.Itoa(i)
		}
		d.Outputs = append(d.Outputs, outputExpr{Access: access, Encode: e})
	}
	switch len(d.OutTypes) {
	case 0:
		d.RetType = "()"
	case 1:
		d.RetType = d.OutTypes[0]
	default:
		d.RetType = "(" + strings.Join(d.OutTypes, ", ") + ")"
	}
	d.Structs = ts.Structs()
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

// forbiddenWords are matched as whole words in the text as written. An entry
// with a space matches the words separated by any white space; a trailing space
// means one white space character must follow.
var forbiddenWords = []string{"unsafe", "extern", "mod ", "fn main", "macro_rules", "macro_export"}

// forbiddenTokens are matched after all white space is removed, so spacing and
// line breaks inside a path or an attribute do not hide them.
var forbiddenTokens = []string{
	"allow(unsafe", "std::process", "std::net", "std::fs", "std::env", "std::os", "std::thread", "std::io::stdin",
	"std::io::stdout", "core::arch", "include!", "include_str!", "include_bytes!", "option_env!", "env!", "global_asm!", "asm!", "#[link", "#[no_mangle]", "#[export_name", "#![", "/proc", "/dev/",
}

// forbiddenModules are refused as whole words anywhere, with or without the std
// prefix, so use std::{fs as f, process as p}; and use std::io::{stdin as s};
// are caught as well.
var forbiddenModules = []string{"fs", "os", "net", "process", "env", "thread", "arch", "stdin", "stdout"}

var (
	wordPatterns   []*regexp.Regexp
	modulePatterns []*regexp.Regexp
	runDecl        = regexp.MustCompile(`\bfn\s+run\s*\(`)
	whiteSpace     = regexp.MustCompile(`\s+`)
)

func init() {
	for _, w := range forbiddenWords {
		parts := strings.Fields(w)
		for i := range parts {
			parts[i] = regexp.QuoteMeta(parts[i])
		}
		p := `\b` + strings.Join(parts, `\s+`)
		if strings.HasSuffix(w, " ") {
			p += `\s`
		} else {
			p += `\b`
		}
		wordPatterns = append(wordPatterns, regexp.MustCompile(p))
	}
	for _, m := range forbiddenModules {
		modulePatterns = append(modulePatterns, regexp.MustCompile(`\b`+m+`\b`))
	}
}

// lint is the Go side of the body checks; it is defense in depth, and the
// error text names the token that triggered it.
func lint(body []byte) error {
	if bytes.IndexByte(body, 0) >= 0 {
		return errors.New("body contains a NUL byte")
	}
	src := string(body)
	for i, re := range wordPatterns {
		if re.MatchString(src) {
			return fmt.Errorf("body must not contain %q (comments and strings count too)", forbiddenWords[i])
		}
	}
	stripped := whiteSpace.ReplaceAllString(src, "")
	for _, tok := range forbiddenTokens {
		if strings.Contains(stripped, tok) {
			return fmt.Errorf("body must not contain %q (comments and strings count too)", tok)
		}
	}
	for i, re := range modulePatterns {
		if re.MatchString(src) {
			return fmt.Errorf("body must not contain %q (comments and strings count too)", forbiddenModules[i])
		}
	}
	if !runDecl.MatchString(src) {
		return errors.New("body must declare fn run(")
	}
	return nil
}
