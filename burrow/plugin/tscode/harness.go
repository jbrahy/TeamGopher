package tscode

import (
	"bytes"
	"embed"
	"encoding/json"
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

// Dialect is the source language of a body the Deno harness runs. The two
// dialects share the harness, the lint plug-in, the predefined globals and the
// value mapping; they differ in the body file name and in the static check.
type Dialect struct {
	bodyFile string
	typed    bool // the body has type annotations and is type-checked strictly
}

var (
	// TypeScript bodies are type-checked in strict mode against the contract signature.
	TypeScript = Dialect{bodyFile: "body.ts", typed: true}
	// JavaScript bodies are plain JavaScript: TypeScript syntax does not parse, and
	// the type check is the compiler's JavaScript check (checkJs) with inferred types.
	JavaScript = Dialect{bodyFile: "body.js"}
)

// BodyFile returns the file name the body is stored under.
func (d Dialect) BodyFile() string { return d.bodyFile }

type templateData struct {
	BodyFile   string
	Params     []string // camel-case input names, in order
	ParamTypes []string // TypeScript types of the inputs
	Outputs    []string // TypeScript types of the outputs
	Failures   []failConst
	InTypes    string // JSON array of input descriptors
	OutTypes   string
	FailList   string // JSON array of [constant, value] pairs
	FailKinds  string // TypeScript union of the failure kinds, or never
	ParamsJSON string
	NamesJSON  string
	AttrsJSON  string
	SigParams  string // "a: string, b: number"
	SigReturn  string // return type sig.ts checks run against
}

// forbiddenNames are globals and names a body may not mention: the host, the
// clock, randomness, timers, I/O, dynamic code and reflection.
var forbiddenNames = []string{
	"Deno", "globalThis", "window", "self", "global", "process", "Buffer", "require", "module", "exports", "Bun",
	"eval", "Function", "Reflect", "Proxy", "arguments",
	"Date", "Temporal", "Intl", "performance", "crypto", "navigator", "location",
	"WeakRef", "FinalizationRegistry", "SharedArrayBuffer", "Atomics", "WebAssembly",
	"setTimeout", "setInterval", "setImmediate", "clearTimeout", "clearInterval", "clearImmediate", "queueMicrotask", "Promise",
	"fetch", "Request", "Response", "Headers", "WebSocket", "EventSource", "XMLHttpRequest", "Worker", "MessageChannel",
	"BroadcastChannel", "localStorage", "sessionStorage", "caches", "indexedDB",
	"alert", "confirm", "prompt", "close", "addEventListener", "removeEventListener", "dispatchEvent", "reportError", "postMessage",
}

// forbiddenAttrs are property names, beyond any starting with two underscores,
// that reach constructors, prototypes, stack frames or randomness.
var forbiddenAttrs = []string{
	"constructor", "prototype", "caller", "callee", "arguments", "random",
	"getPrototypeOf", "setPrototypeOf", "defineProperty", "defineProperties",
	"getOwnPropertyDescriptor", "getOwnPropertyDescriptors",
	"prepareStackTrace", "captureStackTrace", "stackTraceLimit",
}

var forbiddenSet = func() map[string]bool {
	m := map[string]bool{}
	for _, n := range forbiddenNames {
		m[n] = true
	}
	return m
}()

// Generate returns the TypeScript project that runs body against the contract:
// body.ts (the body verbatim), lint.js (the deno lint plug-in that checks the
// body's syntax tree), deno.json (lint and strict compiler settings with only
// the ECMAScript library), burrow.d.ts (the predefined globals), sig.ts (which
// type-checks run against the contract signature) and harness.js (the
// stdin/stdout harness). Output lists are never null: null or undefined where a
// list, map or bytes is expected encodes as [], {} and an empty string at any
// depth; optional outputs stay null.
func Generate(c contract.Contract, body []byte) (plugin.Project, error) {
	return TypeScript.Generate(c, body)
}

// Generate returns the project that runs a body of this dialect against the
// contract. The files are those of the package-level Generate, with the body
// under BodyFile; a JavaScript project has compiler settings for checking
// JavaScript in deno.json.
func (d Dialect) Generate(c contract.Contract, body []byte) (plugin.Project, error) {
	if len(c.Effects) > 0 {
		return plugin.Project{}, plugin.InputError(errors.New("effects not supported"), true)
	}
	data, err := d.buildData(c)
	if err != nil {
		return plugin.Project{}, plugin.InputError(err, true)
	}
	if err := d.Lint(body); err != nil {
		return plugin.Project{}, plugin.InputError(err, false)
	}
	if err := checkRun(body, data.Params); err != nil {
		return plugin.Project{}, plugin.InputError(err, false)
	}
	config := "deno.json.tmpl"
	if !d.typed {
		config = "deno.javascript.json.tmpl"
	}
	files := map[string][]byte{d.bodyFile: append([]byte(nil), body...)}
	for out, tmpl := range map[string]string{
		"harness.js":  "harness.js.tmpl",
		"lint.js":     "lint.js.tmpl",
		"deno.json":   config,
		"burrow.d.ts": "burrow.d.ts.tmpl",
		"sig.ts":      "sig.ts.tmpl",
	} {
		var buf bytes.Buffer
		if err := templates.ExecuteTemplate(&buf, tmpl, data); err != nil {
			return plugin.Project{}, fmt.Errorf("render %s: %w", out, err)
		}
		files[out] = buf.Bytes()
	}
	return plugin.Project{Files: files}, nil
}

func (dialect Dialect) buildData(c contract.Contract) (templateData, error) {
	d := templateData{BodyFile: dialect.bodyFile}
	seen := map[string]bool{}
	var ins, outs []any
	for i, in := range c.Inputs {
		t, err := contract.ParseType(in.Type)
		if err != nil {
			return d, fmt.Errorf("input %d type: %w", i, err)
		}
		ts, err := TSType(t)
		if err != nil {
			return d, fmt.Errorf("input %d type: %w", i, err)
		}
		desc, err := descriptor(t)
		if err != nil {
			return d, fmt.Errorf("input %d type: %w", i, err)
		}
		name := Camel(in.Name)
		if seen[name] {
			return d, errors.New("duplicate input name")
		}
		seen[name] = true
		d.Params = append(d.Params, name)
		d.ParamTypes = append(d.ParamTypes, ts)
		ins = append(ins, desc)
	}
	for i, o := range c.Outputs {
		t, err := contract.ParseType(o)
		if err != nil {
			return d, fmt.Errorf("output %d: %w", i, err)
		}
		ts, err := TSType(t)
		if err != nil {
			return d, fmt.Errorf("output %d: %w", i, err)
		}
		desc, err := descriptor(t)
		if err != nil {
			return d, fmt.Errorf("output %d: %w", i, err)
		}
		d.Outputs = append(d.Outputs, ts)
		outs = append(outs, desc)
	}
	seen = map[string]bool{}
	var pairs [][2]string
	var kinds []string
	for _, f := range c.Failures {
		name := "FAIL_" + strings.ToUpper(strings.TrimSuffix(snakeOf(f), "_"))
		if seen[name] {
			return d, errors.New("duplicate failure constant")
		}
		seen[name] = true
		d.Failures = append(d.Failures, failConst{Const: name, Value: jsonString(f)})
		pairs = append(pairs, [2]string{name, f})
		kinds = append(kinds, jsonString(f))
	}
	d.FailKinds = "never"
	if len(kinds) > 0 {
		d.FailKinds = strings.Join(kinds, " | ")
	}
	params := make([]string, len(d.Params))
	for i, p := range d.Params {
		params[i] = p + ": " + d.ParamTypes[i]
	}
	d.SigParams = strings.Join(params, ", ")
	d.SigReturn = returnType(d.Outputs)
	if !dialect.typed && len(d.Outputs) > 1 {
		// An array literal in JavaScript is inferred as an array, never as a tuple.
		d.SigReturn = "Array<" + strings.Join(d.Outputs, " | ") + ">"
	}
	for _, v := range []struct {
		dst *string
		val any
	}{
		{&d.InTypes, nonNil(ins)}, {&d.OutTypes, nonNil(outs)}, {&d.FailList, nonNilPairs(pairs)},
		{&d.ParamsJSON, nonNilStrings(d.Params)}, {&d.NamesJSON, forbiddenNames}, {&d.AttrsJSON, forbiddenAttrs},
	} {
		b, err := json.Marshal(v.val)
		if err != nil {
			return d, err
		}
		*v.dst = string(b)
	}
	return d, nil
}

func nonNil(v []any) []any {
	if v == nil {
		return []any{}
	}
	return v
}

func nonNilPairs(v [][2]string) [][2]string {
	if v == nil {
		return [][2]string{}
	}
	return v
}

func nonNilStrings(v []string) []string {
	if v == nil {
		return []string{}
	}
	return v
}

// returnType is the TypeScript return type of run: void, the single output
// type, or a tuple of the outputs.
func returnType(outputs []string) string {
	switch len(outputs) {
	case 0:
		return "void"
	case 1:
		return outputs[0]
	}
	return "[" + strings.Join(outputs, ", ") + "]"
}

// snakeOf converts a failure name to lower snake case words for its constant,
// with the same word splitting as Camel.
func snakeOf(name string) string {
	var b strings.Builder
	for i := 0; i < len(name); i++ {
		c := name[i]
		switch {
		case c >= 'A' && c <= 'Z':
			if i > 0 && b.Len() > 0 && (name[i-1] >= 'a' && name[i-1] <= 'z' || name[i-1] >= '0' && name[i-1] <= '9') {
				b.WriteByte('_')
			}
			b.WriteByte(c + 'a' - 'A')
		case c >= 'a' && c <= 'z' || c >= '0' && c <= '9':
			b.WriteByte(c)
		default:
			if b.Len() > 0 && !strings.HasSuffix(b.String(), "_") {
				b.WriteByte('_')
			}
		}
	}
	s := strings.Trim(b.String(), "_")
	if s == "" {
		return "x"
	}
	return s
}

// jsonString returns s as a JSON string literal, which is also a JavaScript and
// TypeScript string literal.
func jsonString(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

var (
	directiveRe   = regexp.MustCompile(directivePattern)
	bracketAttrRe = regexp.MustCompile(`\[\s*['"` + "`" + `](` + strings.Join(forbiddenAttrs, "|") + `|__[\w$]*)['"` + "`" + `]\s*\]`)
	importRe      = regexp.MustCompile(`(?:^|[^.\w$])import(?:[^\w$]|$)`)
	exportRe      = regexp.MustCompile(`(?:^|[^.\w$])export(?:[^\w$]|$)`)
	runExportRe   = regexp.MustCompile(`^export\s+function\s+run\s*\(`)
	attrAccessRe  = regexp.MustCompile(`\.\s*[\w$]+`)
	attrRe        = regexp.MustCompile(`\.\s*(` + strings.Join(forbiddenAttrs, "|") + `|__[\w$]*)(?:[^\w$]|$)`)
	dunderRe      = regexp.MustCompile(`(?:^|[^.\w$])(__[\w$]*)`)
	asyncRe       = regexp.MustCompile(`(?:^|[^.\w$])async(?:[^\w$]|$)`)
	awaitRe       = regexp.MustCompile(`(?:^|[^.\w$])await(?:[^\w$]|$)`)
	anyRe         = regexp.MustCompile(`(?:[:<|&,]|\bas)\s*any(?:[^\w$]|$)|(?:^|[^.\w$])any\s*\[\s*\]`)
	declareRe     = regexp.MustCompile(`(?:^|[^.\w$])declare\s+(?:const|let|var|function|class|global|module|namespace|enum|type|interface|abstract)(?:[^\w$]|$)`)
	namespaceRe   = regexp.MustCompile(`^\s*(?:namespace|module)\s+[\w$."']+\s*\{`)
	nameRes       = func() map[string]*regexp.Regexp {
		m := map[string]*regexp.Regexp{}
		for _, n := range forbiddenNames {
			m[n] = regexp.MustCompile(`(?:^|[^.\w$])` + regexp.QuoteMeta(n) + `(?:[^\w$]|$)`)
		}
		return m
	}()
	runDefRe   = regexp.MustCompile(`(?m)^export\s+function\s+run\s*\(`)
	runOtherRe = regexp.MustCompile(`(?m)(?:^|[^.\w$])(?:function\s*\*?\s*run|(?:const|let|var|class|enum)\s+run)(?:[^\w$]|$)|(?:^|[^.\w$])run\s*(?:\*\*|<<|>>>?|&&|\|\||\?\?|[-+*/%&|^])?=(?:[^=>]|$)|(?:^|[^.\w$])run\s*(?:\+\+|--)|(?:\+\+|--)\s*run(?:[^\w$]|$)`)
	paramRe    = regexp.MustCompile(`^\s*(\.\.\.)?\s*([A-Za-z_$][\w$]*)\s*(\?)?`)
)

// Lint is the line-based defense-in-depth check. The deno lint plug-in in the
// sandbox (lint.js), which walks the syntax tree, and the type check are
// authoritative. The rules about type syntax (any, declare, namespace) apply to
// TypeScript only: in JavaScript that syntax does not parse.
func (d Dialect) Lint(body []byte) error {
	if !utf8.Valid(body) {
		return errors.New("body must be valid UTF-8")
	}
	raw := strings.Split(strings.ReplaceAll(string(body), "\r\n", "\n"), "\n")
	for i, line := range raw {
		prefix := fmt.Sprintf("%s:%d: ", d.bodyFile, i+1)
		if m := directiveRe.FindString(line); m != "" {
			return fmt.Errorf("%sdirective not allowed: %s", prefix, m)
		}
		if m := bracketAttrRe.FindStringSubmatch(line); m != nil {
			return fmt.Errorf("%sattribute not allowed: %s", prefix, m[1])
		}
	}
	for i, line := range codeLines(body) {
		prefix := fmt.Sprintf("%s:%d: ", d.bodyFile, i+1)
		if importRe.MatchString(line) {
			return fmt.Errorf("%simport not allowed", prefix)
		}
		if exportRe.MatchString(line) && !runExportRe.MatchString(line) {
			return fmt.Errorf("%sexport not allowed: only export function run", prefix)
		}
		if d.typed && declareRe.MatchString(line) {
			return fmt.Errorf("%sdeclare not allowed", prefix)
		}
		if d.typed && namespaceRe.MatchString(line) {
			return fmt.Errorf("%snamespace not allowed", prefix)
		}
		if asyncRe.MatchString(line) {
			return fmt.Errorf("%sasync not allowed", prefix)
		}
		if awaitRe.MatchString(line) {
			return fmt.Errorf("%sawait not allowed", prefix)
		}
		if d.typed && anyRe.MatchString(line) {
			return fmt.Errorf("%stype any not allowed", prefix)
		}
		bare := attrAccessRe.ReplaceAllString(line, ".")
		for _, n := range forbiddenNames {
			if nameRes[n].MatchString(bare) {
				return fmt.Errorf("%sname not allowed: %s", prefix, n)
			}
		}
		if m := dunderRe.FindStringSubmatch(bare); m != nil {
			return fmt.Errorf("%sname not allowed: %s", prefix, m[1])
		}
		if m := attrRe.FindStringSubmatch(line); m != nil {
			return fmt.Errorf("%sattribute not allowed: %s", prefix, m[1])
		}
	}
	return nil
}

// regexPrev holds the characters after which a slash starts a regular
// expression literal rather than a division.
const regexPrev = "(,=:[!&|?{};+-*%<>~^"

var regexKeywords = map[string]bool{"return": true, "typeof": true, "case": true, "do": true, "else": true, "in": true,
	"of": true, "void": true, "throw": true, "new": true, "delete": true, "yield": true, "await": true, "instanceof": true}

// codeLines returns the body's lines with comments and the contents of string,
// template and regular expression literals blanked, so the regexes see code
// only. Template substitutions (${...}) stay code. Line numbers are preserved.
// Telling a regular expression from a division is a heuristic; the syntax tree
// check in the sandbox is authoritative.
func codeLines(body []byte) []string {
	src := strings.ReplaceAll(string(body), "\r\n", "\n")
	var b strings.Builder
	var tmpl []int // brace depth at which each open template substitution started
	depth := 0
	lastWord := func() string {
		s := strings.TrimRight(b.String(), " \t\n")
		i := len(s)
		for i > 0 && (isIdent(s[i-1])) {
			i--
		}
		return s[i:]
	}
	prevChar := func() byte {
		s := strings.TrimRight(b.String(), " \t\n")
		if s == "" {
			return 0
		}
		return s[len(s)-1]
	}
	// keepNewlines writes the newlines of s, so blanked text keeps line numbers.
	keepNewlines := func(s string) { b.WriteString(strings.Repeat("\n", strings.Count(s, "\n"))) }
	// template scans template text from i (just after a backquote or a closing brace of a
	// substitution) and returns the index after the closing backquote or after "${".
	template := func(i int) int {
		start := i
		for i < len(src) {
			switch {
			case src[i] == '\\':
				i += 2
				continue
			case src[i] == '`':
				keepNewlines(src[start:i])
				b.WriteByte('`')
				return i + 1
			case strings.HasPrefix(src[i:], "${"):
				keepNewlines(src[start:i])
				b.WriteString("${")
				tmpl = append(tmpl, depth)
				depth++
				return i + 2
			}
			i++
		}
		keepNewlines(src[start:min(i, len(src))])
		return len(src)
	}
	for i := 0; i < len(src); {
		c := src[i]
		switch {
		case strings.HasPrefix(src[i:], "//"):
			j := strings.IndexByte(src[i:], '\n')
			if j < 0 {
				i = len(src)
			} else {
				i += j
			}
		case strings.HasPrefix(src[i:], "/*"):
			j := strings.Index(src[i+2:], "*/")
			end := len(src)
			if j >= 0 {
				end = i + 2 + j + 2
			}
			keepNewlines(src[i:end])
			b.WriteByte(' ')
			i = end
		case c == '"' || c == '\'':
			j := i + 1
			for j < len(src) && src[j] != c && src[j] != '\n' {
				if src[j] == '\\' {
					j++
				}
				j++
			}
			b.WriteString(`""`)
			i = j + 1
		case c == '`':
			b.WriteByte('`')
			i = template(i + 1)
		case c == '/' && (strings.IndexByte(regexPrev, prevChar()) >= 0 || prevChar() == 0 || regexKeywords[lastWord()]):
			j, class := i+1, false
			for j < len(src) && src[j] != '\n' {
				if src[j] == '\\' {
					j += 2
					continue
				}
				if src[j] == '[' {
					class = true
				} else if src[j] == ']' {
					class = false
				} else if src[j] == '/' && !class {
					break
				}
				j++
			}
			j++
			for j < len(src) && isIdent(src[j]) {
				j++
			}
			b.WriteString(`""`)
			i = min(j, len(src))
		case c == '{':
			depth++
			b.WriteByte(c)
			i++
		case c == '}':
			depth--
			if n := len(tmpl); n > 0 && tmpl[n-1] == depth {
				tmpl = tmpl[:n-1]
				b.WriteByte('}')
				i = template(i + 1)
				continue
			}
			b.WriteByte(c)
			i++
		default:
			b.WriteByte(c)
			i++
		}
	}
	return strings.Split(b.String(), "\n")
}

func isIdent(c byte) bool {
	return c == '_' || c == '$' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c >= 0x80
}

// checkRun requires one top-level export function run whose parameter names
// equal want, in order, with no defaults, rest or optional parameters, and no
// other binding of or assignment to run.
func checkRun(body []byte, want []string) error {
	src := strings.Join(codeLines(body), "\n")
	wantList := "(" + strings.Join(want, ", ") + ")"
	locs := runDefRe.FindAllStringIndex(src, -1)
	if len(locs) == 0 {
		return fmt.Errorf("body must define top-level export function run%s", wantList)
	}
	if len(locs)+len(runOtherRe.FindAllStringIndex(src, -1)) > 2 {
		return errors.New("run must be defined exactly once, as a top-level export function")
	}
	rest := src[locs[0][1]:]
	depth, end := 1, -1
	for i := 0; i < len(rest) && end < 0; i++ {
		switch {
		case strings.HasPrefix(rest[i:], "=>"):
			i++
		case strings.IndexByte("([{<", rest[i]) >= 0:
			depth++
		case strings.IndexByte(")]}>", rest[i]) >= 0:
			depth--
			if depth == 0 {
				end = i
			}
		}
	}
	if end < 0 {
		return fmt.Errorf("body must define top-level export function run%s", wantList)
	}
	params := rest[:end]
	var got []string
	flush := func(part string) {
		if strings.TrimSpace(part) == "" {
			return
		}
		name := strings.TrimSpace(part)
		if m := paramRe.FindStringSubmatch(part); m != nil {
			name = m[1] + m[2] + m[3]
		}
		if top := topLevel(part); strings.Contains(strings.ReplaceAll(top, "=>", ""), "=") {
			name += "=default"
		}
		got = append(got, name)
	}
	depth, start := 0, 0
	for i := 0; i < len(params); i++ {
		switch {
		case strings.HasPrefix(params[i:], "=>"):
			i++
		case strings.IndexByte("([{<", params[i]) >= 0:
			depth++
		case strings.IndexByte(")]}>", params[i]) >= 0:
			depth--
		case params[i] == ',' && depth == 0:
			flush(params[start:i])
			start = i + 1
		}
	}
	flush(params[start:])
	if strings.Join(got, ",") != strings.Join(want, ",") {
		return fmt.Errorf("export function run parameters (%s) must be %s", strings.Join(got, ", "), wantList)
	}
	return nil
}

// topLevel returns the parameter text with bracketed parts removed.
func topLevel(s string) string {
	var b strings.Builder
	depth := 0
	for i := 0; i < len(s); i++ {
		switch {
		case strings.HasPrefix(s[i:], "=>"):
			if depth == 0 {
				b.WriteString("=>")
			}
			i++
		case strings.IndexByte("([{<", s[i]) >= 0:
			depth++
		case strings.IndexByte(")]}>", s[i]) >= 0:
			depth--
		default:
			if depth == 0 {
				b.WriteByte(s[i])
			}
		}
	}
	return b.String()
}
