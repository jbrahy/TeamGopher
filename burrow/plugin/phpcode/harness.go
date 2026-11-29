package phpcode

import (
	"bytes"
	"embed"
	"errors"
	"fmt"
	"regexp"
	"strconv"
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
	Params       []string // variable names without the dollar sign, in order
	ParamTypes   []string
	InTypes      string // PHP array literal of input descriptors
	OutTypes     string
	Outputs      []string
	Failures     []failConst
	ParamsLit    string
	Calls        string
	CallPrefixes string
	Words        string
	Vars         string
	Classes      string
	ClassPrefix  string
	Literals     string
	Magic        string
	Reserved     string
	Casts        string
}

// callNames are functions a body may not call (matched case-insensitively,
// not after ->, ?->, :: or function).
var callNames = []string{
	"assert", "exec", "shell_exec", "system", "passthru", "popen", "proc_open", "fsockopen", "pfsockopen",
	"dl", "putenv", "getenv", "ini_set", "ini_get", "ini_alter", "ini_restore", "ini_get_all", "set_include_path",
	"get_include_path", "mail", "header", "header_remove", "headers_sent", "setcookie", "setrawcookie", "http_response_code",
	"phpinfo", "call_user_func", "call_user_func_array", "forward_static_call", "forward_static_call_array",
	"create_function", "extract", "parse_str", "unserialize", "constant", "define", "get_resources",
	"error_log", "trigger_error", "user_error", "error_reporting", "register_shutdown_function",
	"register_tick_function", "set_error_handler", "restore_error_handler", "set_exception_handler",
	"restore_exception_handler", "assert_options", "sleep", "usleep", "time_nanosleep", "time_sleep_until",
	"set_time_limit", "ignore_user_abort", "connection_abort", "flush", "readline",
	"fopen", "fclose", "fread", "fwrite", "fputs", "fgets", "fgetc", "fgetcsv", "fputcsv", "fscanf", "fpassthru",
	"fflush", "feof", "fseek", "ftell", "rewind", "ftruncate", "flock", "fstat", "tmpfile", "tempnam",
	"file", "file_get_contents", "file_put_contents", "readfile", "unlink", "rename", "copy", "touch", "mkdir", "rmdir",
	"chmod", "chown", "chgrp", "symlink", "link", "readlink", "glob", "scandir", "opendir", "readdir", "closedir",
	"rewinddir", "dir", "chdir", "chroot", "getcwd", "realpath", "file_exists", "is_file", "is_dir", "is_readable",
	"is_writable", "is_writeable", "fileperms", "filesize", "filemtime", "fileatime", "filectime", "stat", "lstat",
	"parse_ini_file", "highlight_file", "show_source", "php_strip_whitespace", "move_uploaded_file",
	"printf", "vprintf", "fprintf", "vfprintf", "print_r", "var_dump", "var_export", "debug_zval_dump",
	"debug_print_backtrace", "gethostbyname", "gethostbyaddr", "dns_get_record", "checkdnsrr", "getmxrr",
	"net_get_interfaces", "pcntl_exec", "pcntl_fork", "stream_socket_client", "stream_socket_server", "socket_create",
	"curl_init", "curl_exec",
}

// callPrefixes are function name prefixes a body may not call.
var callPrefixes = []string{
	"ob_", "stream_", "socket_", "curl_", "pcntl_", "posix_", "proc_", "openssl_", "session_", "mysqli_",
	"apache_", "libxml_", "ftp_", "spl_autoload",
}

// forbiddenWords are names a body may not mention at all.
var forbiddenWords = []string{
	"include", "require", "include_once", "require_once", "exit", "die", "eval", "echo", "print", "namespace",
	"global", "stdin", "stdout", "stderr", "bindto", "call", "fromcallable", "__halt_compiler",
	"burrowharness", "burrow_load_body",
}

// forbiddenVars are variable names (lower case, no dollar sign) a body may not use.
var forbiddenVars = []string{
	"globals", "_server", "_env", "_get", "_post", "_files", "_cookie", "_request", "_session", "argv", "argc",
	"http_response_header", "php_errormsg",
}

// forbiddenClasses are class names a body may not mention.
var forbiddenClasses = []string{
	"closure", "splfileobject", "splfileinfo", "spltempfileobject", "directoryiterator", "filesystemiterator",
	"recursivedirectoryiterator", "globiterator", "phar", "phardata", "ziparchive", "pdo", "mysqli", "sqlite3",
	"domdocument", "simplexmlelement", "xmlreader", "xmlwriter", "curlfile",
}

