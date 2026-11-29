package perlcode

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/TeamGopher/burrow/contract"
	"github.com/TeamGopher/burrow/plugin"
	"github.com/TeamGopher/burrow/sandbox"
)

func loadContract(t *testing.T, path string) contract.Contract {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var c contract.Contract
	if err := json.Unmarshal(b, &c); err != nil {
		t.Fatal(err)
	}
	return c
}

func example(name string) string { return filepath.Join("..", "..", "examples", name) }

func hmacContract(t *testing.T) contract.Contract {
	return loadContract(t, example("hmac/contract.json"))
}

func trimContract(t *testing.T) contract.Contract {
	return loadContract(t, example("trim/contract.json"))
}

func readBody(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(example(name))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

var _ plugin.Language = Lang{}

func TestPerlGenerateFiles(t *testing.T) {
	body := readBody(t, "hmac/body.pl.txt")
	p, err := Lang{}.Generate(hmacContract(t), body)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for n := range p.Files {
		names = append(names, n)
	}
	sort.Strings(names)
	if got := strings.Join(names, ","); got != "BurrowTypes.pm,body.pl,check.pl,harness.pl" {
		t.Fatalf("files = %s", got)
	}
	b := string(p.Files["body.pl"])
	if !strings.HasPrefix(b, "package main;\nuse strict;\nuse warnings;\nuse utf8;\nuse BurrowTypes;\n# line 1 \"body.pl\"\n"+string(body)) || !strings.HasSuffix(b, "\n1;\n") {
		t.Errorf("body.pl has the wrong shape:\n%s", b)
	}
	types := string(p.Files["BurrowTypes.pm"])
	for _, want := range []string{"package main;", "use constant FAIL_INVALID_INPUT => 'invalid_input';", "sub fail { Burrow::Failure->new($_[0]) }", "package Burrow::Failure;", "sub kind", "\n1;\n"} {
		if !strings.Contains(types, want) {
			t.Errorf("BurrowTypes.pm missing %q", want)
		}
	}
	h := string(p.Files["harness.pl"])
	for _, want := range []string{
		"@IN_TYPES = @{ ['bytes', 'bytes', 'bytes'] }",
		"open($REAL, '>&', \\*STDOUT)",
		"open(STDOUT, '>&', \\*STDERR)",
		"require './body.pl'",
		"Burrow::Failure",
		"print {$REAL}",
	} {
		if !strings.Contains(h, want) {
			t.Errorf("harness.pl missing %q", want)
		}
	}
	for n, f := range p.Files {
		if strings.ContainsRune(string(f), '\u2014') {
			t.Errorf("%s has an em dash", n)
		}
	}
}

func TestPerlEffectsRejected(t *testing.T) {
	c := hmacContract(t)
	c.Effects = []string{"net"}
	_, err := Lang{}.Generate(c, readBody(t, "hmac/body.pl.txt"))
	if err == nil || !errors.Is(err, plugin.ErrInput) || !errors.Is(err, plugin.ErrContract) || !strings.Contains(err.Error(), "effects not supported") {
		t.Fatalf("got %v", err)
	}
	c = hmacContract(t)
	c.Inputs[0].Type = "map<int64,string>"
	if _, err := (Lang{}).Generate(c, readBody(t, "hmac/body.pl.txt")); err == nil || !errors.Is(err, plugin.ErrContract) {
		t.Fatalf("got %v", err)
	}
}

func wrap(stmt string) string {
	return "sub run {\n    my ($x) = @_;\n    " + stmt + "\n    return $x;\n}\n"
}

type lintCase struct{ name, body, want string }

func lintCases() []lintCase {
	var cs []lintCase
	add := func(name, body, want string) { cs = append(cs, lintCase{name, body, want}) }
	for _, n := range callNames {
		add("call "+n, wrap("my $r = "+n+"(1);"), n)
		add("call no space "+n, wrap(n+"\"x\";"), n)
		add("call in comment "+n, wrap("# "+n+" later"), n)
	}
	for _, n := range forbiddenSpecial {
		add("special "+n, wrap("my $r = "+n+";"), n)
	}
	add("hash element ENV", wrap("my $p = $ENV{PATH};"), "ENV")
	add("hash element SIG", wrap("local $SIG{ALRM} = 1;"), "SIG")
	add("array ARGV", wrap("my $n = @ARGV;"), "ARGV")
	add("percent ENV", wrap("my %e = %ENV;"), "ENV")
	add("BEGIN block", "BEGIN { $x = 1; }\n"+wrap(""), "BEGIN")
	for _, n := range []string{"END", "INIT", "CHECK", "UNITCHECK"} {
		add(n+" block", n+" { }\n"+wrap(""), n)
	}
	for _, m := range []string{"POSIX", "Socket", "IO::File", "File::Spec", "IPC::Open3", "B", "Storable", "lib", "feature", "re", "if", "Carp"} {
		add("use "+m, "use "+m+";\n"+wrap(""), "only allowed")
		add("require "+m, "require "+m+";\n"+wrap(""), "only allowed")
	}
	add("use version", "use 5.010;\n"+wrap(""), "only allowed")
	add("no strict", "no strict 'refs';\n"+wrap(""), "no is not allowed")
	add("string eval", wrap(`eval "1";`), "block")
	add("eval var", wrap(`eval $x;`), "block")
	add("bare eval", wrap(`eval;`), "block")
	add("do file", wrap(`do "x.pl";`), "block")
	add("do var", wrap(`do $x;`), "block")
	add("do call", wrap(`do lc("x");`), "block")
	add("backtick", wrap("my $o = `id`;"), "backtick")
	add("readline", wrap(`my $l = <$fh>;`), "readline")
	add("empty readline", wrap(`my $l = <>;`), "readline")
	add("glob", wrap(`my @f = <*.c>;`), "glob")
	add("glob ref", wrap(`my $g = \*main::x;`), "")
	add("glob assign", wrap(`*x = sub { 1 };`), "glob")
	add("hash key word", wrap(`my $v = $x->{open};`), "open")
	add("glob brace", wrap(`*{"x"} = sub { 1 };`), "glob")
	add("local glob", wrap(`local *x;`), "glob")
	add("stash percent", wrap(`my %s = %main::;`), "")
	add("stash root", wrap(`my %s = %::;`), "symbol table")
	add("stash elem", wrap(`my $s = $::{x};`), "symbol table")
	add("main call", wrap(`main::other();`), "qualified")
	add("CORE call", wrap(`CORE::say("x");`), "CORE")
	add("CORE global", wrap(`*CORE::GLOBAL::die = sub { };`), "")
	add("UNIVERSAL", wrap(`my $c = UNIVERSAL::can($x, "y");`), "UNIVERSAL")
	add("Internals", wrap(`Internals::SvREADONLY($x, 0);`), "Internals")
	add("utf8 call", wrap(`utf8::encode($x);`), "qualified")
	add("POSIX call", wrap(`POSIX::_exit(0);`), "qualified")
	add("Burrow", wrap(`my $f = Burrow::Failure->new("x");`), "Burrow")
	add("harness package", wrap(`Burrow::Harness::quit(0, "x");`), "Burrow")
	add("ee flag", wrap(`$x =~ s/a/"1+1"/ee;`), "e flag")
	add("ee flag brace", wrap(`$x =~ s{a}{"1+1"}ee;`), "e flag")
	add("regex code", wrap(`$x =~ /a(?{ 1 })/;`), "code block")
	add("regex postponed", wrap(`$x =~ /a(??{ "b" })/;`), "code block")
	add("ref by name", wrap(`my $r = \&{"x"};`), "name")
	add("ref by var", wrap(`my $r = \&$x;`), "name")
	add("call by var", wrap(`&$x();`), "&$name")
	add("call by block", wrap(`&{$x}();`), "&$name")
	add("dynamic method", wrap(`$x->$x();`), "dynamic method")
	add("dynamic method block", wrap(`$x->${\ "m"}();`), "dynamic method")
	add("can", wrap(`my $c = $x->can("y");`), "can")
	add("DOES", wrap(`my $c = $x->DOES("y");`), "DOES")
	add("addfile", wrap(`$x->addfile("/etc/passwd");`), "addfile")
	add("sub fail", "sub fail { 1 }\n"+wrap(""), "fail")
	add("package", "package Foo;\n"+wrap(""), "package")
	add("dollar zero", wrap(`my $p = $0;`), "$0")
	add("caret var", wrap(`my $p = $^X;`), "special")
	add("caret brace var", wrap(`my $p = ${^TAINT};`), "special")
	add("__DATA__", wrap("")+"__DATA__\nx\n", "__DATA__")
	add("__END__", wrap("")+"__END__\nx\n", "__END__")
	add("NUL", wrap("\x00"), "NUL")
	add("invalid UTF-8", wrap("# \xff"), "UTF-8")
	for _, n := range append(append([]string{}, callNames...), "dump", "load", "getstate", "putstate", "isa", "VERSION", "addfile", "dumpfile", "loadfile", "can", "DOES", "import", "unimport", "eval", "do", "use") {
		add("arrow "+n, wrap("$x->"+n+"();"), n)
	}
	for name, stmt := range map[string]string{
		"qualified addfile":    `Digest::SHA::addfile($x, 'f');`,
		"qualified dump":       `Digest::SHA::dump($x, 'f');`,
		"qualified new":        `my $s = Digest::SHA::new('Digest::SHA', 256);`,
		"qualified shuffle":    `my @s = List::Util::shuffle(1, 2);`,
		"qualified weaken":     `Scalar::Util::weaken($x);`,
		"qualified base64":     `MIME::Base64::nothing($x);`,
		"qualified bigint":     `Math::BigInt::new('Math::BigInt', 1);`,
		"qualified variable":   `my $r = $Math::BigInt::round_mode;`,
		"qualified trailing":   `my $r = Digest::SHA::;`,
		"bareword class":       `Foo->new;`,
		"main class":           `main->helper();`,
		"package class":        `__PACKAGE__->helper();`,
		"string class":         `'Foo'->new;`,
		"dq class":             `"Foo"->new;`,
		"bigint method var":    `Math::BigInt->$x();`,
		"bigint import":        `Math::BigInt->import();`,
		"harness class":        `Burrow::Harness->main();`,
		"substitution e":       `$x =~ s/a/uc($x)/e;`,
		"substitution e brace": `$x =~ s{a}{uc($x)}e;`,
		"substitution e alnum": `$x =~ s xaxbxe;`,
		"substitution e space": `$x =~ s{a} {b}gie;`,
		"substitution ee plus": `$x =~ s+a+b+ee;`,
		"substitution odd":     `$x =~ s{a`,
		"readline space":       `my $l = <$fh >;`,
		"readline STDIN":       `my $l = <STDIN >;`,
		"glob leading space":   `my @f = < *>;`,
		"glob var space":       `my @f = < $x >;`,
		"glob after return":    `return < $x >;`,
		"sort by variable":     `my @s = sort $x (3, 1);`,
		"sort by name":         `my @s = sort byname (3, 1);`,
		"sort paren name":      `my @s = sort(byname 3, 1);`,
		"sort paren var":       `my @s = sort($x 3, 1);`,
	} {
		add(name, wrap(stmt), "")
	}
	add("hash order minus arrow", wrap(`my $n = $x-->system();`), "system")
	return cs
}

func TestPerlLint(t *testing.T) {
	for _, tc := range lintCases() {
		t.Run(tc.name, func(t *testing.T) {
			err := (Lang{}).Lint([]byte(tc.body))
			if tc.want == "" {
				if err == nil {
					t.Fatal("body accepted")
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v, want mention of %q", err, tc.want)
			}
			if !strings.HasPrefix(err.Error(), "body.pl:") && !strings.Contains(tc.name, "UTF-8") {
				t.Errorf("error %q lacks a body.pl:line prefix", err)
			}
		})
	}
}

func lintAccepts(t *testing.T) map[string]string {
	t.Helper()
	m := map[string]string{
		"hmac":  string(readBody(t, "hmac/body.pl.txt")),
		"buggy": string(readBody(t, "hmac/body_buggy.pl.txt")),
		"trim":  string(readBody(t, "trim/body.pl.txt")),
	}
	for name, stmt := range map[string]string{
		"block eval":       `my $ok = eval { 1 };`,
		"block eval nl":    "my $ok = eval\n    { 1 };",
		"do block":         `my $v = do { 1 };`,
		"die fail":         `die fail(FAIL_INVALID_INPUT) if !defined $x;`,
		"sigil names":      `my ($open, $close, $sleep, @print, $system) = (1);`,
		"hash arrow":       `my $h = { open => 1, exit => 2 }; my $v = $h->{k};`,
		"arrow chain":      `my $y = $x->[0]->{k};`,
		"use list util":    "",
		"numbers":          `my $n = 0x1f + 1e5 + 1_000 + 3 * 4;`,
		"times operator":   `my $y = $x * $x;`,
		"ampersands":       `my $y = ($x && 1) & 3;`,
		"comparison":       `my $b = $x < 3 && $x > 1;`,
		"spaceship":        `my @s = sort { $a <=> $b } (3, 2);`,
		"less equal":       `my $b = $x <= 3 && $x >= 1;`,
		"compare vars":     `my ($a1, $b1) = (1, 2); my $b = $a1 < $b1;`,
		"compare after op": `my %h = (a => 1); my $b = $h{a} < $x && $x > 1;`,
		"compare x var":    `my $b = $x < 3 and $x > 1;`,
		"Digest call":      `my $d = Digest::SHA::sha256_hex("a");`,
		"Encode call":      `my $d = Encode::encode("UTF-8", "a");`,
		"List call":        `my $d = List::Util::sum(1, 2);`,
		"sprintf":          `my $s = sprintf("%d", 3);`,
		"regex":            `$x =~ s/a/b/g; $x =~ tr/a-z/A-Z/;`,
		"seed word":        `my %o = (seed => 1); my $q = "seed";`,
		"decode name":      `my $d = Encode::decode("UTF-8", "a");`,
		"local underscore": `local $_ = "a";`,
		"warn":             `warn "careful" if 0;`,
	} {
		m[name] = wrap(stmt)
	}
	m["use list util"] = "use List::Util qw(sum max);\nuse Scalar::Util 'blessed';\nuse Digest::SHA qw(sha256_hex);\nuse MIME::Base64;\nuse Encode;\nuse Unicode::Normalize;\nuse Math::BigInt;\nuse Math::BigFloat;\nuse integer;\nuse constant PI => 3;\nuse strict;\nuse warnings;\nuse utf8;\nrequire Digest::SHA;\n" + wrap("")
	return m
}

func TestPerlLintAccepts(t *testing.T) {
	for name, b := range lintAccepts(t) {
		if err := (Lang{}).Lint([]byte(b)); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestPerlRunDeclaration(t *testing.T) {
	c := contract.Contract{Verb: "Echo", Object: "Value.Set",
		Inputs: []contract.Param{{Name: "text", Type: "string"}}, Outputs: []string{"string"}}
	good := "sub run { my ($text) = @_; return $text; }\n"
	if _, err := Generate(c, []byte(good)); err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct{ body, want string }{
		"missing": {"sub other { 1 }\n", "sub run"},
		"twice":   {good + good, "exactly once"},
	} {
		_, err := Generate(c, []byte(tc.body))
		if err == nil || !errors.Is(err, plugin.ErrInput) || errors.Is(err, plugin.ErrContract) || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: got %v", name, err)
		}
	}
}

func TestPerlConventions(t *testing.T) {
	got, err := Lang{}.Conventions(hmacContract(t))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"my ($key, $message, $signature) = @_;",
		"die fail(FAIL_INVALID_INPUT);",
		"use constant FAIL_INVALID_INPUT => 'invalid_input';",
		"Digest::SHA", "hmac_sha256",
		"even inside a comment",
		"system", "exec", "BEGIN",
		"eval { ... }",
		"->can",
		"fail and the FAIL_ constants are predefined",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("conventions missing %q:\n%s", want, got)
		}
	}
	if strings.ContainsRune(got, '\u2014') {
		t.Error("em dash in conventions")
	}
	rec := contract.Contract{Verb: "Echo", Object: "Value.Set",
		Inputs:  []contract.Param{{Name: "cfg", Type: "record{max_attempts:int64,tag:optional<string>}"}},
		Outputs: []string{"bool", "int64"}}
	rc, err := Lang{}.Conventions(rec)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"$cfg is a hash ref with keys: max_attempts: integer, tag: optional string", "flat list of 2 values"} {
		if !strings.Contains(rc, want) {
			t.Errorf("missing %q:\n%s", want, rc)
		}
	}
	none, err := Lang{}.Conventions(trimContract(t))
	if err != nil || !strings.Contains(none, "my ($text) = @_;") || !strings.Contains(none, "declares no failures") {
		t.Errorf("trim conventions: %v\n%s", err, none)
	}
}

