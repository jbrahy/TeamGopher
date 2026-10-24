package pycode

import (
	"bytes"
	"embed"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"text/template"

	"github.com/TeamGopher/burrow/contract"
	"github.com/TeamGopher/burrow/plugin"
)

//go:embed templates/*.tmpl
var templateFS embed.FS

var templates = template.Must(template.ParseFS(templateFS, "templates/*.tmpl"))

type failConst struct{ Const, Value string }

type templateData struct {
	Params      []string // snake-case input names, in order
	Annotations []string
	InTypes     string // Python tuple literal of input descriptors
	OutTypes    string
	Outputs     []string
	Failures    []failConst
	ParamsLit   string
	Imports     string
	Names       string
}

// allowedImports are the standard-library modules a body may import.
var allowedImports = []string{
	"base64", "binascii", "bisect", "collections", "collections.abc", "copy", "dataclasses", "decimal", "enum",
	"fractions", "functools", "hashlib", "heapq", "hmac", "itertools", "json", "math", "operator", "re",
	"statistics", "string", "struct", "textwrap", "typing", "unicodedata", "zlib",
}

// forbiddenNames are builtins a body may not mention.
var forbiddenNames = []string{
	"__import__", "eval", "exec", "compile", "open", "input", "breakpoint", "globals", "locals", "vars",
	"getattr", "setattr", "delattr", "exit", "quit", "help",
}

var allowedSet = func() map[string]bool {
	m := map[string]bool{}
	for _, n := range allowedImports {
		m[n] = true
	}
	return m
}()

var forbiddenSet = func() map[string]bool {
	m := map[string]bool{}
	for _, n := range forbiddenNames {
		m[n] = true
	}
	return m
}()

// Generate returns the Python project that runs body against the contract:
// body.py (the body verbatim), check.py (the AST lint and syntax check that
// exits 97) and harness.py (the stdin/stdout harness). Output lists are never
// null: None where a list, map or bytes is expected encodes as [], {} and an
// empty string at any depth; optional outputs stay null.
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
	if err := checkRun(body, data.Params); err != nil {
		return plugin.Project{}, plugin.InputError(err, false)
	}
	files := map[string][]byte{"body.py": append([]byte(nil), body...)}
	for out, tmpl := range map[string]string{"check.py": "check.py.tmpl", "harness.py": "harness.py.tmpl"} {
		var buf bytes.Buffer
		if err := templates.ExecuteTemplate(&buf, tmpl, data); err != nil {
			return plugin.Project{}, fmt.Errorf("render %s: %w", out, err)
		}
		files[out] = buf.Bytes()
	}
	return plugin.Project{Files: files}, nil
}

func buildData(c contract.Contract) (templateData, error) {
	var d templateData
	seen := map[string]bool{}
	var descs []string
	for i, in := range c.Inputs {
		t, err := contract.ParseType(in.Type)
		if err != nil {
			return d, fmt.Errorf("input %d type: %w", i, err)
		}
		ann, err := PyType(t)
		if err != nil {
			return d, fmt.Errorf("input %d type: %w", i, err)
		}
		desc, err := descriptor(t)
		if err != nil {
			return d, fmt.Errorf("input %d type: %w", i, err)
		}
		name := Snake(in.Name)
		if seen[name] {
			return d, errors.New("duplicate input name")
		}
		seen[name] = true
		d.Params = append(d.Params, name)
		d.Annotations = append(d.Annotations, ann)
		descs = append(descs, desc)
	}
	d.InTypes = tupleLiteral(descs)
	descs = nil
	for i, o := range c.Outputs {
		t, err := contract.ParseType(o)
		if err != nil {
			return d, fmt.Errorf("output %d: %w", i, err)
		}
		ann, err := PyType(t)
		if err != nil {
			return d, fmt.Errorf("output %d: %w", i, err)
		}
		desc, err := descriptor(t)
		if err != nil {
			return d, fmt.Errorf("output %d: %w", i, err)
		}
		d.Outputs = append(d.Outputs, ann)
		descs = append(descs, desc)
	}
	d.OutTypes = tupleLiteral(descs)
	seen = map[string]bool{}
	for _, f := range c.Failures {
		name := "FAIL_" + strings.ToUpper(strings.TrimSuffix(Snake(f), "_"))
		if seen[name] {
			return d, errors.New("duplicate failure constant")
		}
		seen[name] = true
		d.Failures = append(d.Failures, failConst{Const: name, Value: pyString(f)})
	}
	quoted := make([]string, len(d.Params))
	for i, p := range d.Params {
		quoted[i] = pyString(p)
	}
	d.ParamsLit = tupleLiteral(quoted)
	d.Imports = tupleLiteral(quoteAll(allowedImports))
	d.Names = tupleLiteral(quoteAll(forbiddenNames))
	return d, nil
}

func quoteAll(in []string) []string {
	out := make([]string, len(in))
	for i, s := range in {
		out[i] = pyString(s)
	}
	return out
}

func tupleLiteral(items []string) string {
	switch len(items) {
	case 0:
		return "()"
	case 1:
		return "(" + items[0] + ",)"
	}
	return "(" + strings.Join(items, ", ") + ")"
}