// classPrefixes are class name prefixes a body may not mention.
var classPrefixes = []string{"reflection"}

// literalCalls are function names that a string literal may not equal, so
// that a string callable cannot name them.
var literalCalls = []string{
	"assert", "exec", "shell_exec", "system", "passthru", "popen", "proc_open", "pcntl_exec", "pcntl_fork",
	"fsockopen", "pfsockopen", "dl", "putenv", "getenv", "ini_set", "call_user_func", "call_user_func_array",
	"forward_static_call", "extract", "parse_str", "unserialize", "constant", "get_resources", "register_shutdown_function",
	"set_error_handler", "set_exception_handler", "fopen", "file_get_contents", "file_put_contents", "readfile", "unlink",
	"mkdir", "rmdir", "scandir", "opendir", "chmod", "symlink", "stream_socket_client", "stream_socket_server",
	"socket_create", "curl_init", "curl_exec", "ob_start", "eval", "create_function",
}

// allowedMagic are the only names starting with two underscores a body may use.
var allowedMagic = []string{"__construct", "__tostring"}

// reservedNames are the functions and classes the harness declares; a body
// may not declare them at any depth.
var reservedNames = []string{"fail", "burrowfailure", "burrowharness", "burrow_load_body"}

// castWords are the type names of PHP cast operators such as (int).
var castWords = []string{"int", "integer", "bool", "boolean", "float", "double", "real", "string", "binary", "array", "object", "unset"}

func setOf(list []string) map[string]bool {
	m := make(map[string]bool, len(list))
	for _, n := range list {
		m[n] = true
	}
	return m
}

var (
	callSet     = setOf(callNames)
	wordSet     = setOf(forbiddenWords)
	varSet      = setOf(forbiddenVars)
	classSet    = setOf(forbiddenClasses)
	literalSet  = setOf(literalCalls)
	magicSet    = setOf(allowedMagic)
	reservedSet = setOf(reservedNames)
	castSet     = setOf(castWords)
)

// Generate returns the PHP project that runs body against the contract:
// body.php (the body verbatim), check.php (the token lint that exits 97) and
// harness.php (the stdin/stdout harness). Output lists are never null: null
// where a list, map or bytes is expected encodes as [], {} and an empty
// string at any depth; optional outputs stay null.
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
	files := map[string][]byte{"body.php": append([]byte(nil), body...)}
	for out, tmpl := range map[string]string{"check.php": "check.php.tmpl", "harness.php": "harness.php.tmpl"} {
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
		typ, err := PhpType(t)
		if err != nil {
			return d, fmt.Errorf("input %d type: %w", i, err)
		}
		desc, err := descriptor(t)
		if err != nil {
			return d, fmt.Errorf("input %d type: %w", i, err)
		}
		name := VarName(in.Name)
		if seen[name] {
			return d, errors.New("duplicate input name")
		}
		seen[name] = true
		d.Params = append(d.Params, name)
		d.ParamTypes = append(d.ParamTypes, typ)
		descs = append(descs, desc)
	}
	d.InTypes = listLiteral(descs)
	descs = nil
	for i, o := range c.Outputs {
		t, err := contract.ParseType(o)
		if err != nil {
			return d, fmt.Errorf("output %d: %w", i, err)
		}
		typ, err := PhpType(t)
		if err != nil {
			return d, fmt.Errorf("output %d: %w", i, err)
		}
		desc, err := descriptor(t)
		if err != nil {
			return d, fmt.Errorf("output %d: %w", i, err)
		}
		d.Outputs = append(d.Outputs, typ)
		descs = append(descs, desc)
	}
	d.OutTypes = listLiteral(descs)
	seen = map[string]bool{}
	for _, f := range c.Failures {
		name := "FAIL_" + strings.ToUpper(strings.TrimSuffix(VarName(f), "_"))
		if seen[name] {
			return d, errors.New("duplicate failure constant")
		}
		seen[name] = true
		d.Failures = append(d.Failures, failConst{Const: name, Value: phpString(f)})
	}
	d.ParamsLit = listLiteral(quoteAll(d.Params))
	d.Calls = listLiteral(quoteAll(callNames))
	d.CallPrefixes = listLiteral(quoteAll(callPrefixes))
	d.Words = listLiteral(quoteAll(forbiddenWords))
	d.Vars = listLiteral(quoteAll(forbiddenVars))
	d.Classes = listLiteral(quoteAll(forbiddenClasses))
	d.ClassPrefix = listLiteral(quoteAll(classPrefixes))
	d.Literals = listLiteral(quoteAll(literalCalls))
	d.Magic = listLiteral(quoteAll(allowedMagic))
	d.Reserved = listLiteral(quoteAll(reservedNames))
	d.Casts = listLiteral(quoteAll(castWords))
	return d, nil
}

