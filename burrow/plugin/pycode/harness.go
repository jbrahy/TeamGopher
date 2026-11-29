package pycode

import (
	"bytes"
	"embed"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"text/template"
	"unicode/utf8"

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
	Attrs       string
}

// allowedImports are the standard-library modules a body may import.
var allowedImports = []string{
	"__future__", "base64", "binascii", "bisect", "collections", "collections.abc", "copy", "dataclasses", "decimal", "enum",
	"fractions", "functools", "hashlib", "heapq", "hmac", "itertools", "json", "math", "operator", "re",
	"statistics", "string", "struct", "textwrap", "typing", "unicodedata", "zlib",
}

// forbiddenNames are builtins a body may not mention.
var forbiddenNames = []string{
	"__import__", "eval", "exec", "compile", "open", "input", "breakpoint", "globals", "locals", "vars",
	"getattr", "setattr", "delattr", "exit", "quit", "help", "dir", "type", "memoryview",
}

// forbiddenAttrs are attribute names, beyond any starting with an underscore,
// that give access to modules, frames or dynamic attribute lookup.
var forbiddenAttrs = []string{
	"sys", "os", "modules", "builtins", "attrgetter", "methodcaller", "Formatter", "get_field",
	"f_locals", "f_globals", "gi_frame", "cr_frame",
	"get_type_hints", "ForwardRef", "evaluate_forward_ref",
}

var allowedSet = func() map[string]bool {
	m := map[string]bool{}
	for _, n := range allowedImports {
		m[n] = true
	}
	return m
}()

