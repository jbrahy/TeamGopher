package perlcode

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

var templates = template.Must(template.New("").Funcs(template.FuncMap{"quoteList": quoteList, "quote": perlString}).ParseFS(templateFS, "templates/*.tmpl"))

type failConst struct{ Const, Value string }

type templateData struct {
	Params   []string // variable names without the sigil, in order
	InTypes  string   // Perl list literal of input descriptors
	OutTypes string
	Outputs  []string
	Failures []failConst
	Lists    []namedList // lists check.pl needs, in file order
	Patterns []pattern
}

type namedList struct {
	Name  string // Perl array name
	Items []string
}

// bodyMarker ends the prologue of body.pl. Everything after it, up to the
// closing "\n1;\n", is the body as supplied.
const bodyMarker = "# line 1 \"body.pl\"\n"

const bodyTail = "\n1;\n"

const bodyPrologue = "package main;\nuse strict;\nuse warnings;\nuse utf8;\nuse BurrowTypes;\n" + bodyMarker

// callNames are builtins and functions a body may not use. A word counts when
// it appears anywhere in the text (comments and strings included) unless a
// sigil, an arrow or a fat comma shows that it is a name, not a call.
var callNames = []string{
	"system", "exec", "fork", "wait", "waitpid", "kill", "open", "sysopen", "close", "opendir", "readdir", "closedir",
	"rewinddir", "seekdir", "telldir", "unlink", "rename", "mkdir", "rmdir", "chdir", "chmod", "chown", "symlink", "link",
	"readlink", "readpipe", "qx", "socket", "socketpair", "connect", "bind", "listen", "accept", "getsockopt", "setsockopt",
	"getsockname", "getpeername", "syscall", "dump", "glob", "binmode", "umask", "exit", "sleep", "alarm", "select", "stat",
	"lstat", "utime", "truncate", "fileno", "flock", "fcntl", "ioctl", "pipe", "sysread", "syswrite", "sysseek", "readline",
	"getc", "eof", "print", "printf", "tie", "tied", "untie", "bless", "goto", "caller", "package", "chroot", "localtime",
	"gmtime", "rand", "srand", "getpwnam", "getpwuid", "getgrnam", "getgrgid", "getlogin", "gethostbyname", "gethostbyaddr",
	"getprotobyname", "getservbyname", "msgctl", "msgget", "msgrcv", "msgsnd", "semctl", "semget", "semop", "shmctl",
	"shmget", "shmread", "shmwrite", "dbmopen", "dbmclose", "evalbytes", "lib", "getppid", "getpgrp", "setpgrp",
	"getpriority", "setpriority",
}

// blockWords may only be followed by a block: eval { } and do { }.
var blockWords = []string{"eval", "do"}

// useWords are the module statements: use and require name only an allowed
// module, no is never allowed.
var useWords = []string{"use", "require", "no"}

// methodNames may not be called as methods ($x->can, $sha->dump); the names
// in callNames, blockWords and useWords are refused after an arrow as well.
var methodNames = []string{
	"can", "DOES", "isa", "VERSION", "import", "unimport", "addfile", "dumpfile", "loadfile", "dump", "load", "getstate", "putstate",
}

// forbiddenSpecial are names that are rejected even after a sigil.
var forbiddenSpecial = []string{
	"ENV", "SIG", "ARGV", "ARGVOUT", "INC", "STDIN", "STDOUT", "STDERR", "DATA", "CORE", "UNIVERSAL", "Internals", "DB",
	"Burrow", "BurrowTypes", "BEGIN", "END", "INIT", "CHECK", "UNITCHECK", "__DATA__", "__END__",
}