func TestPerlSpec(t *testing.T) {
	l := Lang{}
	if l.Name() != "perl" || l.BodyFile() != "body.pl" {
		t.Fatalf("got %q %q", l.Name(), l.BodyFile())
	}
	got := l.Spec()
	wantScript := `out=$(perl -I/work check.pl 2>&1) || { printf '%s\n' "$out" >&2; exit 97; }; out=$(perl -I/work -c body.pl 2>&1) || { printf '%s\n' "$out" >&2; exit 97; }; exec perl -I/work harness.pl`
	if got.Image != "localhost/burrow-perl:1" || got.Script != wantScript ||
		strings.Join(got.Env, ",") != "PERL_HASH_SEED=0,PERL_PERTURB_KEYS=0" ||
		got.Timeout != 60*time.Second || got.Memory != "512m" || got.TmpfsSize != "64m" {
		t.Fatalf("got %+v", got)
	}
	// check.pl must come before perl -c, which runs use statements.
	if strings.Index(got.Script, "check.pl") > strings.Index(got.Script, "-c body.pl") {
		t.Error("check.pl must run before perl -c")
	}
	p, err := l.Generate(trimContract(t), readBody(t, "trim/body.pl.txt"))
	if err != nil {
		t.Fatal(err)
	}
	r := sandbox.Runner{Podman: filepath.Join(t.TempDir(), "no-such-podman")}
	_, err = r.RunSpec(context.Background(), got, p, nil)
	if err == nil || strings.Contains(err.Error(), "invalid run spec") || strings.Contains(err.Error(), "invalid project file name") {
		t.Fatalf("spec or project files rejected by the sandbox: %v", err)
	}
}

