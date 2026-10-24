package phpcode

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

func TestPhpGenerateFiles(t *testing.T) {
	body := readBody(t, "hmac/body.php.txt")
	p, err := Lang{}.Generate(hmacContract(t), body)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for n := range p.Files {
		names = append(names, n)
	}
	sort.Strings(names)
	if got := strings.Join(names, ","); got != "body.php,check.php,harness.php" {
		t.Fatalf("files = %s", got)
	}
	if string(p.Files["body.php"]) != string(body) {
		t.Error("body.php is not the body verbatim")
	}
	h := string(p.Files["harness.php"])
	for _, want := range []string{
		"declare(strict_types=1);",
		"const FAIL_INVALID_INPUT = 'invalid_input';",
		"final class BurrowFailure extends Exception",
		"public readonly string $kind",
		"function fail(string $kind): BurrowFailure",
		"['bytes', 'bytes', 'bytes']",
		"JSON_THROW_ON_ERROR",
		"JSON_PRESERVE_ZERO_FRACTION",
		"ob_start(",
		"fwrite(STDERR",
		"array_is_list",
		"base64_decode(",
	} {
		if !strings.Contains(h, want) {
			t.Errorf("harness.php missing %q", want)
		}
	}
	if !strings.Contains(string(p.Files["check.php"]), "$PARAMS = ['key', 'message', 'signature'];") {
		t.Error("check.php missing PARAMS")
	}
	for n, b := range p.Files {
		if n != "body.php" && strings.ContainsRune(string(b), '\u2014') {
			t.Errorf("%s has an em dash", n)
		}
	}
}

func TestPhpEmptyMapEncodesObject(t *testing.T) {
	p, err := Lang{}.Generate(trimContract(t), readBody(t, "trim/body.php.txt"))
	if err != nil {
		t.Fatal(err)
	}
	h := string(p.Files["harness.php"])
	if !strings.Contains(h, "new stdClass") {
		t.Error("harness does not build maps and records as stdClass objects")
	}
	if !strings.Contains(h, "JSON_THROW_ON_ERROR") || strings.Contains(h, "JSON_BIGINT_AS_STRING") && !strings.Contains(h, "int64") {
		t.Error("unexpected json flags")
	}
}

func TestPhpEffectsRejected(t *testing.T) {
	c := hmacContract(t)
	c.Effects = []string{"fs"}
	_, err := Lang{}.Generate(c, readBody(t, "hmac/body.php.txt"))
	if !errors.Is(err, plugin.ErrInput) || !errors.Is(err, plugin.ErrContract) || !strings.Contains(err.Error(), "effects not supported") {
		t.Fatalf("got %v", err)
	}
	bad := hmacContract(t)
	bad.Inputs = []contract.Param{{Name: "m", Type: "map<int64,string>"}}
	if _, err := (Lang{}).Generate(bad, []byte("<?php\nfunction run(array $m): bool\n{\n    return true;\n}\n")); err == nil {
		t.Fatal("unsupported type accepted")
	}
}

func wrap(stmt string) string {
	return "<?php\nfunction run(string $x): string\n{\n    " + stmt + "\n    return $x;\n}\n"
}

type lintCase struct{ name, body, want string }

