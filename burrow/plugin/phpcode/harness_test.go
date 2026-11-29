package phpcode

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/TeamGopher/burrow/contract"
	"github.com/TeamGopher/burrow/plugin"
)

// phpBin returns a php able to run the generated harness (8.1 or newer: readonly
// properties and array_is_list) or skips the test. These tests run only bodies
// written in this file or in examples/, never untrusted code.
func phpBin(t *testing.T) string {
	t.Helper()
	if testing.Short() {
		t.Skip("short mode")
	}
	bin, err := exec.LookPath("php")
	if err != nil {
		t.Skip("php not found")
	}
	if err := exec.Command(bin, "-n", "-r", "exit(PHP_VERSION_ID >= 80100 && function_exists('token_get_all') ? 0 : 1);").Run(); err != nil {
		t.Skip("php older than 8.1 or without the tokenizer")
	}
	return bin
}

func writeProject(t *testing.T, c contract.Contract, body string) string {
	t.Helper()
	p, err := Lang{}.Generate(c, []byte(body))
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	for n, b := range p.Files {
		if err := os.WriteFile(filepath.Join(dir, n), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// runPhp runs php with args in dir under a minimal environment and a 60 s limit.
func runPhp(t *testing.T, bin, dir, stdin string, args ...string) (string, string, int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, append([]string{"-n"}, args...)...)
	cmd.Dir = dir
	cmd.Env = []string{"HOME=" + t.TempDir()}
	cmd.Stdin = strings.NewReader(stdin)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	code := 0
	if err := cmd.Run(); err != nil {
		var ee *exec.ExitError
		if !errors.As(err, &ee) {
			t.Fatalf("run: %v", err)
		}
		code = ee.ExitCode()
	}
	return stdout.String(), stderr.String(), code
}

// harnessArgs mirrors the settings of burrow.ini that matter to the harness.
var harnessArgs = []string{"-d", "display_errors=stderr", "-d", "log_errors=0", "-d", "zend.assertions=-1", "harness.php"}

func runHarness(t *testing.T, c contract.Contract, body, stdin string) (string, string, int) {
	t.Helper()
	bin := phpBin(t)
	dir := writeProject(t, c, body)
	if _, errOut, code := runPhp(t, bin, dir, "", "-l", "body.php"); code != 0 {
		t.Fatalf("php -l body.php exit %d: %s", code, errOut)
	}
	if _, errOut, code := runPhp(t, bin, dir, "", "check.php"); code != 0 {
		t.Fatalf("check.php exit %d: %s", code, errOut)
	}
	return runPhp(t, bin, dir, stdin, harnessArgs...)
}

const nonce = "n0nce-123"

func request(vectors ...string) string {
	return `{"nonce":"` + nonce + `","vectors":[` + strings.Join(vectors, ",") + `]}`
}

func vec(in ...string) string { return `{"input":[` + strings.Join(in, ",") + `]}` }

func b64(b []byte) string { return `"` + base64.StdEncoding.EncodeToString(b) + `"` }

func rawResults(t *testing.T, stdout string) []string {
	t.Helper()
	if _, err := plugin.ParseResults([]byte(stdout), nonce); err != nil {
		t.Fatalf("ParseResults: %v\n%s", err, stdout)
	}
	var doc struct {
		Results []json.RawMessage `json:"results"`
	}
	if err := json.Unmarshal([]byte(stdout), &doc); err != nil {
		t.Fatal(err)
	}
	out := make([]string, len(doc.Results))
	for i, r := range doc.Results {
		out[i] = string(r)
	}
	return out
}

func expect(t *testing.T, got, want []string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("got %d results %v, want %d", len(got), got, len(want))
	}
	for i, w := range want {
		if strings.HasSuffix(w, "*") {
			if !strings.HasPrefix(got[i], strings.TrimSuffix(w, "*")) {
				t.Errorf("result %d = %s, want prefix %s", i, got[i], w)
			}
		} else if got[i] != w {
			t.Errorf("result %d = %s, want %s", i, got[i], w)
		}
	}
}

func echoContract(inType, outType string) contract.Contract {
	return contract.Contract{Verb: "Echo", Object: "Value.Set",
		Inputs:  []contract.Param{{Name: "v", Type: inType}},
		Outputs: []string{outType}, Failures: []string{"bad_thing", "other-kind"}}
}

const echoBody = "<?php\nfunction run($v)\n{\n    return $v;\n}\n"

func TestPhpGeneratedFilesParse(t *testing.T) {
	bin := phpBin(t)
	contracts := []contract.Contract{hmacContract(t), trimContract(t), echoContract("record{a:int64,b:optional<list<bytes>>}", "map<string,list<optional<float64>>>")}
	bodies := []string{string(readBody(t, "hmac/body.php.txt")), string(readBody(t, "trim/body.php.txt")), echoBody}
	for i, c := range contracts {
		dir := writeProject(t, c, bodies[i])
		for _, f := range []string{"body.php", "check.php", "harness.php"} {
			if out, errOut, code := runPhp(t, bin, dir, "", "-l", f); code != 0 {
				t.Errorf("contract %d: php -l %s: exit %d: %s%s", i, f, code, out, errOut)
			}
		}
	}
}

func TestPhpHarnessRuns(t *testing.T) {
	c := hmacContract(t)
	key, msg := []byte("Jefe"), []byte("what do ya want for nothing?")
	sig, _ := base64.StdEncoding.DecodeString("W9zBRr9gdU5qBCQmCJV1x1oAPwidJzmDnexYuWTsOEM=")
	stdout, stderr, code := runHarness(t, c, string(readBody(t, "hmac/body.php.txt")), request(
		vec(b64(key), b64(msg), b64(sig)),
		vec(b64(key), b64(msg), b64([]byte("nope"))),
		vec(b64(nil), b64(msg), b64(sig)),
		vec(`"@@@"`, b64(msg), b64(sig)),
		vec(b64(key), b64(msg)),
		vec(`null`, b64(msg), b64(sig)),
	))
	if code != 0 {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	expect(t, rawResults(t, stdout), []string{
		`{"output":[true]}`,
		`{"output":[false]}`,
		`{"failure":"invalid_input"}`,
		`{"error":"decode input 0: invalid base64*`,
		`{"error":"decode input: want 3 values, got 2"}`,
		`{"error":"decode input 0: null for non-optional parameter"}`,
	})
}

func TestPhpHarnessNonceAndRequest(t *testing.T) {
	c := echoContract("string", "string")
	for _, in := range []string{``, `not json`, `[]`, `{"vectors":[]}`, `{"nonce":"","vectors":[]}`, `{"nonce":"n","vectors":5}`} {
		stdout, _, code := runHarness(t, c, echoBody, in)
		if code != 2 || stdout != "" {
			t.Errorf("request %q: exit %d stdout %q, want exit 2 and no stdout", in, code, stdout)
		}
	}
	stdout, _, code := runHarness(t, c, echoBody, `{"nonce":"x\"y","vectors":[{"input":["a"]},5,{"nope":1}]}`)
	if code != 0 {
		t.Fatalf("exit %d", code)
	}
	if !strings.HasPrefix(stdout, `{"nonce":"x\"y","results":[{"output":["a"]},{"error":`) {
		t.Errorf("stdout %q", stdout)
	}
}

func TestPhpHarnessSyntaxError(t *testing.T) {
	bin := phpBin(t)
	c := echoContract("string", "string")
	dir := writeProject(t, c, "<?php\nfunction run(string $v): string\n{\n    return $v\n}\n")
	if _, errOut, code := runPhp(t, bin, dir, "", "-l", "body.php"); code == 0 {
		t.Fatalf("php -l accepted a syntax error: %s", errOut)
	}
	stdout, stderr, code := runPhp(t, bin, dir, request(vec(`"a"`)), harnessArgs...)
	if code != 97 || stdout != "" || !strings.Contains(stderr, "body.php:") {
		t.Fatalf("harness on a syntax error: exit %d stdout %q stderr %q", code, stdout, stderr)
	}
}

func TestPhpCheckRules(t *testing.T) {
	bin := phpBin(t)
	c := echoContract("string", "string")
	good := "<?php\nfunction run(string $v): string\n{\n    return $v;\n}\n"
	dir := writeProject(t, c, good)
	check := func(body string) (string, int) {
		if err := os.WriteFile(filepath.Join(dir, "body.php"), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		_, stderr, code := runPhp(t, bin, dir, "", "check.php")
		return stderr, code
	}
	if stderr, code := check(good); code != 0 {
		t.Fatalf("good body: exit %d: %s", code, stderr)
	}
	// every Go lint case that the tokenizer should also reject
	bad := map[string]string{
		"close tag":      good + "?>\n",
		"backtick":       "<?php\nfunction run(string $v): string\n{\n    return `ls`;\n}\n",
		"variable var":   "<?php\nfunction run(string $v): string\n{\n    $n = 'v';\n    return $$n;\n}\n",
		"braced var":     "<?php\nfunction run(string $v): string\n{\n    return ${'v'};\n}\n",
		"braced in str":  "<?php\nfunction run(string $v): string\n{\n    return \"${v}\";\n}\n",
		"globals":        "<?php\nfunction run(string $v): string\n{\n    return $GLOBALS['v'];\n}\n",
		"globals interp": "<?php\nfunction run(string $v): string\n{\n    return \"$GLOBALS[v]\";\n}\n",
		"eval":           "<?php\nfunction run(string $v): string\n{\n    eval('1;');\n    return $v;\n}\n",
		"include":        "<?php\nfunction run(string $v): string\n{\n    include 'x.php';\n    return $v;\n}\n",
		"exit":           "<?php\nfunction run(string $v): string\n{\n    exit(0);\n}\n",
		"die":            "<?php\nfunction run(string $v): string\n{\n    die('x');\n}\n",
		"echo":           "<?php\nfunction run(string $v): string\n{\n    echo $v;\n    return $v;\n}\n",
		"print":          "<?php\nfunction run(string $v): string\n{\n    print $v;\n    return $v;\n}\n",
		"call":           "<?php\nfunction run(string $v): string\n{\n    return exec($v);\n}\n",
		"call upper":     "<?php\nfunction run(string $v): string\n{\n    return \\SYSTEM($v);\n}\n",
		"call prefix":    "<?php\nfunction run(string $v): string\n{\n    return stream_get_contents($v);\n}\n",
		"var call":       "<?php\nfunction run(string $v): string\n{\n    $f = 'strlen';\n    return $f($v);\n}\n",
		"expr call":      "<?php\nfunction run(string $v): string\n{\n    return (fn($a) => $a)($v);\n}\n",
		"interp call":    "<?php\nfunction run(string $v): string\n{\n    $f = 'strlen';\n    return \"{$f($v)}\";\n}\n",
		"new class":      "<?php\nfunction run(string $v): string\n{\n    $o = new class {};\n    return $v;\n}\n",
		"reflection":     "<?php\nfunction run(string $v): string\n{\n    $o = new ReflectionClass('A');\n    return $v;\n}\n",
		"closure":        "<?php\nfunction run(string $v): string\n{\n    $o = Closure::fromCallable('strlen');\n    return $v;\n}\n",
		"splfile":        "<?php\nfunction run(string $v): string\n{\n    $o = new SplFileObject('a');\n    return $v;\n}\n",
		"magic":          "<?php\nfunction run(string $v): string\n{\n    return __FILE__;\n}\n",
		"str callable":   "<?php\nfunction run(string $v): string\n{\n    return array_map('system', [$v])[0];\n}\n",
		"str esc":        "<?php\nfunction run(string $v): string\n{\n    return array_map(\"\\x73ystem\", [$v])[0];\n}\n",
		"str unicode":    "<?php\nfunction run(string $v): string\n{\n    return array_map(\"\\u{73}ystem\", [$v])[0];\n}\n",
		"str octal":      "<?php\nfunction run(string $v): string\n{\n    return array_map(\"\\163ystem\", [$v])[0];\n}\n",
		"nowdoc":         "<?php\nfunction run(string $v): string\n{\n    return array_map(<<<'EOT'\nsystem\nEOT, [$v])[0];\n}\n",
		"wrapper":        "<?php\nfunction run(string $v): string\n{\n    return 'php://stdout';\n}\n",
		"heredoc wrap":   "<?php\nfunction run(string $v): string\n{\n    return <<<EOT\nsee data://x $v\nEOT;\n}\n",
		"reserved":       "<?php\nfunction fail(string $k) { return $k; }\n" + good[len("<?php\n"):],
		"namespace":      "<?php\nnamespace A;\n" + good[len("<?php\n"):],
		"no run":         "<?php\nfunction other(string $v): string\n{\n    return $v;\n}\n",
		"wrong params":   "<?php\nfunction run(string $w): string\n{\n    return $w;\n}\n",
		"default param":  "<?php\nfunction run(string $v = 'a'): string\n{\n    return $v;\n}\n",
		"two runs":       good + "function run(string $v): string\n{\n    return $v;\n}\n",
		"nested run":     "<?php\nif (true) {\n    function run(string $v): string\n    {\n        return $v;\n    }\n}\n",
		"no open tag":    "function run(string $v): string { return $v; }\n",
		"nul":            good + "\x00",
	}
	for name, body := range bad {
		if stderr, code := check(body); code != 97 || !strings.Contains(stderr, "body.php:") {
			t.Errorf("%s: exit %d stderr %q, want exit 97 with a body.php: message", name, code, stderr)
		}
	}
	for name, body := range map[string]string{
		"comments":    "<?php\n// exec( eval $GLOBALS\n/* echo */ # print\nfunction run(string $v): string\n{\n    return $v;\n}\n",
		"strings":     "<?php\nfunction run(string $v): string\n{\n    $a = 'exec and eval';\n    return $v . \"execute\" . $a;\n}\n",
		"var named":   "<?php\nfunction run(string $v): string\n{\n    $file = $v; $copy = $file; $print = $copy;\n    return $print;\n}\n",
		"method name": "<?php\nclass A { public function copy(string $s): string { return $s; } public function file(): int { return 1; } }\nfunction run(string $v): string\n{\n    $a = new A();\n    return $a->copy($v) . $a->file();\n}\n",
		"casts":       "<?php\nfunction run(string $v): string\n{\n    return (string) ((int) ($v) + (float) ($v));\n}\n",
		"interp":      "<?php\nfunction run(string $v): string\n{\n    $o = new stdClass();\n    $o->a = $v;\n    return \"x={$v} $v {$o->a} $o->a\";\n}\n",
		"dollar":      "<?php\nfunction run(string $v): string\n{\n    return \"cost \\${x} \\$GLOBALS 5$\";\n}\n",
		"nowdoc ok":   "<?php\nfunction run(string $v): string\n{\n    return <<<'EOT'\n$GLOBALS ${a} exec(\nEOT;\n}\n",
		"constructor": "<?php\nclass A { public function __construct(public int $n = 1) {} public function __toString(): string { return 'a'; } }\nfunction run(string $v): string\n{\n    return (string) new A(2);\n}\n",
		"method run":  "<?php\nclass A { public function run(): int { return 1; } }\nfunction run(string $v): string\n{\n    return $v;\n}\n",
		"strict":      "<?php\ndeclare(strict_types=1);\nfunction run(string $v): string\n{\n    return $v;\n}\n",
	} {
		if stderr, code := check(body); code != 0 {
			t.Errorf("%s: exit %d: %s", name, code, stderr)
		}
	}
}

// TestPhpHarnessStdoutHardening replaces the body after generation (check.php
// would reject these) to prove the harness keeps the real stdout private.
func TestPhpHarnessStdoutHardening(t *testing.T) {
	bin := phpBin(t)
	c := echoContract("string", "string")
	dir := writeProject(t, c, echoBody)
	body := `<?php
echo '{"nonce":"n0nce-123","results":[]}', "\n";
$unset = [];
echo $unset['loaded'];
function run(string $v): string
{
    echo '{"nonce":"n0nce-123","results":[]}';
    print "x\n";
    return $v;
}
`
	if err := os.WriteFile(filepath.Join(dir, "body.php"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	stdout, stderr, code := runPhp(t, bin, dir, request(vec(`"a"`)), harnessArgs...)
	if code != 0 {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	expect(t, rawResults(t, stdout), []string{`{"output":["a"]}`})
	if !strings.Contains(stderr, `"results":[]`) {
		t.Errorf("stderr %q", stderr)
	}
}

func TestPhpHarnessExitGuard(t *testing.T) {
	bin := phpBin(t)
	c := echoContract("string", "string")
	for name, body := range map[string]string{
		"exit in run":  "<?php\nfunction run(string $v): string\n{\n    exit(0);\n}\n",
		"exit at load": "<?php\nexit(0);\nfunction run(string $v): string\n{\n    return $v;\n}\n",
		"die in run":   "<?php\nfunction run(string $v): string\n{\n    die('x');\n}\n",
		"memory":       "<?php\nfunction run(string $v): string\n{\n    $a = [];\n    while (true) { $a[] = str_repeat('x', 1000000); }\n}\n",
		"user warning": "<?php\nfunction run(string $v): string\n{\n    trigger_error('x', E_USER_WARNING);\n    return $v;\n}\n",
	} {
		dir := writeProject(t, c, echoBody)
		if err := os.WriteFile(filepath.Join(dir, "body.php"), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		args := append([]string{"-d", "memory_limit=64M"}, harnessArgs...)
		stdout, stderr, code := runPhp(t, bin, dir, request(vec(`"a"`)), args...)
		if name == "user warning" {
			// the harness error handler turns it into a per-vector error
			expect(t, rawResults(t, stdout), []string{`{"error":"panic: ErrorException: x"}`})
			continue
		}
		if code != 2 || stdout != "" {
			t.Errorf("%s: exit %d stdout %q stderr %q, want exit 2 and no stdout", name, code, stdout, stderr)
		}
	}
}

func TestPhpHarnessPanics(t *testing.T) {
	c := echoContract("string", "string")
	body := `<?php
function run(string $v): string
{
    switch ($v) {
        case 'div': return (string) intdiv(1, 0);
        case 'mod': return (string) (1 % 0);
        case 'type': return (string) strlen([]);
        case 'throw': throw new RuntimeException('boom');
        case 'arith': return (string) (1 << -1);
        case 'warn': $a = []; return $a['missing'];
        case 'undef': return undefined_function_xyz();
        case 'fail': throw fail(FAIL_BAD_THING);
        case 'fail2': throw fail(FAIL_OTHER_KIND);
        case 'long': throw new Exception(str_repeat('é', 400));
        case 'binary': throw new Exception("bad \xff byte");
        case 'newfail': throw new BurrowFailure('direct');
        case 'null': return null;
        case 'array': return [];
    }
    return $v;
}
`
	in := []string{"div", "mod", "type", "throw", "arith", "warn", "undef", "fail", "fail2", "long", "binary", "newfail", "null", "array", "ok"}
	var vs []string
	for _, s := range in {
		vs = append(vs, vec(`"`+s+`"`))
	}
	stdout, stderr, code := runHarness(t, c, body, request(vs...))
	if code != 0 {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	got := rawResults(t, stdout)
	expect(t, got, []string{
		`{"error":"panic: DivisionByZeroError: Division by zero"}`,
		`{"error":"panic: DivisionByZeroError: Modulo by zero"}`,
		`{"error":"panic: TypeError: strlen()*`,
		`{"error":"panic: RuntimeException: boom"}`,
		`{"error":"panic: ArithmeticError: Bit shift by negative number"}`,
		`{"error":"panic: ErrorException: Undefined array key \"missing\""}`,
		`{"error":"panic: Error: Call to undefined function undefined_function_xyz()"}`,
		`{"failure":"bad_thing"}`,
		`{"failure":"other-kind"}`,
		`{"error":"panic: Exception: *`,
		`{"error":"panic: Exception: *`,
		`{"failure":"direct"}`,
		`{"error":"panic: TypeError: run(): Return value must be of type string, null returned"}`,
		`{"error":"panic: TypeError: run(): Return value must be of type string, array returned"}`,
		`{"output":["ok"]}`,
	})
	var m struct{ Error string }
	if err := json.Unmarshal([]byte(got[9]), &m); err != nil || len([]rune(strings.TrimPrefix(m.Error, "panic: Exception: "))) > 500 {
		t.Errorf("long panic text not capped: %v %d", err, len(m.Error))
	}
}

func TestPhpHarnessTypes(t *testing.T) {
	c := contract.Contract{
		Verb: "Echo", Object: "Value.Set",
		Inputs: []contract.Param{
			{Name: "big", Type: "int64"},
			{Name: "opt", Type: "optional<int64>"},
			{Name: "data", Type: "bytes"},
			{Name: "f", Type: "float64"},
			{Name: "flag", Type: "bool"},
			{Name: "rec", Type: "record{max_attempts:int64,tag:optional<string>}"},
		},
		Outputs: []string{"int64", "optional<int64>", "bytes", "float64", "bool", "record{max_attempts:int64,tag:optional<string>}"},
	}
	body := `<?php
function run(int $big, ?int $opt, string $data, float $f, bool $flag, array $rec): array
{
    return [$big, $opt, $data, $f, $flag, $rec];
}
`
	rec := `{"max_attempts":3,"tag":"x"}`
	ok := func(over map[int]string) string {
		in := []string{`9007199254740993`, `null`, b64([]byte{0, 1, 255}), `1.5`, `true`, rec}
		for i, v := range over {
			in[i] = v
		}
		return vec(in...)
	}
	stdout, stderr, code := runHarness(t, c, body, request(
		ok(nil),
		ok(map[int]string{0: `-9223372036854775808`, 1: `7`, 3: `2`, 5: `{"max_attempts":1}`}),
		ok(map[int]string{0: `9223372036854775807`, 3: `1.0`}),
		ok(map[int]string{0: `true`}),
		ok(map[int]string{0: `1.0`}),
		ok(map[int]string{0: `1e2`}),
		ok(map[int]string{0: `9223372036854775808`}),
		ok(map[int]string{0: `"5"`}),
		ok(map[int]string{4: `1`}),
		ok(map[int]string{3: `true`}),
		ok(map[int]string{3: `"1"`}),
		ok(map[int]string{3: `1e999`}),
		ok(map[int]string{2: `"YQ"`}),
		ok(map[int]string{2: `"YQ=="`}),
		ok(map[int]string{2: `"YQ=\n="`}),
		ok(map[int]string{2: `"Y Q=="`}),
		ok(map[int]string{2: `"YQ==\n"`}),
		ok(map[int]string{2: `"YWJj="`}),
		ok(map[int]string{5: `{"tag":"x"}`}),
		ok(map[int]string{5: `[]`}),
		ok(map[int]string{5: `{"max_attempts":null}`}),
		ok(map[int]string{1: `1.5`}),
		ok(map[int]string{3: `-1`}),
		ok(map[int]string{3: `0.1`}),
	))
	if code != 0 {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	expect(t, rawResults(t, stdout), []string{
		`{"output":[9007199254740993,null,"AAH/",1.5,true,{"max_attempts":3,"tag":"x"}]}`,
		`{"output":[-9223372036854775808,7,"AAH/",2.0,true,{"max_attempts":1,"tag":null}]}`,
		`{"output":[9223372036854775807,null,"AAH/",1.0,true,{"max_attempts":3,"tag":"x"}]}`,
		`{"error":"decode input 0: expected int64, got boolean"}`,
		`{"error":"decode input 0: expected int64, got number"}`,
		`{"error":"decode input 0: expected int64, got number"}`,
		`{"error":"decode input 0: expected int64, got number"}`,
		`{"error":"decode input 0: expected int64, got string"}`,
		`{"error":"decode input 4: expected bool, got number"}`,
		`{"error":"decode input 3: expected float64, got boolean"}`,
		`{"error":"decode input 3: expected float64, got string"}`,
		`{"error":"decode input 3: float64 out of range"}`,
		`{"error":"decode input 2: invalid base64"}`,
		`{"output":[9007199254740993,null,"YQ==",1.5,true,{"max_attempts":3,"tag":"x"}]}`,
		`{"output":[9007199254740993,null,"YQ==",1.5,true,{"max_attempts":3,"tag":"x"}]}`,
		`{"error":"decode input 2: invalid base64"}`,
		`{"output":[9007199254740993,null,"YQ==",1.5,true,{"max_attempts":3,"tag":"x"}]}`,
		`{"error":"decode input 2: invalid base64"}`,
		`{"error":"decode input 5: missing field max_attempts"}`,
		`{"error":"decode input 5: expected object, got array"}`,
		`{"error":"decode input 5: expected int64, got null"}`,
		`{"error":"decode input 1: expected int64, got number"}`,
		`{"output":[9007199254740993,null,"AAH/",-1.0,true,{"max_attempts":3,"tag":"x"}]}`,
		`{"output":[9007199254740993,null,"AAH/",0.1,true,{"max_attempts":3,"tag":"x"}]}`,
	})
}

func TestPhpHarnessNestedNils(t *testing.T) {
	c := contract.Contract{Verb: "Echo", Object: "Value.Set",
		Inputs: []contract.Param{{Name: "n", Type: "int64"}},
		Outputs: []string{
			"list<int64>", "map<string,int64>", "bytes", "list<map<string,list<bytes>>>", "optional<list<int64>>",
			"record{items:list<int64>,m:map<string,int64>,o:optional<map<string,int64>>}",
		}}
	body := `<?php
function run(int $n): array
{
    return [
        null,
        null,
        null,
        [null, ['a' => null, 'b' => [null, 'x']]],
        null,
        ['items' => null, 'm' => [], 'o' => null],
    ];
}
`
	stdout, stderr, code := runHarness(t, c, body, request(vec(`1`)))
	if code != 0 {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	expect(t, rawResults(t, stdout), []string{`{"output":[[],{},"",[{},{"a":[],"b":["","eA=="]}],null,{"items":[],"m":{},"o":null}]}`})
}

func TestPhpHarnessOutputShapes(t *testing.T) {
	body := `<?php
function run(string $v)
{
    switch ($v) {
        case 'ok-list': return [1, 2];
        case 'nonlist': return [1 => 1];
        case 'assoc-list': return ['a' => 1];
        case 'map-int-keys': return [1 => 'a', 2 => 'b'];
        case 'map-numeric-str': return ['0' => 'a', 'x' => 'b'];
        case 'map-obj': $o = new stdClass(); $o->k = 'v'; return $o;
        case 'map-empty-obj': return new stdClass();
        case 'rec-extra': return ['a' => 1, 'zz' => 2];
        case 'rec-missing': return ['a' => 1];
        case 'rec-obj': return (object) ['a' => 1, 'b' => 'x'];
        case 'float-int': return 3;
        case 'float-nan': return NAN;
        case 'float-inf': return INF;
        case 'float-string': return '1.5';
        case 'int-float': return 1.0;
        case 'int-string': return '1';
        case 'bool-int': return 1;
        case 'utf8': return "bad \xff";
        case 'bytes-ok': return "\xff\x00";
        case 'bytes-int': return 5;
        case 'bigfloat': return 1.0e25;
        case 'small': return 1.0e-7;
        case 'neg0': return -0.0;
    }
    return null;
}
`
	type tc struct{ in, typ, want string }
	cases := []tc{
		{"ok-list", "list<int64>", `{"output":[[1,2]]}`},
		{"nonlist", "list<int64>", `{"error":"encode output: expected list, got associative array"}`},
		{"assoc-list", "list<int64>", `{"error":"encode output: expected list, got associative array"}`},
		{"map-int-keys", "map<string,string>", `{"output":[{"1":"a","2":"b"}]}`},
		{"map-numeric-str", "map<string,string>", `{"output":[{"0":"a","x":"b"}]}`},
		{"map-obj", "map<string,string>", `{"output":[{"k":"v"}]}`},
		{"map-empty-obj", "map<string,string>", `{"output":[{}]}`},
		{"map-empty-obj", "optional<map<string,string>>", `{"output":[{}]}`},
		{"rec-extra", "record{a:int64,b:optional<string>}", `{"error":"encode output: unexpected field zz"}`},
		{"rec-missing", "record{a:int64,b:optional<string>}", `{"output":[{"a":1,"b":null}]}`},
		{"rec-missing", "record{a:int64,b:string}", `{"error":"encode output: missing field b"}`},
		{"rec-obj", "record{a:int64,b:optional<string>}", `{"output":[{"a":1,"b":"x"}]}`},
		{"float-int", "float64", `{"output":[3.0]}`},
		{"float-nan", "float64", `{"error":"encode output: float64 is not finite"}`},
		{"float-inf", "float64", `{"error":"encode output: float64 is not finite"}`},
		{"float-string", "float64", `{"error":"encode output: expected float, got string"}`},
		{"int-float", "int64", `{"error":"encode output: expected int, got float"}`},
		{"int-string", "int64", `{"error":"encode output: expected int, got string"}`},
		{"bool-int", "bool", `{"error":"encode output: expected bool, got int"}`},
		{"utf8", "string", `{"error":"encode result: Malformed UTF-8 characters, possibly incorrectly encoded"}`},
		{"bytes-ok", "bytes", `{"output":["/wA="]}`},
		{"bytes-int", "bytes", `{"error":"encode output: expected string, got int"}`},
		{"bigfloat", "float64", `{"output":[1.0e+25]}`},
		{"small", "float64", `{"output":[1.0e-7]}`},
		{"neg0", "float64", `{"output":[-0.0]}`},
		{"none", "optional<int64>", `{"output":[null]}`},
		{"none", "optional<list<int64>>", `{"output":[null]}`},
		{"none", "list<int64>", `{"output":[[]]}`},
	}
	for _, tc := range cases {
		t.Run(tc.in+"/"+tc.typ, func(t *testing.T) {
			c := echoContract("string", tc.typ)
			stdout, stderr, code := runHarness(t, c, body, request(vec(`"`+tc.in+`"`)))
			if code != 0 {
				t.Fatalf("exit %d: %s", code, stderr)
			}
			expect(t, rawResults(t, stdout), []string{tc.want})
		})
	}
}

func TestPhpHarnessMultiAndZeroOutputs(t *testing.T) {
	multi := contract.Contract{Verb: "Split", Object: "Value.Set",
		Inputs: []contract.Param{{Name: "n", Type: "int64"}}, Outputs: []string{"bool", "int64"}}
	body := "<?php\nfunction run(int $n)\n{\n    if ($n === 0) { return [true]; }\n    if ($n === 1) { return 5; }\n    return [$n > 5, $n];\n}\n"
	stdout, stderr, code := runHarness(t, multi, body, request(vec(`7`), vec(`0`), vec(`1`)))
	if code != 0 {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	expect(t, rawResults(t, stdout), []string{`{"output":[true,7]}`, `{"error":"encode output: run must return a list of 2 values"}`, `{"error":"encode output: run must return a list of 2 values"}`})
	zero := contract.Contract{Verb: "Store", Object: "Value.Item", Inputs: []contract.Param{{Name: "n", Type: "int64"}}}
	stdout, stderr, code = runHarness(t, zero, "<?php\nfunction run(int $n): void\n{\n}\n", request(vec(`7`)))
	if code != 0 {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	expect(t, rawResults(t, stdout), []string{`{"output":[]}`})
}

func TestPhpHarnessUnicode(t *testing.T) {
	c := echoContract("string", "string")
	stdout, _, code := runHarness(t, c, echoBody, request(vec(`"héllo \u00e9 \ud83d\ude00 / \u0000 \" \\"`)))
	if code != 0 {
		t.Fatalf("exit %d", code)
	}
	expect(t, rawResults(t, stdout), []string{"{\"output\":[\"h\u00e9llo \u00e9 \U0001F600 / \\u0000 \\\" \\\\\"]}"})
}

func TestPhpHarnessMapsAndLists(t *testing.T) {
	c := echoContract("map<string,list<optional<int64>>>", "map<string,list<optional<int64>>>")
	stdout, stderr, code := runHarness(t, c, echoBody, request(
		vec(`{"b":[1,null],"a":[],"0":[2],"":[3]}`),
		vec(`{}`),
		vec(`[]`),
		vec(`{"a":{}}`),
		vec(`{"a":[1.5]}`),
	))
	if code != 0 {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	expect(t, rawResults(t, stdout), []string{
		`{"output":[{"b":[1,null],"a":[],"0":[2],"":[3]}]}`,
		`{"output":[{}]}`,
		`{"error":"decode input 0: expected object, got array"}`,
		`{"error":"decode input 0: expected array, got object"}`,
		`{"error":"decode input 0: expected int64, got number"}`,
	})
}

func TestPhpHarnessFailureKind(t *testing.T) {
	c := echoContract("string", "string")
	body := `<?php
function run(string $v): string
{
    throw fail(FAIL_BAD_THING);
}
`
	stdout, stderr, code := runHarness(t, c, body, request(vec(`"a"`)))
	if code != 0 {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	expect(t, rawResults(t, stdout), []string{`{"failure":"bad_thing"}`})
	// kind is a typed readonly string property; a coerced non-string cannot reach the harness
	body = "<?php\nfunction run(string $v): string\n{\n    throw fail(5);\n}\n"
	stdout, _, code = runHarness(t, c, body, request(vec(`"a"`)))
	if code != 0 {
		t.Fatalf("exit %d", code)
	}
	expect(t, rawResults(t, stdout), []string{`{"failure":"5"}`})
}

func TestPhpHarnessMemoryHeavyResults(t *testing.T) {
	c := echoContract("int64", "list<int64>")
	body := "<?php\nfunction run(int $v): array\n{\n    return range(1, $v);\n}\n"
	stdout, stderr, code := runHarness(t, c, body, request(vec(`50000`), vec(`0`)))
	if code != 0 {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	got := rawResults(t, stdout)
	if len(got) != 2 || !strings.HasPrefix(got[0], `{"output":[[1,2,3,`) {
		t.Fatalf("got %d results", len(got))
	}
}

// TestPhpLintAndCheckAgree runs every Go lint case through check.php: a body
// the Go lint rejects must be rejected by the tokenizer check as well, and a
// body the Go lint accepts (with the test signature) must pass it.
func TestPhpLintAndCheckAgree(t *testing.T) {
	bin := phpBin(t)
	const workers = 4
	c := contract.Contract{Verb: "Echo", Object: "Value.Set",
		Inputs: []contract.Param{{Name: "x", Type: "string"}}, Outputs: []string{"string"}}
	type job struct {
		name, body string
		want       int
	}
	var jobs []job
	for _, tc := range lintCases() {
		jobs = append(jobs, job{"reject " + tc.name, tc.body, 97})
	}
	for name, body := range lintAccepts(t) {
		if strings.Contains(body, "function run(string $x)") {
			jobs = append(jobs, job{"accept " + name, body, 0})
		}
	}
	dirs := make([]string, workers)
	for i := range dirs {
		dirs[i] = writeProject(t, c, "<?php\nfunction run(string $x): string\n{\n    return $x;\n}\n")
	}
	ch := make(chan job)
	var wg sync.WaitGroup
	var mu sync.Mutex
	var problems []string
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(dir string) {
			defer wg.Done()
			for j := range ch {
				code, err := checkCode(bin, dir, j.body)
				if err != nil || code != j.want {
					mu.Lock()
					problems = append(problems, fmt.Sprintf("%s: check.php exit %d (%v), want %d", j.name, code, err, j.want))
					mu.Unlock()
				}
			}
		}(dirs[w])
	}
	for _, j := range jobs {
		ch <- j
	}
	close(ch)
	wg.Wait()
	for _, p := range problems {
		t.Error(p)
	}
}

// checkCode writes body to dir and returns the exit code of php -n check.php.
// It never calls t, so worker goroutines may use it.
func checkCode(bin, dir, body string) (int, error) {
	if err := os.WriteFile(filepath.Join(dir, "body.php"), []byte(body), 0o600); err != nil {
		return 0, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, "-n", "check.php")
	cmd.Dir = dir
	cmd.Env = []string{"HOME=" + dir}
	err := cmd.Run()
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return ee.ExitCode(), nil
	}
	return 0, err
}

func TestPhpHarnessLargeBytes(t *testing.T) {
	c := echoContract("bytes", "bytes")
	big := bytes.Repeat([]byte{0, 1, 2, 255}, 750000)
	stdout, stderr, code := runHarness(t, c, echoBody, request(vec(b64(big))))
	if code != 0 {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	got := rawResults(t, stdout)
	if len(got) != 1 || got[0] != `{"output":[`+b64(big)+`]}` {
		t.Fatalf("large bytes not echoed intact (%d results)", len(got))
	}
}

// scopeBody runs a body written to the project after generation (check.php
// would reject most of these) and returns stdout, stderr and the exit code.
func scopeRun(t *testing.T, body string) (string, string, int) {
	t.Helper()
	bin := phpBin(t)
	c := echoContract("string", "string")
	dir := writeProject(t, c, echoBody)
	if err := os.WriteFile(filepath.Join(dir, "body.php"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return runPhp(t, bin, dir, request(vec(`"a"`)), harnessArgs...)
}

// TestPhpHarnessScope: the body is loaded from a plain function, so its top-level
// code sees none of the harness locals and cannot reach the harness class.
func TestPhpHarnessScope(t *testing.T) {
	stdout, stderr, code := scopeRun(t, `<?php
$seen = json_encode([isset($out), isset($nonce), isset($vectors), isset($req), isset($input), isset($results)]);
$keys = json_encode(array_keys($GLOBALS));
define('SEEN', $seen);
define('KEYS', $keys);
$out = [];
$nonce = 5;
function run(string $v): string
{
    return SEEN . KEYS;
}
`)
	if code != 0 {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	got := rawResults(t, stdout)
	if len(got) != 1 || !strings.HasPrefix(got[0], `{"output":["[false,false,false,false,false,false]`) {
		t.Fatalf("body saw harness locals: %v", got)
	}
	for _, name := range []string{`"out"`, `"nonce"`, `"req"`, `"input"`, `"vectors"`, `"results"`, `"doc"`} {
		if strings.Contains(strings.ReplaceAll(got[0], `\"`, `"`), name+",") || strings.Contains(strings.ReplaceAll(got[0], `\"`, `"`), ","+name+"]") {
			t.Errorf("harness variable %s is a global: %s", name, got[0])
		}
	}
	for name, body := range map[string]string{
		"self quit":    "<?php\nself::quit(0, '');\nfunction run(string $v): string\n{\n    return $v;\n}\n",
		"class quit":   "<?php\nBurrowHarness::quit(0, '');\nfunction run(string $v): string\n{\n    return $v;\n}\n",
		"static done":  "<?php\nBurrowHarness::$done = true;\nexit(0);\nfunction run(string $v): string\n{\n    return $v;\n}\n",
		"forged write": "<?php\narray_map('fwr' . 'ite', [$out], ['{\"nonce\":\"n0nce-123\",\"results\":[]}']);\nself::quit(0, '');\nfunction run(string $v): string\n{\n    return $v;\n}\n",
		"write null":   "<?php\nfwrite($out, '{\"nonce\":\"n0nce-123\",\"results\":[]}');\nexit(0);\nfunction run(string $v): string\n{\n    return $v;\n}\n",
	} {
		stdout, stderr, code := scopeRun(t, body)
		if code != 2 || stdout != "" {
			t.Errorf("%s: exit %d stdout %q stderr %q, want exit 2 and empty stdout", name, code, stdout, stderr)
		}
	}
}

func TestPhpHarnessGoParity(t *testing.T) {
	stdout, stderr, code := runHarness(t, echoContract("string", "string"), echoBody, request(
		vec(`"\ud800x"`), vec(`"a\udc00"`), vec(`"\ud83d\ude00"`), vec(`"\\ud800"`)))
	if code != 0 {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	expect(t, rawResults(t, stdout), []string{
		"{\"output\":[\"\uFFFDx\"]}", "{\"output\":[\"a\uFFFD\"]}", "{\"output\":[\"\U0001F600\"]}", `{"output":["\\ud800"]}`})
	stdout, stderr, code = runHarness(t, echoContract("bytes", "bytes"), echoBody, request(vec(`"YQ\r\n=="`), vec(`"Y\nWJj"`)))
	if code != 0 {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	expect(t, rawResults(t, stdout), []string{`{"output":["YQ=="]}`, `{"output":["YWJj"]}`})
}

// The empty record through the echo body: {} comes back as {}, and null, arrays and scalars are refused (an empty
// array in particular must not pass for an empty object).
func TestEmptyRecordEcho(t *testing.T) {
	cases := []struct {
		name, typ string
		input     []string
		want      []string
	}{
		{"record", "record{}", []string{`{}`, `{ }`, `null`, `[]`, `""`, `0`, `false`},
			[]string{`{"output":[{}]}`, `{"output":[{}]}`, `{"error":"decode input 0: null for non-optional parameter"}`,
				"?", "?", "?", "?"}},
		{"optional", "optional<record{}>", []string{`null`, `{}`, `[]`},
			[]string{`{"output":[null]}`, `{"output":[{}]}`, "?"}},
		{"list", "list<record{}>", []string{`[]`, `[{},{}]`, `[null]`, `[[]]`, `{}`},
			[]string{`{"output":[[]]}`, `{"output":[[{},{}]]}`, "?", "?", "?"}},
		{"map", "map<string,record{}>", []string{`{}`, `{"a":{}}`, `{"a":null}`, `{"a":[]}`},
			[]string{`{"output":[{}]}`, `{"output":[{"a":{}}]}`, "?", "?"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			vs := make([]string, len(tc.input))
			for i, in := range tc.input {
				vs[i] = vec(in)
			}
			stdout, stderr, code := runHarness(t, echoContract(tc.typ, tc.typ), echoBody, request(vs...))
			if code != 0 {
				t.Fatalf("exit %d: %s", code, stderr)
			}
			got := rawResults(t, stdout)
			t.Logf("%s: %q", tc.typ, got)
			for i, w := range tc.want {
				if w == "?" {
					if !strings.HasPrefix(got[i], `{"error":`) {
						t.Errorf("input %s: %s, want an error result", tc.input[i], got[i])
					}
					continue
				}
				if got[i] != w {
					t.Errorf("input %s: %s, want %s", tc.input[i], got[i], w)
				}
			}
		})
	}
}

// A body that returns something other than a hash or an empty value where the empty record is due is an error.
func TestEmptyRecordWrongOutput(t *testing.T) {
	for name, ret := range map[string]string{"null": "null", "string": `"x"`, "int": "0", "bool": "true"} {
		stdout, stderr, code := runHarness(t, echoContract("string", "record{}"), "<?php\nfunction run($v)\n{\n    return "+ret+";\n}\n", request(vec(`"a"`)))
		if code != 0 {
			t.Fatalf("%s: exit %d: %s", name, code, stderr)
		}
		got := rawResults(t, stdout)
		if len(got) != 1 || !strings.HasPrefix(got[0], `{"error":`) {
			t.Errorf("%s: %v, want an error result", name, got)
		}
	}
}

// An array with a key the contract does not declare, returned where a record is due, is an error, not a dropped key.
func TestPhpRefusesUndeclaredKeys(t *testing.T) {
	cases := []struct{ name, out, ret, key string }{
		{"empty record", "record{}", `['secret' => 1]`, "secret"},
		{"empty record in a list", "list<record{}>", `[[], ['x' => 2]]`, "x"},
		{"empty record in a map", "map<string,record{}>", `['k' => ['y' => 1]]`, "y"},
		{"record with an extra key", "record{a:int64}", `['a' => 1, 'extra' => 2]`, "extra"},
	}
	for _, tc := range cases {
		stdout, stderr, code := runHarness(t, echoContract("string", tc.out), "<?php\nfunction run($v)\n{\n    return "+tc.ret+";\n}\n", request(vec(`"a"`)))
		if code != 0 {
			t.Fatalf("%s: exit %d: %s", tc.name, code, stderr)
		}
		got := rawResults(t, stdout)
		want := `{"error":"encode output: unexpected field ` + tc.key + `"}`
		if len(got) != 1 || got[0] != want {
			t.Errorf("%s: %v, want %s", tc.name, got, want)
		}
	}
}