var forbiddenAttrSet = func() map[string]bool {
	m := map[string]bool{}
	for _, n := range forbiddenAttrs {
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
	d.Attrs = tupleLiteral(quoteAll(forbiddenAttrs))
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
	importRe     = regexp.MustCompile(`^\s*import\s+(.+)$`)
	fromRe       = regexp.MustCompile(`^\s*from\s+(\.*[A-Za-z_][\w.]*|\.+)\s+import\b`)
	attrRe       = regexp.MustCompile(`\.\s*(_\w*|(?:` + strings.Join(forbiddenAttrs, "|") + `)\b)`)
	attrAccessRe = regexp.MustCompile(`\.\s*\w+`)
	dunderName   = regexp.MustCompile(`(?:^|[^.\w])(__\w+__)`)
	nameRes      = compileNames()
	runDefRe     = regexp.MustCompile(`(?m)^def\s+run\s*\(`)
	runOtherRe   = regexp.MustCompile(`(?m)^(?:run\s*(?:=[^=]|:|,|[-+*/|&@%]=)|(?:async\s+def|class)\s+run\b|import\s+run\b|(?:import|from)\b.*\bas\s+run\b|from\s+\S+\s+import\b.*\brun\b)`)
	identHead    = regexp.MustCompile(`^\s*(\*{0,2}[A-Za-z_]\w*)`)
	defRe        = regexp.MustCompile(`^\s*(?:async\s+)?def\s+\w+\s*\(`)
	varAnnRe     = regexp.MustCompile(`^\s*([A-Za-z_][\w.]*)\s*:\s*(\S.*)$`)
	encodingRe   = regexp.MustCompile(`^[ \t\f]*#.*?coding[:=][ \t]*([-\w.]+)`)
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
	if !utf8.Valid(body) {
		return errors.New("body must be valid UTF-8")
	}
	if enc := sourceEncoding(body); enc != "" && enc != "utf-8" && enc != "utf8" {
		return fmt.Errorf("unsupported source encoding %q", enc)
	}
	lines := codeLines(body)
	if n, ok := stringAnnotation(lines); ok {
		return fmt.Errorf("body.py:%d: string-literal annotation not allowed", n)
	}
	fromMod := "" // set while a parenthesized from-import spans lines
	for i, line := range lines {
		prefix := fmt.Sprintf("body.py:%d: ", i+1)
		if fromMod != "" {
			if err := checkImported(prefix, fromMod, line); err != nil {
				return err
			}
			if strings.Contains(line, ")") {
				fromMod = ""
			}
		}
		if m := importRe.FindStringSubmatchIndex(line); m != nil {
			clause := line[m[2]:m[3]]
			rest := ""
			if semi := strings.Index(clause, ";"); semi >= 0 {
				clause, rest = clause[:semi], clause[semi+1:]
			}
			for _, part := range strings.Split(clause, ",") {
				fields := strings.Fields(part)
				if len(fields) > 0 && !allowedSet[fields[0]] {
					return fmt.Errorf("%simport not allowed: %s", prefix, fields[0])
				}
			}
			line = rest
		}
		if m := fromRe.FindStringSubmatchIndex(line); m != nil {
			if mod := line[m[2]:m[3]]; !allowedSet[mod] {
				return fmt.Errorf("%simport not allowed: %s", prefix, mod)
			} else {
				clause := line[m[1]:]
				if err := checkImported(prefix, mod, clause); err != nil {
					return err
				}
				if strings.Contains(clause, "(") && !strings.Contains(clause, ")") {
					fromMod = mod
				}
			}
			line = line[:m[2]] + line[m[3]:]
		}
		bare := attrAccessRe.ReplaceAllString(line, ".")
		for _, n := range forbiddenNames {
			if nameRes[n].MatchString(bare) {
				return fmt.Errorf("%sname not allowed: %s", prefix, n)
			}
		}
		if m := dunderName.FindStringSubmatch(bare); m != nil {
			return fmt.Errorf("%sname not allowed: %s", prefix, m[1])
		}
		if m := attrRe.FindStringSubmatch(line); m != nil {
			return fmt.Errorf("%sattribute not allowed: %s", prefix, m[1])
		}
	}
	return nil
}

// checkImported rejects names a from-import brings in from mod that are
// forbidden attributes, start with an underscore or are a star import.
func checkImported(prefix, mod, clause string) error {
	if semi := strings.Index(clause, ";"); semi >= 0 {
		clause = clause[:semi]
	}
	clause = strings.NewReplacer("(", " ", ")", " ").Replace(clause)
	for _, part := range strings.Split(clause, ",") {
		fields := strings.Fields(part)
		if len(fields) == 0 {
			continue
		}
		if n := fields[0]; n == "*" || forbiddenAttrSet[n] || strings.HasPrefix(n, "_") {
			return fmt.Errorf("%simport not allowed: %s.%s", prefix, mod, n)
		}
	}
	return nil
}

// stringAnnotation reports the line of the first annotation that holds a
// string literal: a parameter, return or variable annotation. Strings are
// already blanked to "" in lines, so any double quote is a string.
func stringAnnotation(lines []string) (int, bool) {
	depth := 0
	for i, line := range lines {
		if depth == 0 {
			if loc := defRe.FindStringIndex(line); loc != nil {
				if sigHasString(lines, i, loc[1]-1) {
					return i + 1, true
				}
			} else if m := varAnnRe.FindStringSubmatch(line); m != nil && !stmtKeywords[m[1]] {
				if annotationHasString(m[2]) {
					return i + 1, true
				}
			}
		}
		depth += bracketDelta(line)
		if depth < 0 {
			depth = 0
		}
	}
	return 0, false
}

var stmtKeywords = map[string]bool{
	"if": true, "elif": true, "else": true, "try": true, "except": true, "finally": true, "while": true,
	"for": true, "with": true, "class": true, "lambda": true, "match": true, "case": true, "async": true, "def": true,
}

func bracketDelta(line string) int {
	d := 0
	for _, c := range line {
		switch c {
		case '(', '[', '{':
			d++
		case ')', ']', '}':
			d--
		}
	}
	return d
}

// annotationHasString reports a string in a variable annotation, which ends
// at the first = outside brackets.
func annotationHasString(s string) bool {
	depth := 0
	for _, c := range s {
		switch {
		case c == '(' || c == '[' || c == '{':
			depth++
		case c == ')' || c == ']' || c == '}':
			depth--
		case c == '=' && depth <= 0:
			return false
		case c == '"':
			return true
		}
	}
	return false
}

// sigHasString scans a def whose opening parenthesis is at lines[i][col] for a
// string in a parameter annotation (after a colon at the top level of the
// parameter list, up to the next comma or =) or in the return annotation.
func sigHasString(lines []string, i, col int) bool {
	depth, inAnno := 0, false
	for ; i < len(lines); i, col = i+1, 0 {
		line := lines[i]
		for j := col; j < len(line); j++ {
			switch c := line[j]; {
			case c == '(' || c == '[' || c == '{':
				depth++
			case c == ')' || c == ']' || c == '}':
				depth--
				if depth == 0 {
					rest := line[j+1:]
					arrow := strings.Index(rest, "->")
					if arrow < 0 {
						return false
					}
					d := 0
					for _, r := range rest[arrow+2:] {
						switch {
						case r == '(' || r == '[' || r == '{':
							d++
						case r == ')' || r == ']' || r == '}':
							d--
						case r == ':' && d == 0:
							return false
						case r == '"':
							return true
						}
					}
					return false
				}
			case c == ':' && depth == 1:
				inAnno = true
			case (c == ',' || c == '=') && depth == 1:
				inAnno = false
			case c == '"' && inAnno:
				return true
			}
		}
	}
	return false
}

// sourceEncoding returns the normalized encoding named by a PEP 263 cookie in
// the first two lines, or "".
func sourceEncoding(body []byte) string {
	for i, line := range strings.SplitN(string(body), "\n", 3) {
		if i == 2 {
			break
		}
		if m := encodingRe.FindStringSubmatch(line); m != nil {
			return strings.ReplaceAll(strings.ToLower(m[1]), "_", "-")
		}
	}
	return ""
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
	if loc != nil && len(runDefRe.FindAllStringIndex(src, -1))+len(runOtherRe.FindAllStringIndex(src, -1)) > 1 {
		return errors.New("run must be defined exactly once, as a top-level def")
	}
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