func lintCases() []lintCase {
	cases := []lintCase{
		{"no open tag", "function run(string $x): string { return $x; }\n", "<?php"},
		{"bom", "\xef\xbb\xbf<?php\nfunction run() {}\n", "<?php"},
		{"close tag", wrap("$y = 1;") + "?>\n", "?>"},
		{"close tag in comment", wrap("// done ?> <?php echo 1;"), "?>"},
		{"backtick", wrap("$y = `ls`;"), "backtick"},
		{"backtick in string", wrap("$y = 'a`b';"), "backtick"},
		{"nul", wrap("$y = 1;") + "\x00", "nul"},
		{"invalid utf8", wrap("$y = 1; // \xff"), "utf-8"},
		{"variable variable", wrap("$n = 'x'; $y = $$n;"), "variable variables"},
		{"braced variable", wrap("$y = ${'a'};"), "variable variables"},
		{"braced in string", wrap(`$y = "${x}";`), "variable variables"},
		{"globals", wrap("$y = $GLOBALS;"), "$globals"},
		{"globals lower", wrap("$y = $globals;"), "$globals"},
		{"globals interpolated", wrap(`$y = "$GLOBALS[x]";`), "$globals"},
		{"server", wrap("$y = $_SERVER['argv'];"), "$_server"},
		{"env", wrap("$y = $_ENV;"), "$_env"},
		{"get", wrap("$y = $_GET;"), "$_get"},
		{"post", wrap("$y = $_POST;"), "$_post"},
		{"files", wrap("$y = $_FILES;"), "$_files"},
		{"eval", wrap("eval('return 1;');"), "eval"},
		{"eval upper", wrap("EVAL('return 1;');"), "eval"},
		{"include", wrap("include 'a.php';"), "include"},
		{"require_once", wrap("require_once 'a.php';"), "require_once"},
		{"exit", wrap("exit(1);"), "exit"},
		{"die", wrap("die('x');"), "die"},
		{"echo", wrap("echo $x;"), "echo"},
		{"print", wrap("print $x;"), "print"},
		{"namespace", "<?php\nnamespace A;\nfunction run(string $x): string\n{\n    return $x;\n}\n", "namespace"},
		{"global keyword", wrap("global $y;"), "global"},
		{"STDOUT", wrap("$y = STDOUT;"), "stdout"},
		{"STDERR", wrap("$y = STDERR;"), "stderr"},
		{"STDIN", wrap("$y = STDIN;"), "stdin"},
		{"new class", wrap("$o = new class { public $a = 1; };"), "anonymous"},
		{"Reflection", wrap("$o = new ReflectionClass('A');"), "reflection"},
		{"ReflectionFunction", wrap("$o = new \\ReflectionFunction('strlen');"), "reflection"},
		{"closure", wrap("$f = Closure::fromCallable('strlen');"), "closure"},
		{"bindTo", wrap("$f = fn() => 1; $g = $f->bindTo(null);"), "bindto"},
		{"call method", wrap("$f = fn() => 1; $f->call($f);"), "call"},
		{"__invoke", wrap("$f = fn() => 1; $f->__invoke();"), "__invoke"},
		{"__destruct", "<?php\nclass A { function __destruct() {} }\nfunction run(string $x): string\n{\n    return $x;\n}\n", "__destruct"},
		{"magic const", wrap("$y = __FILE__;"), "__file__"},
		{"splfile", wrap("$o = new SplFileObject('a');"), "splfileobject"},
		{"variable call", wrap("$f = 'strlen'; $y = $f($x);"), "dynamic call"},
		{"expression call", wrap("$y = (fn($a) => $a)($x);"), "dynamic call"},
		{"index call", wrap("$f = ['strlen']; $y = $f[0]($x);"), "dynamic call"},
		{"interpolated call", wrap(`$f = 'strlen'; $y = "{$f($x)}";`), "dynamic call"},
		{"string callable", wrap("$y = array_map('system', [$x]);"), "system"},
		{"string callable escaped", wrap(`$y = array_map("\x73ystem", [$x]);`), "system"},
		{"string callable unicode escape", wrap(`$y = array_map("\u{73}ystem", [$x]);`), "system"},
		{"string callable octal", wrap(`$y = array_map("\163ystem", [$x]);`), "system"},
		{"string callable leading slash", wrap("$y = array_map('\\\\exec', [$x]);"), "exec"},
		{"string callable static", wrap("$y = 'Closure::fromCallable';"), "closure"},
		{"string reflection", wrap("$c = 'ReflectionClass';"), "reflection"},
		{"nowdoc callable", wrap("$c = <<<'EOT'\nexec\nEOT;\n"), "exec"},
		{"php wrapper", wrap("$y = 'php://stdout';"), "stream wrapper"},
		{"file wrapper", wrap("$y = 'file:///etc/passwd';"), "stream wrapper"},
		{"data wrapper", wrap("$y = 'data://text/plain,x';"), "stream wrapper"},
		{"http wrapper", wrap(`$y = "http://example.com";`), "stream wrapper"},
		{"heredoc wrapper", wrap("$y = <<<EOT\nsee php://stdout here\nEOT;\n"), "stream wrapper"},
		{"use function", "<?php\nuse function exec as e;\nfunction run(string $x): string\n{\n    return $x;\n}\n", "use"},
		{"use const", "<?php\nuse const PHP_EOL as E;\nfunction run(string $x): string\n{\n    return $x;\n}\n", "use"},
		{"group use", "<?php\nuse Foo\\{function exec as e};\nfunction run(string $x): string\n{\n    return $x;\n}\n", "use"},
		{"anonymous attribute", wrap("$o = new #[A] class {};"), "anonymous"},
		{"anonymous readonly", wrap("$o = new readonly class {};"), "anonymous"},
		{"anonymous attribute group", wrap("$o = new #[A([1]), B] #[C] class {};"), "anonymous"},
		{"brace method call", wrap("$o = new stdClass(); $y = $o->{'m'}();"), "dynamic call"},
		{"conditional fail", "<?php\nif (true) {\n    function fail(string $k) { return $k; }\n}\nfunction run(string $x): string\n{\n    return $x;\n}\n", "fail"},
		{"method fail", "<?php\nclass A { function fail() {} }\nfunction run(string $x): string\n{\n    return $x;\n}\n", "fail"},
		{"nested harness class", "<?php\nif (true) {\n    class BurrowFailure {}\n}\nfunction run(string $x): string\n{\n    return $x;\n}\n", "burrowfailure"},
		{"reserved fail", "<?php\nfunction fail(string $k) { return $k; }\nfunction run(string $x): string\n{\n    return $x;\n}\n", "fail"},
		{"reserved class", "<?php\nfinal class BurrowFailure {}\nfunction run(string $x): string\n{\n    return $x;\n}\n", "burrowfailure"},
		{"reserved harness", "<?php\nclass BurrowHarness {}\nfunction run(string $x): string\n{\n    return $x;\n}\n", "burrowharness"},
	}
	for _, name := range callNames {
		cases = append(cases, struct{ name, body, want string }{"call " + name, wrap("$y = " + name + "($x);"), name})
		cases = append(cases, struct{ name, body, want string }{"call upper " + name, wrap("$y = " + strings.ToUpper(name) + " ($x);"), name})
	}
	for _, p := range callPrefixes {
		cases = append(cases, struct{ name, body, want string }{"prefix " + p, wrap("$y = " + p + "thing($x);"), p})
	}
	for _, name := range forbiddenWords {
		if name == "closure" || name == "bindto" || name == "call" {
			continue
		}
		cases = append(cases, struct{ name, body, want string }{"word " + name, wrap("$y = " + name + ";"), name})
	}
	for _, name := range forbiddenVars {
		cases = append(cases, struct{ name, body, want string }{"var " + name, wrap("$y = $" + name + ";"), "$" + name})
	}
	for _, name := range forbiddenClasses {
		cases = append(cases, struct{ name, body, want string }{"class " + name, wrap("$y = new " + name + "($x);"), name})
	}
	for _, name := range literalCalls {
		cases = append(cases, struct{ name, body, want string }{"literal " + name, wrap("$y = array_map('" + name + "', [$x]);"), name})
	}
	return cases
}

