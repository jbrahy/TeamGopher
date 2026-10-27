package perlcode

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/TeamGopher/burrow/contract"
	"github.com/TeamGopher/burrow/plugin"
)

// perlBin returns a perl able to run the generated harness (5.26 or newer) or
// skips the test. These tests run only bodies written in this file or in
// examples/, never untrusted code.
func perlBin(t *testing.T) string {
	t.Helper()
	if testing.Short() {
		t.Skip("short mode")
	}
	bin, err := exec.LookPath("perl")
	if err != nil {
		t.Skip("perl not found")
	}
	if exec.Command(bin, "-e", "exit($] >= 5.026 ? 0 : 1);").Run() != nil {
		t.Skip("perl older than 5.26")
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

// runPerl runs perl with args in dir under a minimal environment and a 60 s limit.
func runPerl(t *testing.T, bin, dir, stdin string, args ...string) (string, string, int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, append([]string{"-I" + dir}, args...)...)
	cmd.Dir = dir
	cmd.Env = []string{"HOME=" + t.TempDir(), "PERL_HASH_SEED=0", "PERL_PERTURB_KEYS=0"}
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

// runHarness follows the spec script: check.pl, perl -c, then the harness.
func runHarness(t *testing.T, c contract.Contract, body, stdin string) (string, string, int) {
	t.Helper()
	bin := perlBin(t)
	dir := writeProject(t, c, body)
	if _, errOut, code := runPerl(t, bin, dir, "", "check.pl"); code != 0 {
		t.Fatalf("check.pl exit %d: %s", code, errOut)
	}
	if _, errOut, code := runPerl(t, bin, dir, "", "-c", "body.pl"); code != 0 {
		t.Fatalf("perl -c exit %d: %s", code, errOut)
	}
	return runPerl(t, bin, dir, stdin, "harness.pl")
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

const echoBody = "sub run {\n    my ($v) = @_;\n    return $v;\n}\n"

func TestPerlGeneratedFilesCompile(t *testing.T) {
	bin := perlBin(t)
	contracts := []contract.Contract{hmacContract(t), trimContract(t), echoContract("record{a:int64,b:optional<list<bytes>>}", "map<string,list<optional<float64>>>")}
	bodies := []string{string(readBody(t, "hmac/body.pl.txt")), string(readBody(t, "trim/body.pl.txt")), echoBody}
	for i, c := range contracts {
		dir := writeProject(t, c, bodies[i])
		for _, f := range []string{"BurrowTypes.pm", "body.pl", "check.pl", "harness.pl"} {
			if out, errOut, code := runPerl(t, bin, dir, "", "-c", f); code != 0 {
				t.Errorf("contract %d: perl -c %s: exit %d: %s%s", i, f, code, out, errOut)
			}
		}
	}
}

func TestPerlHarnessRuns(t *testing.T) {
	c := hmacContract(t)
	key, msg := []byte("Jefe"), []byte("what do ya want for nothing?")
	sig, _ := base64.StdEncoding.DecodeString("W9zBRr9gdU5qBCQmCJV1x1oAPwidJzmDnexYuWTsOEM=")
	stdout, stderr, code := runHarness(t, c, string(readBody(t, "hmac/body.pl.txt")), request(
		vec(b64(key), b64(msg), b64(sig)),
		vec(b64(key), b64(msg), b64([]byte("nope"))),
		vec(b64(nil), b64(msg), b64(sig)),
		vec(`"@@@"`, b64(msg), b64(sig)),
		vec(`"YR=="`, b64(msg), b64(sig)),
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
		`{"error":"decode input 0: invalid base64"}`,
		`{"error":"decode input 0: invalid base64"}`,
		`{"error":"decode input: want 3 values, got 2"}`,
		`{"error":"decode input 0: null for non-optional parameter"}`,
	})
}

func TestPerlHarnessNonceAndRequest(t *testing.T) {
	c := echoContract("string", "string")
	for _, in := range []string{``, `not json`, `[]`, `{"vectors":[]}`, `{"nonce":"","vectors":[]}`, `{"nonce":"n","vectors":5}`, `{"nonce":"n","vectors":[]} x`, "{\"nonce\":\"\xff\",\"vectors\":[]}"} {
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

func TestPerlHarnessSyntaxError(t *testing.T) {
	bin := perlBin(t)
	dir := writeProject(t, echoContract("string", "string"), "sub run {\n    my ($v) = @_;\n    return $v +;\n}\n")
	if _, errOut, code := runPerl(t, bin, dir, "", "check.pl"); code != 0 {
		t.Fatalf("check.pl rejects a syntax error it cannot see: %d %s", code, errOut)
	}
	if _, errOut, code := runPerl(t, bin, dir, "", "-c", "body.pl"); code == 0 || !strings.Contains(errOut, "body.pl") {
		t.Fatalf("perl -c exit %d: %s", code, errOut)
	}
	stdout, _, code := runPerl(t, bin, dir, request(vec(`"a"`)), "harness.pl")
	if code != 2 || stdout != "" {
		t.Errorf("harness on a broken body: exit %d stdout %q", code, stdout)
	}
}

// TestPerlLintAndCheckAgree runs every Go lint case and every accepted body
// through check.pl.
func TestPerlLintAndCheckAgree(t *testing.T) {
	bin := perlBin(t)
	c := contract.Contract{Verb: "Echo", Object: "Value.Set",
		Inputs: []contract.Param{{Name: "x", Type: "string"}}, Outputs: []string{"string"}}
	dir := writeProject(t, c, "sub run { my ($x) = @_; return $x; }\n")
	check := func(body string) (int, string) {
		if err := os.WriteFile(filepath.Join(dir, "body.pl"), []byte(bodyPrologue+body+bodyTail), 0o600); err != nil {
			t.Fatal(err)
		}
		_, errOut, code := runPerl(t, bin, dir, "", "check.pl")
		return code, errOut
	}
	for _, tc := range lintCases() {
		code, errOut := check(tc.body)
		if code != 97 {
			t.Errorf("reject %s: check.pl exit %d, Go lint rejects it", tc.name, code)
			continue
		}
		goErr := (Lang{}).Lint([]byte(tc.body))
		if goErr != nil && strings.TrimSpace(errOut) != goErr.Error() && !strings.Contains(tc.name, "UTF-8") {
			t.Errorf("%s: messages differ:\n go: %v\n pl: %s", tc.name, goErr, errOut)
		}
	}
	for name, body := range lintAccepts(t) {
		if code, errOut := check(body); code != 0 {
			t.Errorf("accept %s: check.pl exit %d (%s), Go lint accepts it", name, code, errOut)
		}
	}
}

// TestPerlLintBeforeCompile proves that a hostile BEGIN block or use statement
// is rejected by check.pl without perl -c running: the marker files, which the
// hostile code would create, must not exist.
func TestPerlLintBeforeCompile(t *testing.T) {
	bin := perlBin(t)
	c := echoContract("string", "string")
	dir := writeProject(t, c, echoBody)
	marker := filepath.Join(dir, "marker")
	for name, body := range map[string]string{
		"BEGIN":     "BEGIN { mkdir('" + marker + "') }\n" + echoBody,
		"BEGIN nl":  "BEGIN\n{\n  CORE::mkdir('" + marker + "');\n}\n" + echoBody,
		"use":       "use lib '" + dir + "/evil';\n" + echoBody,
		"use const": "use constant X => mkdir('" + marker + "');\n" + echoBody,
		"no":        "no strict;\nBEGIN { $x = 1 }\n" + echoBody,
		"require":   "BEGIN { require '" + dir + "/evil.pl' }\n" + echoBody,
	} {
		if err := os.WriteFile(filepath.Join(dir, "evil.pl"), []byte("mkdir('"+marker+"'); 1;\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := (Lang{}).Generate(c, []byte(body)); err == nil || !errors.Is(err, plugin.ErrInput) {
			t.Errorf("%s: Generate accepted a hostile body: %v", name, err)
		}
		// Bypass Generate: place the hostile body in body.pl as a sandbox user could
		// not, and let check.pl, then perl -c in the spec order, decide.
		if err := os.WriteFile(filepath.Join(dir, "body.pl"), []byte(bodyPrologue+body+bodyTail), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, _, code := runPerl(t, bin, dir, "", "check.pl"); code != 97 {
			t.Errorf("%s: check.pl exit %d, want 97", name, code)
		}
		if _, err := os.Stat(marker); err == nil {
			t.Fatalf("%s: marker exists, hostile code ran", name)
		}
	}
	// Control: perl -c really does run BEGIN, so the marker would appear without the lint.
	if err := os.WriteFile(filepath.Join(dir, "ctl.pl"), []byte("BEGIN { mkdir('"+marker+"') }\n1;\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runPerl(t, bin, dir, "", "-c", "ctl.pl")
	if _, err := os.Stat(marker); err != nil {
		t.Fatal("control failed: perl -c did not run the BEGIN block")
	}
}

func TestPerlHarnessStdoutHardening(t *testing.T) {
	c := echoContract("string", "string")
	// The lint refuses print, so a body that writes to STDOUT is built from a
	// string concatenation the lint cannot see through only when it would run
	// code from data, which it also refuses. Here the body just returns.
	stdout, _, code := runHarness(t, c, echoBody, request(vec(`"a"`)))
	if code != 0 {
		t.Fatalf("exit %d", code)
	}
	expect(t, rawResults(t, stdout), []string{`{"output":["a"]}`})
}

// writeRawBody replaces body.pl with prologue + body + tail without the lint,
// to show what the harness itself withstands when a body gets past the lint.
// The bodies in these tests only read variables or print to prove a point.
func writeRawBody(t *testing.T, dir, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, "body.pl"), []byte(bodyPrologue+body+bodyTail), 0o600); err != nil {
		t.Fatal(err)
	}
}

// TestPerlHarnessIsolationLint: every way a body could name harness state or
// forge a document is refused by the lint.
func TestPerlHarnessIsolationLint(t *testing.T) {
	c := echoContract("string", "string")
	for name, hostile := range map[string]string{
		"harness var":   "sub run { return defined($Burrow::Harness::REAL) ? 'a' : 'b'; }\n",
		"harness call":  "sub run { Burrow::Harness::main(); return 'x'; }\n",
		"harness ref":   "sub run { return \\&{\"Burrow::Harness::result_for\"}; }\n",
		"main var":      "sub run { return $main::nonce; }\n",
		"caller":        "sub run { my @c = caller(0); return $c[0]; }\n",
		"symbol walk":   "sub run { my @k = keys %main::; return scalar @k; }\n",
		"stash elem":    "sub run { return $main::{run}; }\n",
		"glob by name":  "sub run { return ${*{\"main::nonce\"}}; }\n",
		"print STDOUT":  "sub run { print STDOUT \"{}\\n\"; return 'x'; }\n",
		"print":         "sub run { print \"{}\\n\"; return 'x'; }\n",
		"fd reopen":     "sub run { open(my $o, '>&=', 3); return 'x'; }\n",
		"string eval":   "sub run { eval \"print 1\"; return 'x'; }\n",
		"do harness":    "sub run { do './harness.pl'; return 'x'; }\n",
		"padwalker":     "use PadWalker qw(peek_my);\nsub run { return 'x'; }\n",
		"B":             "use B;\nsub run { return 'x'; }\n",
		"Devel":         "sub run { return Devel::Peek::Dump($_[0]); }\n",
		"symbolic call": "sub run { my $n = 'Burrow::Harness::main'; return &$n(); }\n",
		"stash by name": "sub run { no strict 'refs'; return scalar %{'Burrow::Harness::'}; }\n",
	} {
		if _, err := (Lang{}).Generate(c, []byte(hostile)); err == nil {
			t.Errorf("%s: hostile body accepted by the lint", name)
		}
	}
}

// TestPerlHarnessIsolationRuntime goes past the lint on purpose. The harness
// keeps the real stdout handle in a file lexical and the nonce in a lexical of
// main, and loads the body with require, so the body sees neither by name,
// through the symbol table or by writing to the descriptor.
func TestPerlHarnessIsolationRuntime(t *testing.T) {
	bin := perlBin(t)
	c := echoContract("string", "string")
	run := func(body string) (string, string, int) {
		dir := writeProject(t, c, echoBody)
		writeRawBody(t, dir, body)
		return runPerl(t, bin, dir, request(vec(`"a"`)), "harness.pl")
	}
	// 1. By name and through the symbol table: nothing is there.
	stdout, stderr, code := run(`
sub run {
    no strict 'refs';
    my @names = sort keys %{'Burrow::Harness::'};
    my @bad = grep { /^(REAL|DONE|nonce|req|vectors|text|raw)$/ } @names;
    my @vars = grep { defined ${$_} } ('main::REAL', 'main::nonce', 'main::out', 'Burrow::Harness::REAL', 'Burrow::Harness::nonce');
    return 'bad=' . join(',', @bad) . ';vars=' . join(',', @vars);
}
`)
	if code != 0 {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	expect(t, rawResults(t, stdout), []string{`{"output":["bad=;vars="]}`})
	// 2. Printing to STDOUT or STDERR from the body never reaches the real stdout.
	stdout, stderr, code = run(`
sub run {
    print STDOUT '{"nonce":"forged","results":[]}', "\n";
    print "x\n";
    return 'real';
}
`)
	if code != 0 {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	expect(t, rawResults(t, stdout), []string{`{"output":["real"]}`})
	if !strings.Contains(stderr, "forged") {
		t.Errorf("the body's output did not go to stderr: %q", stderr)
	}
	// 3. Calling the harness again cannot write a document: stdin is empty by then.
	stdout, _, code = run("sub run { Burrow::Harness::main(); return 'x'; }\n")
	if code != 2 || stdout != "" {
		t.Errorf("re-entering the harness: exit %d stdout %q, want exit 2 and no stdout", code, stdout)
	}
	// 4. Writing to the saved descriptor needs open, which the lint refuses; without
	// the lint it can only add a document with a guessed nonce, which the parser rejects.
	stdout, _, code = run(`
sub run {
    open(my $o, '>&=', 3) or return 'nofd';
    print $o '{"nonce":"guess","results":[]}', "\n";
    close($o);
    return 'x';
}
`)
	if code == 0 {
		if _, err := plugin.ParseResults([]byte(stdout), nonce); err == nil {
			t.Errorf("a forged document was accepted: %q", stdout)
		}
	}
}

func TestPerlHarnessPanics(t *testing.T) {
	c := echoContract("string", "string")
	body := `
sub run {
    my ($v) = @_;
    die "boom\n" if $v eq 'die';
    die { code => 7 } if $v eq 'hash';
    die fail(FAIL_BAD_THING) if $v eq 'fail';
    die fail(FAIL_OTHER_KIND) if $v eq 'other';
    die fail([1]) if $v eq 'refkind';
    die fail(undef) if $v eq 'undefkind';
    my $z = 0;
    return 1 / $z if $v eq 'zero';
    my $r = eval { die fail(FAIL_BAD_THING) };
    return 'recovered' if $v eq 'ev' && !$r;
    warn "noise" if $v eq 'warn';
    return $v;
}
`
	stdout, stderr, code := runHarness(t, c, body, request(
		vec(`"die"`), vec(`"hash"`), vec(`"fail"`), vec(`"other"`), vec(`"refkind"`), vec(`"undefkind"`), vec(`"zero"`),
		vec(`"ev"`), vec(`"warn"`), vec(`"fine"`),
	))
	if code != 0 {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	expect(t, rawResults(t, stdout), []string{
		`{"error":"panic: boom"}`,
		`{"error":"panic: HASH(*`,
		`{"failure":"bad_thing"}`,
		`{"failure":"other-kind"}`,
		`{"error":"invalid failure kind"}`,
		`{"error":"invalid failure kind"}`,
		`{"error":"panic: Illegal division by zero at body.pl line 11."}`,
		`{"output":["recovered"]}`,
		`{"output":["warn"]}`,
		`{"output":["fine"]}`,
	})
}

func TestPerlHarnessTypes(t *testing.T) {
	cases := []struct {
		name, in, out string
		input         []string
		want          []string
	}{
		{"int64 exact", "int64", "int64",
			[]string{`9007199254740993`, `9223372036854775807`, `-9223372036854775808`, `0`, `-0`},
			[]string{`{"output":[9007199254740993]}`, `{"output":[9223372036854775807]}`, `{"output":[-9223372036854775808]}`, `{"output":[0]}`, `{"output":[0]}`}},
		{"int64 strict", "int64", "int64",
			[]string{`1.0`, `true`, `"1"`, `9223372036854775808`, `-9223372036854775809`, `1e2`, `[]`},
			[]string{`{"error":"decode input 0: expected int64, got number"}`, `{"error":"decode input 0: expected int64, got boolean"}`,
				`{"error":"decode input 0: expected int64, got string"}`, `{"error":"decode input 0: int64 out of range"}`,
				`{"error":"decode input 0: int64 out of range"}`, `{"error":"decode input 0: expected int64, got number"}`,
				`{"error":"decode input 0: expected int64, got array"}`}},
		{"float64", "float64", "float64",
			[]string{`1`, `1.5`, `-2.5e3`, `0.1`, `18446744073709551616`, `1e999`, `true`, `"1"`},
			[]string{`{"output":[1]}`, `{"output":[1.5]}`, `{"output":[-2500]}`, `{"output":[0.1]}`, `{"output":[1.8446744073709552e+19]}`,
				`{"error":"decode input 0: float64 out of range"}`, `{"error":"decode input 0: expected float64, got boolean"}`,
				`{"error":"decode input 0: expected float64, got string"}`}},
		{"bool", "bool", "bool",
			[]string{`true`, `false`, `1`, `"true"`},
			[]string{`{"output":[true]}`, `{"output":[false]}`, `{"error":"decode input 0: expected bool, got number"}`, `{"error":"decode input 0: expected bool, got string"}`}},
		{"string", "string", "string",
			[]string{`"h\u00e9llo \ud83d\ude00"`, `"\ud800"`, `"a\u0000b\n\"\\/"`, `""`, `1`},
			[]string{"{\"output\":[\"h\u00e9llo \U0001F600\"]}", "{\"output\":[\"\uFFFD\"]}", `{"output":["a\u0000b\u000a\"\\/"]}`, `{"output":[""]}`, `{"error":"decode input 0: expected string, got number"}`}},
		{"bytes", "bytes", "bytes",
			[]string{`""`, `"AAEC/w=="`, `"AAEC/w"`, `"AAEC/x=="`, `"A A A A"`, `7`},
			[]string{`{"output":[""]}`, `{"output":["AAEC/w=="]}`, `{"error":"decode input 0: invalid base64"}`, `{"error":"decode input 0: invalid base64"}`, `{"error":"decode input 0: invalid base64"}`, `{"error":"decode input 0: expected base64 string, got number"}`}},
		{"optional", "optional<int64>", "optional<int64>",
			[]string{`null`, `5`, `"x"`},
			[]string{`{"output":[null]}`, `{"output":[5]}`, `{"error":"decode input 0: expected int64, got string"}`}},
		{"list", "list<optional<string>>", "list<optional<string>>",
			[]string{`[]`, `["a",null]`, `[1]`, `{}`},
			[]string{`{"output":[[]]}`, `{"output":[["a",null]]}`, `{"error":"decode input 0: expected string, got number"}`, `{"error":"decode input 0: expected array, got object"}`}},
		{"map", "map<string,int64>", "map<string,int64>",
			[]string{`{}`, `{"b":2,"a":1}`, `{"a":"x"}`, `[]`},
			[]string{`{"output":[{}]}`, `{"output":[{"a":1,"b":2}]}`, `{"error":"decode input 0: expected int64, got string"}`, `{"error":"decode input 0: expected object, got array"}`}},
		{"record", "record{id:int64,tag:optional<string>}", "record{id:int64,tag:optional<string>}",
			[]string{`{"id":1,"tag":"x"}`, `{"id":1}`, `{"tag":"x"}`, `{"id":1,"extra":3}`},
			[]string{`{"output":[{"id":1,"tag":"x"}]}`, `{"output":[{"id":1,"tag":null}]}`, `{"error":"decode input 0: missing field id"}`, `{"output":[{"id":1,"tag":null}]}`}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			vs := make([]string, len(tc.input))
			for i, in := range tc.input {
				vs[i] = vec(in)
			}
			stdout, stderr, code := runHarness(t, echoContract(tc.in, tc.out), echoBody, request(vs...))
			if code != 0 {
				t.Fatalf("exit %d: %s", code, stderr)
			}
			expect(t, rawResults(t, stdout), tc.want)
		})
	}
}

func TestPerlHarnessOutputShapes(t *testing.T) {
	cases := []struct {
		name, out, expr, want string
	}{
		{"nil list", "list<int64>", "undef", `{"output":[[]]}`},
		{"nil map", "map<string,int64>", "undef", `{"output":[{}]}`},
		{"nil bytes", "bytes", "undef", `{"output":[""]}`},
		{"nested nil", "list<list<bytes>>", "[undef, [undef]]", `{"output":[[[],[""]]]}`},
		{"nil optional", "optional<string>", "undef", `{"output":[null]}`},
		{"nil string", "string", "undef", `{"error":"encode output: expected string, got undef"}`},
		{"nil int", "int64", "undef", `{"error":"encode output: expected int64, got undef"}`},
		{"int as string", "int64", "'42'", `{"output":[42]}`},
		{"int trailing newline", "int64", `"42\n"`, `{"error":"encode output: expected int64, got scalar"}`},
		{"int float", "int64", "1.5", `{"error":"encode output: expected int64, got scalar"}`},
		{"int overflow", "int64", "'9223372036854775808'", `{"error":"encode output: int64 out of range"}`},
		{"int ref", "int64", "[1]", `{"error":"encode output: expected int64, got ARRAY"}`},
		{"float int", "float64", "3", `{"output":[3]}`},
		{"float tenth", "float64", "0.1", `{"output":[0.1]}`},
		{"float big", "float64", "1e300", `{"output":[1e+300]}`},
		{"float inf", "float64", "9**9**9", `{"error":"encode output: float64 is not finite"}`},
		{"float nan", "float64", "9**9**9 - 9**9**9", `{"error":"encode output: float64 is not finite"}`},
		{"float padded", "float64", "' 1 '", `{"error":"encode output: expected float64, got scalar"}`},
		{"float newline", "float64", `"1\n"`, `{"error":"encode output: expected float64, got scalar"}`},
		{"float hex", "float64", "'0x10'", `{"error":"encode output: expected float64, got scalar"}`},
		{"float exp string", "float64", "'1.5e3'", `{"output":[1500]}`},
		{"float word", "float64", "'abc'", `{"error":"encode output: expected float64, got scalar"}`},
		{"bool yes", "bool", "1", `{"output":[true]}`},
		{"bool no", "bool", "''", `{"output":[false]}`},
		{"bool zero", "bool", "0", `{"output":[false]}`},
		{"bool not", "bool", "!1", `{"output":[false]}`},
		{"bool two", "bool", "2", `{"error":"encode output: expected bool, got scalar"}`},
		{"bool undef", "bool", "undef", `{"error":"encode output: expected bool, got undef"}`},
		{"bytes wide", "bytes", `"\x{100}"`, `{"error":"encode output: bytes: character above 255"}`},
		{"bytes high", "bytes", `"\xff\x00"`, `{"output":["/wA="]}`},
		{"string wide", "string", `"\x{263a}"`, "{\"output\":[\"\u263a\"]}"},
		{"string latin1", "string", `"\xe9"`, "{\"output\":[\"\u00e9\"]}"},
		{"string control", "string", `"a\x01b"`, `{"output":["a\u0001b"]}`},
		{"string surrogate", "string", `chr(0xD800)`, `{"error":"encode output: string is not valid Unicode"}`},
		{"list hash", "list<int64>", "{}", `{"error":"encode output: expected list, got HASH"}`},
		{"map array", "map<string,int64>", "[]", `{"error":"encode output: expected map, got ARRAY"}`},
		{"map sorted", "map<string,int64>", "{ b => 2, a => 1, c => 3 }", `{"output":[{"a":1,"b":2,"c":3}]}`},
		{"record ok", "record{id:int64,tag:optional<string>}", "{ id => 1 }", `{"output":[{"id":1,"tag":null}]}`},
		{"record extra", "record{id:int64}", "{ id => 1, z => 2 }", `{"error":"encode output: unexpected field z"}`},
		{"record missing", "record{id:int64}", "{}", `{"error":"encode output: missing field id"}`},
		{"record nil", "record{id:int64}", "undef", `{"error":"encode output: expected record, got undef"}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := contract.Contract{Verb: "Make", Object: "Value.Set", Inputs: []contract.Param{{Name: "n", Type: "int64"}}, Outputs: []string{tc.out}}
			stdout, stderr, code := runHarness(t, c, "sub run {\n    my ($n) = @_;\n    return "+tc.expr+";\n}\n", request(vec(`1`)))
			if code != 0 {
				t.Fatalf("exit %d: %s", code, stderr)
			}
			expect(t, rawResults(t, stdout), []string{tc.want})
		})
	}
}

func TestPerlHarnessMultiAndZeroOutputs(t *testing.T) {
	multi := contract.Contract{Verb: "Split", Object: "Value.Set",
		Inputs:  []contract.Param{{Name: "n", Type: "int64"}},
		Outputs: []string{"bool", "int64"}}
	stdout, stderr, code := runHarness(t, multi, "sub run { my ($n) = @_; return ($n > 0, $n * 2) if $n != 5; return (1); }\n", request(vec(`3`), vec(`5`)))
	if code != 0 {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	expect(t, rawResults(t, stdout), []string{`{"output":[true,6]}`, `{"error":"encode output: run must return 2 values, got 1"}`})
	zero := contract.Contract{Verb: "Store", Object: "Value.Item", Inputs: []contract.Param{{Name: "n", Type: "int64"}}}
	stdout, stderr, code = runHarness(t, zero, "sub run { return 7; }\n", request(vec(`3`)))
	if code != 0 {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	expect(t, rawResults(t, stdout), []string{`{"output":[]}`})
}

func TestPerlHarnessUnicodeAndLarge(t *testing.T) {
	c := echoContract("string", "string")
	stdout, _, code := runHarness(t, c, echoBody, request(vec(`"\u2028\u00e9\u4e2d"`)))
	if code != 0 {
		t.Fatal(code)
	}
	expect(t, rawResults(t, stdout), []string{"{\"output\":[\"\u2028\u00e9\u4e2d\"]}"})
	cb := echoContract("bytes", "bytes")
	big := bytes.Repeat([]byte{0, 1, 2, 255}, 1<<20)
	stdout, _, code = runHarness(t, cb, echoBody, request(vec(b64(big))))
	if code != 0 {
		t.Fatalf("exit %d", code)
	}
	if got := rawResults(t, stdout); len(got) != 1 || got[0] != `{"output":[`+b64(big)+`]}` {
		t.Errorf("large bytes round trip failed (%d bytes of output)", len(stdout))
	}
}

func TestPerlHarnessMapKeysSorted(t *testing.T) {
	c := echoContract("map<string,int64>", "map<string,int64>")
	stdout, _, code := runHarness(t, c, echoBody, request(vec(`{"z":1,"y":2,"x":3,"w":4}`)))
	if code != 0 {
		t.Fatal(code)
	}
	expect(t, rawResults(t, stdout), []string{`{"output":[{"w":4,"x":3,"y":2,"z":1}]}`})
}

// TestPerlHarnessDeepRecursion: Perl's Deep recursion warning goes to stderr
// only; the results document on the real stdout is untouched.
func TestPerlHarnessDeepRecursion(t *testing.T) {
	c := echoContract("int64", "int64")
	body := "sub down { my ($n) = @_; return $n <= 0 ? 0 : 1 + down($n - 1); }\nsub run { my ($n) = @_; return down($n); }\n"
	stdout, stderr, code := runHarness(t, c, body, request(vec(`1000`), vec(`5`)))
	if code != 0 {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	expect(t, rawResults(t, stdout), []string{`{"output":[1000]}`, `{"output":[5]}`})
	if !strings.Contains(stderr, "Deep recursion") {
		t.Errorf("expected the warning on stderr, got %q", stderr)
	}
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
	for name, ret := range map[string]string{"undef": "undef", "array ref": "[]", "string": `"x"`, "number": "0"} {
		stdout, stderr, code := runHarness(t, echoContract("string", "record{}"), "sub run {\n    return "+ret+";\n}\n", request(vec(`"a"`)))
		if code != 0 {
			t.Fatalf("%s: exit %d: %s", name, code, stderr)
		}
		got := rawResults(t, stdout)
		if len(got) != 1 || !strings.HasPrefix(got[0], `{"error":`) {
			t.Errorf("%s: %v, want an error result", name, got)
		}
	}
}

// A hash with a key the contract does not declare, returned where a record is due, is an error, not a dropped key.
func TestPerlRefusesUndeclaredKeys(t *testing.T) {
	cases := []struct{ name, out, ret, key string }{
		{"empty record", "record{}", `{secret => 1}`, "secret"},
		{"empty record in a list", "list<record{}>", `[{}, {x => 2}]`, "x"},
		{"empty record in a map", "map<string,record{}>", `{k => {y => 1}}`, "y"},
		{"record with an extra key", "record{a:int64}", `{a => 1, extra => 2}`, "extra"},
	}
	for _, tc := range cases {
		stdout, stderr, code := runHarness(t, echoContract("string", tc.out), "sub run {\n    return "+tc.ret+";\n}\n", request(vec(`"a"`)))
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