// allowedQualified are the only fully qualified names a body may use (as
// calls or otherwise). Everything else spelled Name::name is refused, which
// keeps Digest::SHA::addfile, ::dump and package-qualified banned functions out.
var allowedQualified = func() []string {
	var out []string
	for _, h := range []string{"sha1", "sha256", "sha512"} {
		for _, sfx := range []string{"", "_hex", "_base64"} {
			out = append(out, "Digest::SHA::"+h+sfx, "Digest::SHA::hmac_"+h+sfx)
		}
	}
	for _, f := range []string{"sum", "sum0", "product", "min", "max", "minstr", "maxstr", "first", "any", "all", "none", "notall", "reduce", "uniq", "uniqnum", "head", "tail"} {
		out = append(out, "List::Util::"+f)
	}
	for _, f := range []string{"looks_like_number", "blessed", "reftype"} {
		out = append(out, "Scalar::Util::"+f)
	}
	for _, f := range []string{"encode_base64", "decode_base64"} {
		out = append(out, "MIME::Base64::"+f)
	}
	for _, f := range []string{"encode", "decode", "encode_utf8", "decode_utf8", "is_utf8"} {
		out = append(out, "Encode::"+f)
	}
	for _, f := range []string{"NFC", "NFD", "NFKC", "NFKD", "normalize"} {
		out = append(out, "Unicode::Normalize::"+f)
	}
	return out
}()

// allowedClasses are the only class names a body may call methods on, and
// only as Class->method.
var allowedClasses = []string{"Math::BigInt", "Math::BigFloat"}

// sortWords are the only barewords that may follow sort: anything else would
// name a comparison sub, a call by name.
var sortWords = []string{"keys", "values", "map", "grep", "reverse", "sort", "uniq"}

// bareInvocants may precede -> without being a class name.
var bareInvocants = []string{"shift", "pop"}

// allowedModules are the modules use and require may name.
var allowedModules = []string{
	"strict", "warnings", "utf8", "integer", "constant", "List::Util", "Scalar::Util", "Digest::SHA", "MIME::Base64",
	"Encode", "Unicode::Normalize", "Math::BigInt", "Math::BigFloat",
}

type pattern struct{ Re, Msg string }

const ws = `[ \t\r\n\f]`

// patterns are applied to the whole text of the body. They use only syntax
// that Go's regexp and Perl share, with explicit ASCII classes.
var patterns = []pattern{
	{`\(\?\??\{`, "regex code blocks are not allowed"},
	{`<[^ \t\r\n\f<>=;,()]*>`, "readline and glob operators are not allowed"},
	{`(?m)(^|[^<])<([$*?~/.\\\[{A-Za-z_0-9-][^<>\n]*>|>)`, "readline and glob operators are not allowed"},
	{`(?m)(^|[=(,;{!?:|&.+~\[]|[^$@%&A-Za-z0-9_]x|\b(?:return|and|or|not|xor|if|unless|while|until|push|unshift|join|map|grep|sort|reverse|lt|gt|le|ge|eq|ne|cmp)\b)` + ws + `*<[^<>\n]*>`, "readline and glob operators are not allowed"},
	{`\}` + ws + `*<` + ws + `*[^<>\n \t&|=]*` + ws + `*>`, "readline and glob operators are not allowed"},
	{`[A-Za-z0-9_]'[A-Za-z_]`, "the apostrophe package separator is not allowed"},
	{`->` + ws + `*\$[A-Za-z_{]`, "dynamic method calls are not allowed"},
	{`["']` + ws + `*->`, "method calls on a string are not allowed"},
	{`\\` + ws + `*&` + ws + `*[$\{]`, "subroutine references by name are not allowed"},
	{`(?m)(^|[^A-Za-z0-9_)\]"'$&])&[$\{]`, "calls through &$name and &{...} are not allowed"},
	{`(?m)(^|[=(,;{!?:|\\])` + ws + `*\*` + ws + `*[A-Za-z_{$:]`, "glob access is not allowed"},
	{`\blocal` + ws + `*\*`, "glob access is not allowed"},
	{`(?m)(^|[\x00-\x2f\x3a-\x40\x5b-\x5e\x60\x7b-\x7f])::`, "symbol table access is not allowed"},
	{`\$0`, "$0 is not allowed"},
	{`\$\^|\$\{\^`, "special variables are not allowed"},
}