func TestPhpLint(t *testing.T) {
	for _, tc := range lintCases() {
		t.Run(tc.name, func(t *testing.T) {
			err := Lang{}.Lint([]byte(tc.body))
			if err == nil {
				t.Fatal("accepted")
			}
			if !strings.Contains(strings.ToLower(err.Error()), tc.want) {
				t.Errorf("error %q does not mention %q", err, tc.want)
			}
		})
	}
}

func lintAccepts(t *testing.T) map[string]string {
	return map[string]string{
		"hmac":                     string(readBody(t, "hmac/body.php.txt")),
		"hmac buggy":               string(readBody(t, "hmac/body_buggy.php.txt")),
		"trim":                     string(readBody(t, "trim/body.php.txt")),
		"upper open tag":           "<?PHP\nfunction run(string $x): string\n{\n    return $x;\n}\n",
		"strict types":             "<?php\ndeclare(strict_types=1);\nfunction run(string $x): string\n{\n    return $x;\n}\n",
		"words in comments":        wrap("// call exec( eval include $GLOBALS\n    /* echo print */ # system(1)"),
		"words in strings":         wrap(`$y = 'exec and eval; call print( echo'; $z = "execute the file";`),
		"variable named like call": wrap("$file = $x; $copy = $file; $glob = $copy; $print = $glob; $x = $print;"),
		"method named like call":   "<?php\nclass A { public function copy(string $s): string { return $s; } public function file() { return 1; } }\nfunction run(string $x): string\n{\n    $a = new A();\n    return $a->copy($x) . $a->file();\n}\n",
		"static method":            "<?php\nclass A { public static function glob(string $s): string { return $s; } }\nfunction run(string $x): string\n{\n    return A::glob($x);\n}\n",
		"casts":                    wrap("$n = (int) ($x) + (float) ($x); $s = (string) ($n); $x = $s;"),
		"constructor":              "<?php\nclass A { public function __construct(public int $v = 1) {} public function __toString(): string { return 'a'; } }\nfunction run(string $x): string\n{\n    return (string) new A(2);\n}\n",
		"closure literal":          wrap("$f = static fn(string $a): string => strtoupper($a); $y = array_map($f, [$x]); $x = $y[0];"),
		"interpolation":            wrap(`$n = 3; $o = new stdClass(); $o->a = 1; $x = "v={$n} $n {$o->a} $o->a";`),
		"escaped dollar":           wrap(`$x = "cost \${x} \$GLOBALS 5$";`),
		"heredoc":                  wrap("$x = <<<EOT\nplain text with  braces {x}\nEOT;\n"),
		"nowdoc with vars":         wrap("$x = <<<'EOT'\n$GLOBALS ${a} exec(\nEOT;\n"),
		"url-less text":            wrap("$x = 'a:b//c';"),
		"hash_hmac":                wrap("$x = hash_hmac('sha256', $x, 'k');"),
		"fail helper":              "<?php\nfunction run(string $x): string\n{\n    if ($x === '') {\n        throw fail(FAIL_X);\n    }\n    return $x;\n}\nfunction helper(): int\n{\n    return 1;\n}\n",
		"attribute":                "<?php\n#[Deprecated]\nfunction run(string $x): string\n{\n    return $x;\n}\n",
		"array syntax":             wrap("$a = [1, 2]; $x = (string) $a[0] . (string) ($a[1]);"),
		"fn call chains":           wrap("$x = trim(strtoupper($x)) . str_repeat('a', 2);"),
	}
}