func quoteAll(in []string) []string {
	out := make([]string, len(in))
	for i, s := range in {
		out[i] = phpString(s)
	}
	return out
}

func listLiteral(items []string) string { return "[" + strings.Join(items, ", ") + "]" }

// literal is a string literal found in the body.
type literal struct {
	text     string // decoded content
	raw      string // content as written, for interpolation checks
	line     int
	constant bool // no interpolation: the literal is one fixed string
}

var (
	heredocRe  = regexp.MustCompile(`^<<<[ \t]*(?:'([A-Za-z_]\w*)'|"([A-Za-z_]\w*)"|([A-Za-z_]\w*))\r?\n`)
	wrapperRe  = regexp.MustCompile(`[A-Za-z][A-Za-z0-9+.\-]*://`)
	dynCallRe  = regexp.MustCompile(`(?:\$\w+|[)\]])\s*\(`)
	opensRe    = regexp.MustCompile(`(?i)^<\?php(?:[ \t\r\n]|$)`)
	identStart = func(c byte) bool { return c == '_' || c >= 0x80 || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' }
	identChar  = func(c byte) bool { return identStart(c) || c >= '0' && c <= '9' }
)

// scan blanks comments and the contents of string literals so that the lint
// sees code only, and collects the literals. Line numbers are preserved. src
// starts after the open tag.
func scan(src string) (string, []literal) {
	var b strings.Builder
	var lits []literal
	line := 1
	n := len(src)
	for i := 0; i < n; {
		c := src[i]
		switch {
		case c == '\n':
			line++
			b.WriteByte(c)
			i++
		case c == '/' && i+1 < n && src[i+1] == '/', c == '#' && !(i+1 < n && src[i+1] == '['):
			for i < n && src[i] != '\n' {
				i++
			}
			b.WriteByte(' ')
		case c == '/' && i+1 < n && src[i+1] == '*':
			end := n
			if j := strings.Index(src[i+2:], "*/"); j >= 0 {
				end = i + 2 + j + 2
			}
			nl := strings.Count(src[i:end], "\n")
			b.WriteByte(' ')
			b.WriteString(strings.Repeat("\n", nl))
			line += nl
			i = end
		case c == '\'':
			var content []byte
			j := i + 1
			for j < n && src[j] != '\'' {
				if src[j] == '\\' && j+1 < n && (src[j+1] == '\\' || src[j+1] == '\'') {
					j++
				}
				content = append(content, src[j])
				j++
			}
			end := min(j+1, n)
			nl := strings.Count(src[i:end], "\n")
			lits = append(lits, literal{text: string(content), line: line, constant: true})
			b.WriteString(`""` + strings.Repeat("\n", nl))
			line += nl
			i = end
		case c == '"':
			j := i + 1
			for j < n && src[j] != '"' {
				if src[j] == '\\' {
					j++
				}
				j++
			}
			j = min(j, n)
			raw := src[i+1 : j]
			end := min(j+1, n)
			nl := strings.Count(src[i:end], "\n")
			lits = append(lits, literal{text: decodeDouble(raw), raw: raw, line: line, constant: !interpolates(raw)})
			b.WriteString(`""` + strings.Repeat("\n", nl))
			line += nl
			i = end
		case c == '<' && strings.HasPrefix(src[i:], "<<<") && heredocRe.MatchString(src[i:]):
			m := heredocRe.FindStringSubmatch(src[i:])
			id := m[1] + m[2] + m[3]
			closeRe := regexp.MustCompile(`^[ \t]*` + regexp.QuoteMeta(id) + `\b`)
			pos := i + len(m[0])
			var lines []string
			end := n
			for pos <= n {
				eol := strings.IndexByte(src[pos:], '\n')
				var ln string
				if eol < 0 {
					ln = src[pos:]
				} else {
					ln = src[pos : pos+eol]
				}
				if loc := closeRe.FindStringIndex(ln); loc != nil {
					end = pos + loc[1]
					break
				}
				lines = append(lines, strings.TrimSuffix(ln, "\r"))
				if eol < 0 {
					break
				}
				pos += eol + 1
			}
			content := strings.Join(lines, "\n")
			nl := strings.Count(src[i:end], "\n")
			if m[1] != "" {
				lits = append(lits, literal{text: content, line: line, constant: true})
			} else {
				lits = append(lits, literal{text: decodeDouble(content), raw: content, line: line, constant: !interpolates(content)})
			}
			b.WriteString(`""` + strings.Repeat("\n", nl))
			line += nl
			i = end
		default:
			b.WriteByte(c)
			i++
		}
	}
	return b.String(), lits
}

// interpolates reports whether a double-quoted or heredoc body holds a variable.
func interpolates(raw string) bool {
	for i := 0; i < len(raw); i++ {
		switch raw[i] {
		case '\\':
			i++
		case '$':
			if i+1 < len(raw) && (identStart(raw[i+1]) || raw[i+1] == '{') {
				return true
			}
		case '{':
			if i+1 < len(raw) && raw[i+1] == '$' {
				return true
			}
		}
	}
	return false
}

// interpIssue returns the first rule an interpolated string breaks, or "".
func interpIssue(raw string) string {
	for i := 0; i < len(raw); i++ {
		switch raw[i] {
		case '\\':
			i++
		case '$':
			if i+1 < len(raw) && raw[i+1] == '{' {
				return "variable variables not allowed"
			}
			if i+1 < len(raw) && identStart(raw[i+1]) {
				j := i + 1
				for j < len(raw) && identChar(raw[j]) {
					j++
				}
				if name := strings.ToLower(raw[i+1 : j]); varSet[name] {
					return "variable not allowed: $" + name
				}
			}
		case '{':
			if i+1 < len(raw) && raw[i+1] == '$' {
				depth, j := 0, i
				for ; j < len(raw); j++ {
					if raw[j] == '{' {
						depth++
					} else if raw[j] == '}' {
						depth--
						if depth == 0 {
							break
						}
					}
				}
				if dynCallRe.MatchString(raw[i+1 : min(j, len(raw))]) {
					return "dynamic call not allowed"
				}
			}
		}
	}
	return ""
}

var simpleEscapes = map[string]string{"n": "\n", "t": "\t", "r": "\r", "v": "\v", "e": "\x1b", "f": "\f"}

var escapeRe = regexp.MustCompile(`\\(?:([ntrvef\\$"])|([0-7]{1,3})|x([0-9A-Fa-f]{1,2})|u\{([0-9A-Fa-f]+)\})`)

// decodeDouble resolves the escapes of a double-quoted string. A code point
// above 127 becomes "?": only ASCII matters to the name checks.
func decodeDouble(s string) string {
	return escapeRe.ReplaceAllStringFunc(s, func(m string) string {
		sub := escapeRe.FindStringSubmatch(m)
		switch {
		case sub[1] != "":
			if r, ok := simpleEscapes[sub[1]]; ok {
				return r
			}
			return sub[1]
		case sub[2] != "":
			v, _ := strconv.ParseUint(sub[2], 8, 32)
			return string([]byte{byte(v)})
		case sub[3] != "":
			v, _ := strconv.ParseUint(sub[3], 16, 32)
			return string([]byte{byte(v)})
		}
		v, err := strconv.ParseUint(sub[4], 16, 32)
		if err != nil || v >= 128 {
			return "?"
		}
		return string([]byte{byte(v)})
	})
}

type token struct {
	kind byte // 'v' variable, 'i' identifier, 'p' punctuation, 'c' cast, 'n' number
	text string
	line int
}

var punctuation = []string{
	"?->", "->", "::", "...", "#[", "<=>", "===", "!==", "**=", "<<=", ">>=", "??=", "=>", "==", "!=", "<>", "<=", ">=",
	"&&", "||", "++", "--", "+=", "-=", "*=", "/=", ".=", "%=", "&=", "|=", "^=", "<<", ">>", "??", "**",
}

// lex tokenizes blanked code.
func lex(code string) []token {
	var toks []token
	line := 1
	n := len(code)
	for i := 0; i < n; {
		c := code[i]
		switch {
		case c == '\n':
			line++
			i++
		case c == ' ' || c == '\t' || c == '\r' || c == '\f' || c == '\v':
			i++
		case c == '$' && i+1 < n && identStart(code[i+1]):
			j := i + 1
			for j < n && identChar(code[j]) {
				j++
			}
			toks = append(toks, token{'v', code[i:j], line})
			i = j
		case identStart(c) || c == '\\' && i+1 < n && identStart(code[i+1]):
			j := i
			if c == '\\' {
				j++
			}
			for j < n && (identChar(code[j]) || code[j] == '\\' && j+1 < n && identStart(code[j+1])) {
				j++
			}
			toks = append(toks, token{'i', code[i:j], line})
			i = j
		case c >= '0' && c <= '9':
			j := i
			for j < n && (identChar(code[j]) || code[j] == '.' && j+1 < n && code[j+1] >= '0' && code[j+1] <= '9') {
				j++
			}
			toks = append(toks, token{'n', code[i:j], line})
			i = j
		default:
			text := code[i : i+1]
			for _, p := range punctuation {
				if strings.HasPrefix(code[i:], p) {
					text = p
					break
				}
			}
			toks = append(toks, token{'p', text, line})
			i += len(text)
		}
	}
	var out []token
	for i := 0; i < len(toks); i++ {
		if i+2 < len(toks) && toks[i].text == "(" && toks[i+1].kind == 'i' && castSet[strings.ToLower(toks[i+1].text)] && toks[i+2].text == ")" && toks[i+2].kind == 'p' {
			out = append(out, token{'c', "(" + toks[i+1].text + ")", toks[i].line})
			i += 2
			continue
		}
		out = append(out, toks[i])
	}
	return out
}

type issue struct {
	line int
	msg  string
}

func isMember(prev *token) bool {
	if prev == nil {
		return false
	}
	if prev.kind == 'p' {
		return prev.text == "->" || prev.text == "?->" || prev.text == "::"
	}
	if prev.kind == 'i' {
		l := strings.ToLower(prev.text)
		return l == "function" || l == "new"
	}
	return false
}

// newBefore reports whether the class keyword at toks[i] follows new, past any
// readonly modifier and attribute groups.
func newBefore(toks []token, i int) bool {
	j := i - 1
	for j >= 0 {
		tk := toks[j]
		if tk.kind == 'i' && strings.EqualFold(tk.text, "readonly") {
			j--
			continue
		}
		if tk.kind == 'p' && tk.text == "]" {
			depth := 0
			for ; j >= 0; j-- {
				if toks[j].kind != 'p' {
					continue
				}
				if toks[j].text == "]" {
					depth++
				} else if toks[j].text == "[" || toks[j].text == "#[" {
					depth--
					if depth == 0 {
						break
					}
				}
			}
			j--
			continue
		}
		break
	}
	return j >= 0 && toks[j].kind == 'i' && strings.EqualFold(toks[j].text, "new")
}

func hasPrefixAny(s string, prefixes []string) bool {
	for _, p := range prefixes {
		if strings.HasPrefix(s, p) {
			return true
		}
	}
	return false
}

func lineOf(src string, pos int) int { return strings.Count(src[:pos], "\n") + 1 }

// lint is the Go side of the body checks. check.php, which runs in the
// sandbox over PHP's own token_get_all, is authoritative; the two use the
// same lists and rules.
func lint(body []byte) error {
	if !utf8.Valid(body) {
		return errors.New("body must be valid UTF-8")
	}
	src := string(body)
	if i := strings.IndexByte(src, 0); i >= 0 {
		return fmt.Errorf("body.php:%d: NUL byte not allowed", lineOf(src, i))
	}
	if !opensRe.MatchString(src) {
		return errors.New("body must start with <?php")
	}
	if i := strings.Index(src, "?>"); i >= 0 {
		return fmt.Errorf("body.php:%d: ?> not allowed", lineOf(src, i))
	}
	if i := strings.IndexByte(src, '`'); i >= 0 {
		return fmt.Errorf("body.php:%d: backtick not allowed", lineOf(src, i))
	}
	code, lits := scan(src[len("<?php"):])
	var issues []issue
	add := func(line int, format string, a ...any) {
		issues = append(issues, issue{line, fmt.Sprintf(format, a...)})
	}
	for _, l := range lits {
		if l.raw != "" && !l.constant {
			if msg := interpIssue(l.raw); msg != "" {
				add(l.line, "%s", msg)
			}
		}
		if wrapperRe.MatchString(l.text) {
			add(l.line, "stream wrapper in string not allowed")
		}
		if !l.constant {
			continue
		}
		for _, p := range strings.Split(strings.ToLower(strings.Trim(l.text, " \t\n\r\x00\x0b")), "::") {
			p = strings.TrimLeft(p, `\`)
			if literalSet[p] || classSet[p] || hasPrefixAny(p, classPrefixes) {
				add(l.line, "name in string not allowed: %s", p)
			}
		}
	}
	toks := lex(code)
	depth := 0
	for i := range toks {
		t := toks[i]
		var prev, next *token
		if i > 0 {
			prev = &toks[i-1]
		}
		if i+1 < len(toks) {
			next = &toks[i+1]
		}
		switch t.kind {
		case 'p':
			switch t.text {
			case "$":
				add(t.line, "variable variables not allowed")
			case "{":
				depth++
			case "}":
				depth--
			case "(":
				if prev != nil && (prev.kind == 'v' || prev.kind == 'p' && (prev.text == ")" || prev.text == "]" || prev.text == "}")) {
					add(t.line, "dynamic call not allowed")
				}
			}
		case 'v':
			if name := strings.ToLower(t.text[1:]); varSet[name] {
				add(t.line, "variable not allowed: $%s", name)
			}
		case 'i':
			segs := strings.Split(strings.ToLower(strings.TrimLeft(t.text, `\`)), `\`)
			for _, s := range segs {
				switch {
				case wordSet[s]:
					add(t.line, "name not allowed: %s", s)
				case classSet[s] || hasPrefixAny(s, classPrefixes):
					add(t.line, "class not allowed: %s", s)
				case strings.HasPrefix(s, "__") && !magicSet[s]:
					add(t.line, "name not allowed: %s", s)
				}
			}
			last := segs[len(segs)-1]
			if last == "class" && len(segs) == 1 && newBefore(toks, i) {
				add(t.line, "anonymous classes not allowed")
			}
			if depth == 0 && strings.EqualFold(t.text, "use") && !(next != nil && next.kind == 'p' && next.text == "(") {
				add(t.line, "use statements not allowed")
			}
			if next != nil && next.kind == 'p' && next.text == "(" && !isMember(prev) && (callSet[last] || hasPrefixAny(last, callPrefixes)) {
				add(t.line, "call not allowed: %s", last)
			}
			if prev != nil && prev.kind == 'i' && reservedSet[last] {
				switch strings.ToLower(prev.text) {
				case "function", "class", "interface", "trait", "enum":
					add(t.line, "name reserved by the harness: %s", last)
				}
			}
		}
	}
	if len(issues) == 0 {
		return nil
	}
	first := issues[0]
	for _, is := range issues[1:] {
		if is.line < first.line {
			first = is
		}
	}
	return fmt.Errorf("body.php:%d: %s", first.line, first.msg)
}

// checkRun requires exactly one top-level function run whose parameters are
// plain variables named want, in order.
func checkRun(body []byte, want []string) error {
	code, _ := scan(string(body)[min(len(body), len("<?php")):])
	toks := lex(code)
	wantList := "($" + strings.Join(want, ", $") + ")"
	if len(want) == 0 {
		wantList = "()"
	}
	depth, count, at := 0, 0, -1
	for i, t := range toks {
		switch {
		case t.kind == 'p' && t.text == "{":
			depth++
		case t.kind == 'p' && t.text == "}":
			depth--
		case t.kind == 'i' && depth == 0 && strings.EqualFold(t.text, "run") && i > 0 && toks[i-1].kind == 'i' && strings.EqualFold(toks[i-1].text, "function"):
			count++
			if at < 0 {
				at = i
			}
		}
	}
	if count == 0 {
		return fmt.Errorf("body must declare function run%s at the top level", wantList)
	}
	if count > 1 {
		return errors.New("run must be declared exactly once")
	}
	if at+1 >= len(toks) || toks[at+1].text != "(" {
		return fmt.Errorf("body must declare function run%s at the top level", wantList)
	}
	var got []string
	p := 0
loop:
	for j := at + 1; j < len(toks); j++ {
		t := toks[j]
		switch {
		case t.kind == 'p' && (t.text == "(" || t.text == "["):
			p++
		case t.kind == 'p' && (t.text == ")" || t.text == "]"):
			p--
			if p == 0 {
				break loop
			}
		case t.kind == 'p' && t.text == "#[":
			return errors.New("attributes are not allowed in the parameters of run")
		case t.kind == 'p' && t.text == "=":
			return errors.New("run parameters may not have default values")
		case t.kind == 'p' && t.text == "...":
			return errors.New("run parameters may not be variadic")
		case t.kind == 'p' && t.text == "&":
			return errors.New("run parameters may not be references")
		case t.kind == 'v' && p == 1:
			got = append(got, t.text[1:])
		}
	}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		return fmt.Errorf("function run parameters ($%s) must be %s", strings.Join(got, ", $"), wantList)
	}
	return nil
}