var (
	runRe  = regexp.MustCompile(`\bsub` + ws + `+run\b`)
	failRe = regexp.MustCompile(`\bsub` + ws + `+fail\b`)
)

func setOf(list []string) map[string]bool {
	m := make(map[string]bool, len(list))
	for _, n := range list {
		m[n] = true
	}
	return m
}

var (
	callSet    = setOf(callNames)
	blockSet   = setOf(blockWords)
	useSet     = setOf(useWords)
	methodSet  = setOf(methodNames)
	specialSet = setOf(forbiddenSpecial)
	qualSet    = setOf(allowedQualified)
	classSet   = setOf(allowedClasses)
	sortSet    = setOf(sortWords)
	bareSet    = setOf(bareInvocants)
	moduleSet  = setOf(allowedModules)
	patternRe  = func() []*regexp.Regexp {
		out := make([]*regexp.Regexp, len(patterns))
		for i, p := range patterns {
			out[i] = regexp.MustCompile(p.Re)
		}
		return out
	}()
	moduleNameRe = regexp.MustCompile(`^` + ws + `+([A-Za-z_][A-Za-z0-9_]*(?:::[A-Za-z_][A-Za-z0-9_]*)*)`)
)

// Generate returns the Perl project that runs body against the contract:
// body.pl (prologue, body, closing 1;), BurrowTypes.pm (failure kinds and
// fail), check.pl (the text lint that exits 97 before perl -c would run any
// use statement) and harness.pl (the stdin/stdout harness). Output lists are
// never undef: undef where a list, map or bytes is expected encodes as [], {}
// and "" at any depth; optional outputs stay null.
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
	if err := checkRun(body); err != nil {
		return plugin.Project{}, plugin.InputError(err, false)
	}
	files := map[string][]byte{
		"body.pl": []byte(bodyPrologue + string(body) + bodyTail),
	}
	for out, tmpl := range map[string]string{"BurrowTypes.pm": "BurrowTypes.pm.tmpl", "check.pl": "check.pl.tmpl", "harness.pl": "harness.pl.tmpl"} {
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
		if _, err := PerlType(t); err != nil {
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
		descs = append(descs, desc)
	}
	d.InTypes = listLiteral(descs)
	descs = nil
	for i, o := range c.Outputs {
		t, err := contract.ParseType(o)
		if err != nil {
			return d, fmt.Errorf("output %d: %w", i, err)
		}
		typ, err := PerlType(t)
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
		d.Failures = append(d.Failures, failConst{Const: name, Value: perlString(f)})
	}
	d.Lists = []namedList{
		{"CALLS", callNames}, {"BLOCKS", blockWords}, {"USES", useWords}, {"METHODS", methodNames},
		{"SPECIAL", forbiddenSpecial}, {"QUALIFIED", allowedQualified}, {"CLASSES", allowedClasses},
		{"SORTOK", sortWords}, {"BARE", bareInvocants}, {"MODULES", allowedModules},
	}
	d.Patterns = patterns
	return d, nil
}

func listLiteral(items []string) string { return "[" + strings.Join(items, ", ") + "]" }

// quoteList renders items as Perl single-quoted strings separated by commas.
func quoteList(items []string) string {
	q := make([]string, len(items))
	for i, s := range items {
		q[i] = perlString(s)
	}
	return strings.Join(q, ", ")
}

type issue struct {
	line int
	msg  string
}

func lineOf(src string, pos int) int { return strings.Count(src[:pos], "\n") + 1 }

func isWordByte(c byte) bool {
	return c == '_' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9'
}

func isSpaceByte(c byte) bool {
	return c == ' ' || c == '\t' || c == '\r' || c == '\n' || c == '\f'
}

func skipSpace(src string, i int) int {
	for i < len(src) && isSpaceByte(src[i]) {
		i++
	}
	return i
}