func TestPhpLintAccepts(t *testing.T) {
	for name, b := range lintAccepts(t) {
		if err := (Lang{}).Lint([]byte(b)); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestPhpRunDeclaration(t *testing.T) {
	c := contract.Contract{Verb: "Echo", Object: "Value.Set",
		Inputs:  []contract.Param{{Name: "text", Type: "string"}, {Name: "n", Type: "int64"}},
		Outputs: []string{"string"}}
	good := "<?php\nfunction run(string $text, int $n): string\n{\n    return $text;\n}\n"
	if _, err := Generate(c, []byte(good)); err != nil {
		t.Fatal(err)
	}
	cases := []struct{ name, body, want string }{
		{"missing", "<?php\nfunction other(string $text, int $n): string\n{\n    return $text;\n}\n", "function run"},
		{"wrong names", "<?php\nfunction run(string $a, int $b): string\n{\n    return $a;\n}\n", "must be"},
		{"wrong order", "<?php\nfunction run(int $n, string $text): string\n{\n    return $text;\n}\n", "must be"},
		{"too few", "<?php\nfunction run(string $text): string\n{\n    return $text;\n}\n", "must be"},
		{"default", "<?php\nfunction run(string $text, int $n = 1): string\n{\n    return $text;\n}\n", "default"},
		{"variadic", "<?php\nfunction run(string $text, int ...$n): string\n{\n    return $text;\n}\n", "variadic"},
		{"by reference", "<?php\nfunction run(string $text, int &$n): string\n{\n    return $text;\n}\n", "reference"},
		{"twice", good + "function run(string $text, int $n): string\n{\n    return $text;\n}\n", "exactly once"},
		{"nested", "<?php\nif (true) {\n    function run(string $text, int $n): string\n    {\n        return $text;\n    }\n}\n", "function run"},
		{"method only", "<?php\nclass A { public function run(string $text, int $n): string { return $text; } }\n", "function run"},
		{"line comment", "<?php\n// function run(string $text, int $n)\nfunction other() {}\n", "function run"},
		{"string only", "<?php\n$s = 'function run(string $text, int $n)';\n", "function run"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Generate(c, []byte(tc.body))
			if err == nil || !errors.Is(err, plugin.ErrInput) || errors.Is(err, plugin.ErrContract) {
				t.Fatalf("got %v", err)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error %q does not mention %q", err, tc.want)
			}
		})
	}
	withMethod := "<?php\nclass A { public function run(): int { return 1; } }\n" + good
	if _, err := Generate(c, []byte(withMethod)); err != nil {
		t.Errorf("method named run beside the function: %v", err)
	}
}

func TestPhpConventions(t *testing.T) {
	rec := contract.Contract{Verb: "Echo", Object: "Value.Set",
		Inputs:  []contract.Param{{Name: "cfg", Type: "record{max_attempts:int64,tag:optional<string>}"}},
		Outputs: []string{"list<record{ok:bool}>"}}
	rc, err := Lang{}.Conventions(rec)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"$cfg is an array with keys: max_attempts: int, tag: ?string", "output 0 items are arrays with keys: ok: bool"} {
		if !strings.Contains(rc, want) {
			t.Errorf("record conventions missing %q:\n%s", want, rc)
		}
	}
	got, err := Lang{}.Conventions(hmacContract(t))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"function run(string $key, string $message, string $signature): bool",
		"throw fail(FAIL_INVALID_INPUT);",
		"const FAIL_INVALID_INPUT = 'invalid_input';",
		"hash_hmac", "mb_", "preg_",
		"must start with <?php",
		"no output, no exit",
		"Do not use the functions",
		"fail and the FAIL_ constants are predefined",
		"any exception other than fail counts as an error",
		"array_is_list",
		"$$name",
		"closures",
		"$GLOBALS", "$_SERVER", "$_FILES", "bindTo", "fromCallable", "STDIN", "STDOUT", "STDERR", "__halt_compiler",
		"deprecations", "BurrowHarness", "use statements",
		"may not be exactly one of these function names",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("conventions missing %q:\n%s", want, got)
		}
	}
	for _, n := range []string{"exec", "file_get_contents", "register_shutdown_function", "$GLOBALS"} {
		if !strings.Contains(got, n) {
			t.Errorf("conventions do not list %q", n)
		}
	}
	if strings.ContainsRune(got, '\u2014') {
		t.Error("em dash in conventions")
	}
	none, err := Lang{}.Conventions(trimContract(t))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(none, "function run(string $text): string") || !strings.Contains(none, "declares no failures") {
		t.Errorf("trim conventions:\n%s", none)
	}
	multi := contract.Contract{Verb: "Split", Object: "Value.Set",
		Inputs:  []contract.Param{{Name: "max-attempts", Type: "list<optional<int64>>"}},
		Outputs: []string{"bool", "int64"}}
	m, err := Lang{}.Conventions(multi)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(m, "function run(array $max_attempts): array") || !strings.Contains(m, "of 2 values") {
		t.Errorf("multi conventions:\n%s", m)
	}
	zero := contract.Contract{Verb: "Store", Object: "Value.Item", Inputs: []contract.Param{{Name: "x", Type: "int64"}}}
	z, err := Lang{}.Conventions(zero)
	if err != nil || !strings.Contains(z, "function run(int $x): void") {
		t.Errorf("zero conventions: %v\n%s", err, z)
	}
}