// extractList reads the items of `my @NAME = ('a', 'b');` from check.pl.
func extractList(t *testing.T, check, name string) []string {
	t.Helper()
	m := regexp.MustCompile(`(?m)^my @` + name + ` = \((.*)\);$`).FindStringSubmatch(check)
	if m == nil {
		t.Fatalf("check.pl has no %s", name)
	}
	out := []string{}
	for _, q := range regexp.MustCompile(`'((?:[^'\\]|\\.)*)'`).FindAllStringSubmatch(m[1], -1) {
		out = append(out, q[1])
	}
	return out
}

func TestPerlListsAgree(t *testing.T) {
	p, err := Lang{}.Generate(trimContract(t), readBody(t, "trim/body.pl.txt"))
	if err != nil {
		t.Fatal(err)
	}
	check := string(p.Files["check.pl"])
	for name, want := range map[string][]string{
		"CALLS": callNames, "BLOCKS": blockWords, "USES": useWords, "METHODS": methodNames,
		"SPECIAL": forbiddenSpecial, "QUALIFIED": allowedQualified, "CLASSES": allowedClasses,
		"SORTOK": sortWords, "BARE": bareInvocants, "MODULES": allowedModules,
	} {
		if got := extractList(t, check, name); strings.Join(got, ",") != strings.Join(want, ",") {
			t.Errorf("%s: check.pl has %v, Go has %v", name, got, want)
		}
	}
	var res, msgs []string
	for _, m := range regexp.MustCompile(`(?m)^    \['((?:[^'\\]|\\.)*)', '((?:[^'\\]|\\.)*)'\],$`).FindAllStringSubmatch(check, -1) {
		res = append(res, strings.NewReplacer(`\\`, `\`, `\'`, `'`).Replace(m[1]))
		msgs = append(msgs, m[2])
	}
	if len(res) != len(patterns) {
		t.Fatalf("check.pl has %d patterns, Go has %d", len(res), len(patterns))
	}
	for i, p := range patterns {
		if res[i] != p.Re || msgs[i] != p.Msg {
			t.Errorf("pattern %d differs: %q vs %q", i, res[i], p.Re)
		}
	}
	for _, n := range []string{"system", "exec", "fork", "open", "unlink", "exit", "sleep", "select", "glob", "binmode", "caller", "print", "bless", "goto"} {
		found := false
		for _, c := range callNames {
			found = found || c == n
		}
		if !found {
			t.Errorf("call list lacks %s", n)
		}
	}
	for _, n := range []string{"BEGIN", "END", "INIT", "CHECK", "UNITCHECK", "ENV", "SIG", "ARGV", "STDIN", "STDOUT", "__DATA__", "__END__", "CORE", "UNIVERSAL"} {
		found := false
		for _, c := range forbiddenSpecial {
			found = found || c == n
		}
		if !found {
			t.Errorf("special list lacks %s", n)
		}
	}
}