// arrowBefore reports whether the token starting at start follows a method arrow.
func arrowBefore(src string, start int) bool {
	k := start - 1
	for k >= 0 && isSpaceByte(src[k]) {
		k--
	}
	return k >= 1 && src[k] == '>' && src[k-1] == '-' && !(k >= 2 && src[k-2] == '-')
}

// lint is the Go side of the body checks. It works on the raw text, comments
// and strings included, because Perl cannot be tokenized without running it:
// any disagreement with perl about where a comment or string ends would be a
// bypass. check.pl applies the same rules and runs first in the sandbox.
func lint(body []byte) error {
	if !utf8.Valid(body) {
		return errors.New("body must be valid UTF-8")
	}
	src := string(body)
	if i := strings.IndexByte(src, 0); i >= 0 {
		return fmt.Errorf("body.pl:%d: NUL byte not allowed", lineOf(src, i))
	}
	if i := strings.IndexByte(src, '`'); i >= 0 {
		return fmt.Errorf("body.pl:%d: backtick not allowed", lineOf(src, i))
	}
	var issues []issue
	add := func(pos int, format string, a ...any) {
		issues = append(issues, issue{lineOf(src, pos), fmt.Sprintf(format, a...)})
	}
	for i, re := range patternRe {
		if loc := re.FindStringIndex(src); loc != nil {
			add(loc[0], "%s", patterns[i].Msg)
		}
	}
	for i := 0; i < len(src); {
		if !isWordByte(src[i]) {
			i++
			continue
		}
		j := i
		for j < len(src) && isWordByte(src[j]) {
			j++
		}
		tok := src[i:j]
		if tok[0] >= '0' && tok[0] <= '9' {
			i = j
			continue
		}
		next := j
		var prev byte
		if i > 0 {
			prev = src[i-1]
		}
		fat := strings.HasPrefix(src[skipSpace(src, j):], "=>")
		arrow := arrowBefore(src, i)
		named := fat || prev == '$' || prev == '@'
		switch {
		case specialSet[tok] && !fat:
			add(i, "name not allowed: %s (comments and strings count too)", tok)
		case strings.HasPrefix(src[j:], "::") && !(i >= 2 && src[i-2:i] == "::"):
			end := j
			for strings.HasPrefix(src[end:], "::") && end+2 < len(src) && isWordByte(src[end+2]) {
				end += 2
				for end < len(src) && isWordByte(src[end]) {
					end++
				}
			}
			chain := src[i:end]
			arrowAfter := strings.HasPrefix(src[skipSpace(src, end):], "->")
			if !qualSet[chain] && !(classSet[chain] && arrowAfter) {
				add(i, "qualified name not allowed: %s", chain)
			}
			next = end
		case methodSet[tok] && arrow:
			add(i, "method not allowed: %s", tok)
		case callSet[tok] && !named:
			add(i, "name not allowed: %s (comments and strings count too)", tok)
		case callSet[tok] && arrow:
			add(i, "method not allowed: %s", tok)
		case blockSet[tok] && !named:
			if k := skipSpace(src, j); k >= len(src) || src[k] != '{' {
				add(i, "%s is only allowed with a block (comments and strings count too)", tok)
			}
		case useSet[tok] && !named:
			if tok == "no" {
				add(i, "no is not allowed (comments and strings count too)")
				break
			}
			m := moduleNameRe.FindStringSubmatchIndex(src[j:])
			if m == nil || !moduleSet[src[j+m[2]:j+m[3]]] {
				add(i, "%s is only allowed for these modules: %s (comments and strings count too)", tok, strings.Join(allowedModules, ", "))
				break
			}
			next = j + m[3]
		case tok == "sort" && !named && !arrow:
			if !sortOK(src, j) {
				add(i, "sort may only be followed by a block, an array, a hash or one of: %s", strings.Join(sortWords, ", "))
			}
		case tok == "s" && !fat && !arrow && prev != '$' && prev != '@' && prev != '\'' && prev != '"':
			e, st := substFlags(src, j)
			switch {
			case e:
				add(i, "the e flag of s/// is not allowed")
			case st == substAmbiguous:
				add(i, "cannot tell where this s/// ends; the e flag is not allowed")
			case st == substOpen && prev != '/' && prev != '%' && prev != '\\' && prev != '-':
				add(i, "cannot parse this s///; the e flag is not allowed")
			}
		}
		if next == j && !fat && !bareSet[tok] && !(prev == '$' || prev == '@') && !arrow && strings.HasPrefix(src[skipSpace(src, j):], "->") && !specialSet[tok] {
			add(i, "method calls on a bareword class are not allowed: %s", tok)
		}
		i = next
	}
	if loc := failRe.FindStringIndex(src); loc != nil {
		add(loc[0], "name reserved by the harness: fail")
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
	return fmt.Errorf("body.pl:%d: %s", first.line, first.msg)
}

// checkRun requires exactly one sub run.
func checkRun(body []byte) error {
	switch n := len(runRe.FindAllIndex(body, -1)); {
	case n == 0:
		return errors.New("body must define sub run")
	case n > 1:
		return errors.New("run must be declared exactly once")
	}
	return nil
}

// sortOK reports whether the text after sort (starting at j) cannot name a
// comparison sub: a block, an array, a hash, a number, a string or a list
// function from sortWords, optionally inside parentheses.
func sortOK(src string, j int) bool {
	p := skipSpace(src, j)
	if p < len(src) && src[p] == '(' {
		p = skipSpace(src, p+1)
	}
	if p >= len(src) {
		return false
	}
	c := src[p]
	switch {
	case c == '$':
		return false
	case c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c == '_':
		q := p
		for q < len(src) && isWordByte(src[q]) {
			q++
		}
		return sortSet[src[p:q]]
	}
	return true
}

const (
	substOK        = iota // parsed
	substOpen             // a part is not terminated
	substAmbiguous        // a comment sits between the parts
)

// substFlags parses the substitution that starts after the token s (at j) and
// reports whether its flags contain e. The status says whether the text could
// be parsed: after / % \\ - the token s is usually a regex flag, a format or
// an escape, and an unterminated parse is then not an error.
func substFlags(src string, j int) (e bool, status int) {
	p := skipSpace(src, j)
	if p >= len(src) {
		return false, substOpen
	}
	if p > j && src[p] == '#' {
		return false, substAmbiguous
	}
	end, ok := readPart(src, p)
	if !ok {
		return false, substOpen
	}
	if closer(src[p]) != src[p] {
		q := skipSpace(src, end)
		if q >= len(src) {
			return false, substOpen
		}
		if src[q] == '#' {
			return false, substAmbiguous
		}
		if end, ok = readPart(src, q); !ok {
			return false, substOpen
		}
	} else {
		// the closing delimiter of the pattern opens the replacement
		d := src[p]
		i := end
		for i < len(src) && src[i] != d {
			if src[i] == '\\' {
				i++
			}
			i++
		}
		if i >= len(src) {
			return false, substOpen
		}
		end = i + 1
	}
	for end < len(src) && (src[end] >= 'a' && src[end] <= 'z' || src[end] >= 'A' && src[end] <= 'Z') {
		if src[end] == 'e' {
			e = true
		}
		end++
	}
	return e, substOK
}

// closer returns the closing bracket for an opening one, else the byte itself.
func closer(c byte) byte {
	switch c {
	case '(':
		return ')'
	case '[':
		return ']'
	case '{':
		return '}'
	case '<':
		return '>'
	}
	return c
}

// readPart reads a delimited part that opens at p and returns the index just
// after its closing delimiter. Bracket pairs nest; a backslash escapes the
// next byte.
func readPart(src string, p int) (int, bool) {
	open := src[p]
	cl := closer(open)
	depth := 1
	for i := p + 1; i < len(src); i++ {
		switch src[i] {
		case '\\':
			i++
		case cl:
			depth--
			if depth == 0 {
				return i + 1, true
			}
		case open:
			if open != cl {
				depth++
			}
		}
	}
	return 0, false
}