func TestPhpSpec(t *testing.T) {
	l := Lang{}
	if l.Name() != "php" || l.BodyFile() != "body.php" {
		t.Fatalf("got %q %q", l.Name(), l.BodyFile())
	}
	got := l.Spec()
	wantScript := `out=$(php -n -l body.php 2>&1) || { printf '%s\n' "$out" >&2; exit 97; }; out=$(php -n check.php 2>&1) || { printf '%s\n' "$out" >&2; exit 97; }; exec php -n -c /usr/local/etc/php/burrow.ini harness.php`
	if got.Image != "localhost/burrow-php:1" || got.Script != wantScript || len(got.Env) != 0 ||
		got.Timeout != 60*time.Second || got.Memory != "512m" || got.TmpfsSize != "64m" {
		t.Fatalf("got %+v", got)
	}
	// RunSpec validates the spec before anything runs. A missing podman binary
	// makes a valid spec fail later and differently, without starting a container.
	p, err := l.Generate(trimContract(t), readBody(t, "trim/body.php.txt"))
	if err != nil {
		t.Fatal(err)
	}
	r := sandbox.Runner{Podman: filepath.Join(t.TempDir(), "no-such-podman")}
	_, err = r.RunSpec(context.Background(), got, p, nil)
	if err == nil || strings.Contains(err.Error(), "invalid run spec") || strings.Contains(err.Error(), "invalid project file name") {
		t.Fatalf("spec or project files rejected by the sandbox: %v", err)
	}
}