var (
	importRe  = regexp.MustCompile(`^\s*import\s+(.+)$`)
	fromRe    = regexp.MustCompile(`^\s*from\s+(\.*[A-Za-z_][\w.]*|\.+)\s+import\b`)
	dunderRe  = regexp.MustCompile(`\.\s*(__\w+__)`)
	nameRes   = compileNames()
	runDefRe  = regexp.MustCompile(`(?m)^def\s+run\s*\(`)
	identHead = regexp.MustCompile(`^\s*(\*{0,2}[A-Za-z_]\w*)`)
)

func compileNames() map[string]*regexp.Regexp {
	m := map[string]*regexp.Regexp{}
	for _, n := range forbiddenNames {
		m[n] = regexp.MustCompile(`(?:^|[^.\w])` + regexp.QuoteMeta(n) + `\b`)
	}
	return m
}

// lint is the line-based defense-in-depth check. check.py, which runs in the
// sandbox over the AST, is authoritative.
func lint(body []byte) error {
	for i, line := range codeLines(body) {
		prefix := fmt.Sprintf("body.py:%d: ", i+1)
		if m := importRe.FindStringSubmatch(line); m != nil {
			for _, part := range strings.Split(m[1], ",") {
				fields := strings.Fields(part)
				if len(fields) > 0 && !allowedSet[fields[0]] {
					return fmt.Errorf("%simport not allowed: %s", prefix, fields[0])
				}
			}
		}
		if m := fromRe.FindStringSubmatch(line); m != nil && !allowedSet[m[1]] {
			return fmt.Errorf("%simport not allowed: %s", prefix, m[1])
		}
		for _, n := range forbiddenNames {
			if nameRes[n].MatchString(line) {
				return fmt.Errorf("%sname not allowed: %s", prefix, n)
			}
		}
		if m := dunderRe.FindStringSubmatch(line); m != nil {
			return fmt.Errorf("%sattribute not allowed: %s", prefix, m[1])
		}
	}
	return nil
}

// codeLines returns the body's lines with comments and the contents of string
// literals blanked, so the regexes see code only. Triple-quoted strings span
// lines. Line numbers are preserved.
func codeLines(body []byte) []string {
	lines := strings.Split(strings.ReplaceAll(string(body), "\r\n", "\n"), "\n")
	out := make([]string, len(lines))
	triple := ""
	for li, line := range lines {
		var b strings.Builder
		for i := 0; i < len(line); {
			c := line[i]
			if triple != "" {
				if strings.HasPrefix(line[i:], triple) {
					i += 3
					triple = ""
					b.WriteString(`""`)
				} else if c == '\\' {
					i += 2
				} else {
					i++
				}
				continue
			}
			switch {
			case c == '#':
				i = len(line)
			case c == '"' || c == '\'':
				q := string(c)
				if strings.HasPrefix(line[i:], q+q+q) {
					triple = q + q + q
					i += 3
					continue
				}
				i++
				for i < len(line) && line[i] != c {
					if line[i] == '\\' {
						i++
					}
					i++
				}
				i++
				b.WriteString(`""`)
			default:
				b.WriteByte(c)
				i++
			}
		}
		out[li] = b.String()
	}
	return out
}

// checkRun requires a top-level def run whose parameter names equal want, in order.
func checkRun(body []byte, want []string) error {
	src := strings.Join(codeLines(body), "\n")
	loc := runDefRe.FindStringIndex(src)
	wantList := "(" + strings.Join(want, ", ") + ")"
	if loc == nil {
		return fmt.Errorf("body must define top-level def run%s", wantList)
	}
	rest := src[loc[1]:]
	depth, end := 1, -1
	for i := 0; i < len(rest) && end < 0; i++ {
		switch rest[i] {
		case '(', '[', '{':
			depth++
		case ')', ']', '}':
			depth--
			if depth == 0 {
				end = i
			}
		}
	}
	if end < 0 {
		return fmt.Errorf("body must define top-level def run%s", wantList)
	}
	var got []string
	depth = 0
	start := 0
	params := rest[:end]
	flush := func(part string) {
		if strings.TrimSpace(part) == "" {
			return
		}
		name := strings.TrimSpace(part)
		if m := identHead.FindStringSubmatch(part); m != nil {
			name = m[1]
		}
		if strings.Contains(topLevel(part), "=") {
			name += "=default"
		}
		got = append(got, name)
	}
	for i := 0; i < len(params); i++ {
		switch params[i] {
		case '(', '[', '{':
			depth++
		case ')', ']', '}':
			depth--
		case ',':
			if depth == 0 {
				flush(params[start:i])
				start = i + 1
			}
		}
	}
	flush(params[start:])
	if strings.Join(got, ",") != strings.Join(want, ",") {
		return fmt.Errorf("def run parameters (%s) must be %s", strings.Join(got, ", "), wantList)
	}
	return nil
}

// topLevel returns the parameter text with bracketed parts removed.
func topLevel(s string) string {
	var b strings.Builder
	depth := 0
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '(', '[', '{':
			depth++
		case ')', ']', '}':
			depth--
		default:
			if depth == 0 {
				b.WriteByte(s[i])
			}
		}
	}
	return b.String()
}