func extractList(t *testing.T, check, name string) []string {
	t.Helper()
	m := regexp.MustCompile(`(?m)^\$` + name + ` = \[(.*)\];$`).FindStringSubmatch(check)
	if m == nil {
		t.Fatalf("check.php has no %s", name)
	}
	var out []string
	for _, q := range regexp.MustCompile(`'([^']*)'`).FindAllStringSubmatch(m[1], -1) {
		out = append(out, q[1])
	}
	return out
}

func TestPhpListsAgree(t *testing.T) {
	p, err := Lang{}.Generate(trimContract(t), readBody(t, "trim/body.php.txt"))
	if err != nil {
		t.Fatal(err)
	}
	check := string(p.Files["check.php"])
	for name, want := range map[string][]string{
		"CALLS":          callNames,
		"CALL_PREFIXES":  callPrefixes,
		"WORDS":          forbiddenWords,
		"VARS":           forbiddenVars,
		"CLASSES":        forbiddenClasses,
		"CLASS_PREFIXES": classPrefixes,
		"LITERALS":       literalCalls,
		"MAGIC":          allowedMagic,
		"RESERVED":       reservedNames,
		"CASTS":          castWords,
		"PARAMS":         {"text"},
	} {
		if got := extractList(t, check, name); strings.Join(got, ",") != strings.Join(want, ",") {
			t.Errorf("%s: check.php has %v, Go has %v", name, got, want)
		}
	}
	for _, n := range []string{"exec", "shell_exec", "system", "passthru", "popen", "proc_open", "fopen", "file_get_contents",
		"file_put_contents", "unlink", "putenv", "getenv", "ini_set", "call_user_func", "call_user_func_array", "extract",
		"unserialize", "register_shutdown_function", "set_error_handler", "assert", "constant", "get_resources", "print_r",
		"var_dump", "var_export", "printf", "fwrite", "mail", "dl", "create_function", "fsockopen", "sleep", "set_time_limit"} {
		found := false
		for _, c := range callNames {
			found = found || c == n
		}
		if !found {
			t.Errorf("call list lacks %s", n)
		}
	}
	for _, n := range []string{"include", "require", "include_once", "require_once", "exit", "die", "eval", "echo", "print", "stdin", "stdout", "stderr"} {
		found := false
		for _, c := range forbiddenWords {
			found = found || c == n
		}
		if !found {
			t.Errorf("word list lacks %s", n)
		}
	}
}
