package rustcode

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/TeamGopher/burrow/contract"
	"github.com/TeamGopher/burrow/plugin"
)

// rustcBin returns rustc or skips the test. These tests compile and run only
// bodies written in this file or in examples/, never untrusted code.
func rustcBin(t *testing.T) string {
	t.Helper()
	if testing.Short() {
		t.Skip("short mode")
	}
	if bin, err := exec.LookPath("rustc"); err == nil {
		return bin
	}
	if _, err := os.Stat("/opt/homebrew/bin/rustc"); err == nil {
		return "/opt/homebrew/bin/rustc"
	}
	t.Skip("rustc not found")
	return ""
}

func writeFiles(t *testing.T, p plugin.Project) string {
	t.Helper()
	dir := t.TempDir()
	for n, b := range p.Files {
		if err := os.WriteFile(filepath.Join(dir, n), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// compile builds the directory with rustc and returns the exit code and the
// compiler output.
func compile(t *testing.T, dir string) (int, string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 180*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, rustcBin(t), "--edition", "2021", "-C", "opt-level=1", "-C", "debuginfo=0", "-C", "panic=unwind", "-o", filepath.Join(dir, "h"), "main.rs")
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "TMPDIR="+dir)
	out, err := cmd.CombinedOutput()
	var ee *exec.ExitError
	if err != nil {
		if !errors.As(err, &ee) {
			t.Fatal(err)
		}
		return ee.ExitCode(), string(out)
	}
	return 0, string(out)
}

type runFunc func(stdin string) (stdout, stderr string, code int)

func runner(t *testing.T, dir string) runFunc {
	return func(stdin string) (string, string, int) {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, filepath.Join(dir, "h"))
		cmd.Dir = dir
		cmd.Env = []string{"HOME=" + dir}
		cmd.Stdin = strings.NewReader(stdin)
		var so, se bytes.Buffer
		cmd.Stdout, cmd.Stderr = &so, &se
		code := 0
		if err := cmd.Run(); err != nil {
			var ee *exec.ExitError
			if !errors.As(err, &ee) {
				t.Fatal(err)
			}
			code = ee.ExitCode()
		}
		return so.String(), se.String(), code
	}
}

// build generates, compiles and returns a runner for the body.
func build(t *testing.T, c contract.Contract, body string) runFunc {
	t.Helper()
	rustcBin(t)
	p, err := Lang{}.Generate(c, []byte(body))
	if err != nil {
		t.Fatal(err)
	}
	dir := writeFiles(t, p)
	if code, out := compile(t, dir); code != 0 {
		t.Fatalf("rustc exit %d:\n%s", code, out)
	}
	return runner(t, dir)
}

const nonce = "n0nce-123"

func request(vectors ...string) string {
	return `{"nonce":"` + nonce + `","vectors":[` + strings.Join(vectors, ",") + `]}`
}

func vec(in ...string) string { return `{"input":[` + strings.Join(in, ",") + `]}` }

func results(t *testing.T, stdout string) []plugin.Result {
	t.Helper()
	rs, err := plugin.ParseResults([]byte(stdout), nonce)
	if err != nil {
		t.Fatalf("ParseResults: %v\n%s", err, stdout)
	}
	return rs
}

func rawOut(r plugin.Result) []string {
	var out []string
	for _, o := range r.Output {
		out = append(out, string(o))
	}
	return out
}

const echoContractIn = `[{"name":"s","type":"string"},{"name":"n","type":"int64"},{"name":"f","type":"float64"},{"name":"b","type":"bool"},{"name":"by","type":"bytes"},{"name":"l","type":"list<optional<int64>>"},{"name":"m","type":"map<string,list<string>>"},{"name":"r","type":"record{type:string,items:list<record{x:bool}>,opt:optional<string>}"}]`

func echoContract(t *testing.T) contract.Contract {
	var ins []contract.Param
	if err := json.Unmarshal([]byte(echoContractIn), &ins); err != nil {
		t.Fatal(err)
	}
	outs := make([]string, len(ins))
	for i, p := range ins {
		outs[i] = p.Type
	}
	return contract.Contract{Verb: "Echo", Object: "Value.Set", Inputs: ins, Outputs: outs}
}

const echoBody = `pub fn run(s: String, n: i64, f: f64, b: bool, by: Vec<u8>, l: Vec<Option<i64>>, m: std::collections::BTreeMap<String, Vec<String>>, r: Rec1) -> Result<(String, i64, f64, bool, Vec<u8>, Vec<Option<i64>>, std::collections::BTreeMap<String, Vec<String>>, Rec1), BurrowError> {
    Ok((s, n, f, b, by, l, m, r))
}
`

var echoBase = []string{`"a"`, `1`, `1.5`, `true`, `"AAEC"`, `[1,null]`, `{"k":["x"]}`, `{"type":"t","items":[],"opt":null}`}

func echoVec(replace map[int]string) string {
	in := append([]string(nil), echoBase...)
	for i, v := range replace {
		in[i] = v
	}
	return vec(in...)
}

func TestRustHarnessEchoTypes(t *testing.T) {
	run := build(t, echoContract(t), echoBody)
	stdout, stderr, code := run(request(
		echoVec(nil),
		echoVec(map[int]string{
			0: `"a\"b\\\n\u0001\u00e9\ud83d\ude00"`,
			1: `9223372036854775807`,
			2: `0.1`,
			4: `""`,
			5: `[]`,
			6: `{"z":[],"a":["q","r"]}`,
			7: `{"type":"t\u0000","items":[{"x":true},{"x":false,"extra":1}],"opt":"o","unknown":[1]}`,
		}),
		echoVec(map[int]string{0: `"\ud800x\udc00y\ud800\ud800"`, 1: `-0`, 2: `1e3`, 7: `{"type":"","items":[]}`}),
		echoVec(map[int]string{1: `-9223372036854775808`, 2: `5e-324`}),
		echoVec(map[int]string{2: `1e23`}),
		echoVec(map[int]string{2: `3`, 6: `{"k":["x"],"k":["y"]}`}),
	))
	if code != 0 {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	rs := results(t, stdout)
	if len(rs) != 6 {
		t.Fatalf("got %d results: %s", len(rs), stdout)
	}
	want := [][]string{
		{`"a"`, `1`, `1.5`, `true`, `"AAEC"`, `[1,null]`, `{"k":["x"]}`, `{"items":[],"opt":null,"type":"t"}`},
		{"\"a\\\"b\\\\\\n\\u0001\u00e9\U0001F600\"", `9223372036854775807`, `0.1`, `true`, `""`, `[]`, `{"a":["q","r"],"z":[]}`, `{"items":[{"x":true},{"x":false}],"opt":"o","type":"t\u0000"}`},
		{"\"\ufffdx\ufffdy\ufffd\ufffd\"", `0`, `1000.0`, `true`, `"AAEC"`, `[1,null]`, `{"k":["x"]}`, `{"items":[],"opt":null,"type":""}`},
		{`"a"`, `-9223372036854775808`, `0.000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000005`, `true`, `"AAEC"`, `[1,null]`, `{"k":["x"]}`, `{"items":[],"opt":null,"type":"t"}`},
		{`"a"`, `1`, `1e23`, `true`, `"AAEC"`, `[1,null]`, `{"k":["x"]}`, `{"items":[],"opt":null,"type":"t"}`},
		{`"a"`, `1`, `3.0`, `true`, `"AAEC"`, `[1,null]`, `{"k":["y"]}`, `{"items":[],"opt":null,"type":"t"}`},
	}
	for i, w := range want {
		got := rawOut(rs[i])
		if rs[i].Error != "" || rs[i].Failure != "" {
			t.Errorf("result %d: %+v", i, rs[i])
			continue
		}
		if len(got) != len(w) {
			t.Errorf("result %d: %d outputs", i, len(got))
			continue
		}
		for j := range w {
			if i == 3 && j == 2 {
				var f float64
				if err := json.Unmarshal([]byte(got[j]), &f); err != nil || f != 5e-324 {
					t.Errorf("result 3 float = %s (%v)", got[j], err)
				}
				continue
			}
			if got[j] != w[j] {
				t.Errorf("result %d output %d = %s, want %s", i, j, got[j], w[j])
			}
		}
	}
}

func TestRustHarnessDecodeErrors(t *testing.T) {
	run := build(t, echoContract(t), echoBody)
	cases := []struct {
		name string
		v    string
		want string
	}{
		{"float overflow", echoVec(map[int]string{2: `1e400`}), "decode input 2"},
		{"int fraction", echoVec(map[int]string{1: `1.5`}), "decode input 1"},
		{"int exponent", echoVec(map[int]string{1: `1e2`}), "decode input 1"},
		{"int too big", echoVec(map[int]string{1: `9223372036854775808`}), "decode input 1"},
		{"int string", echoVec(map[int]string{1: `"1"`}), "decode input 1"},
		{"bool number", echoVec(map[int]string{3: `1`}), "decode input 3"},
		{"string number", echoVec(map[int]string{0: `5`}), "decode input 0"},
		{"bytes noncanonical", echoVec(map[int]string{4: `"AB=="`}), "decode input 4"},
		{"bytes bad char", echoVec(map[int]string{4: `"A!A="`}), "decode input 4"},
		{"bytes unpadded", echoVec(map[int]string{4: `"AAE"`}), "decode input 4"},
		{"null non-optional", echoVec(map[int]string{0: `null`}), "decode input 0"},
		{"null record field", echoVec(map[int]string{7: `{"type":null,"items":[]}`}), "decode input 7"},
		{"missing record field", echoVec(map[int]string{7: `{"items":[]}`}), "decode input 7"},
		{"map not object", echoVec(map[int]string{6: `[]`}), "decode input 6"},
		{"short", vec(`"a"`), "want 8 values"},
		{"not object", `5`, "input"},
	}
	var vs []string
	for _, c := range cases {
		vs = append(vs, c.v)
	}
	stdout, stderr, code := run(request(vs...))
	if code != 0 {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	rs := results(t, stdout)
	if len(rs) != len(cases) {
		t.Fatalf("got %d results", len(rs))
	}
	for i, c := range cases {
		if !strings.Contains(rs[i].Error, c.want) || len(rs[i].Output) != 0 {
			t.Errorf("%s: result %+v, want error containing %q", c.name, rs[i], c.want)
		}
	}
}

func outcomesContract() contract.Contract {
	return contract.Contract{Verb: "Probe", Object: "Value.Set",
		Inputs:   []contract.Param{{Name: "x", Type: "float64"}},
		Outputs:  []string{"float64"},
		Failures: []string{"bad_thing"}}
}

const outcomesBody = `pub fn run(x: f64) -> Result<f64, BurrowError> {
    println!("hello out");
    eprintln!("hello stderr");
    if x == 1.0 {
        return Err(fail(FAIL_BAD_THING));
    }
    if x == 2.0 {
        return Err(BurrowError::Other(String::from("custom")));
    }
    if x == 3.0 {
        panic!("boom");
    }
    if x == 4.0 {
        let v: Vec<i32> = Vec::new();
        return Ok(v[x as usize] as f64);
    }
    if x == 5.0 {
        return Ok(f64::NAN);
    }
    if x == 6.0 {
        return Ok(f64::INFINITY);
    }
    if x == 7.0 {
        panic!("{}", format!("owned {}", 7));
    }
    if x == 8.0 {
        std::panic::panic_any(42u8);
    }
    Ok(x * 10.0)
}
`

func TestRustHarnessOutcomes(t *testing.T) {
	run := build(t, outcomesContract(), outcomesBody)
	var vs []string
	for _, x := range []string{"1", "2", "3", "4", "5", "6", "7", "8", "0.5", "-0"} {
		vs = append(vs, vec(x))
	}
	stdout, stderr, code := run(request(vs...))
	if code != 0 {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	if !strings.Contains(stderr, "hello out") || !strings.Contains(stderr, "hello stderr") {
		t.Errorf("body prints must go to stderr, got %q", stderr)
	}
	if strings.Contains(stdout, "hello") {
		t.Errorf("body print reached the results document: %s", stdout)
	}
	rs := results(t, stdout)
	if len(rs) != 10 {
		t.Fatalf("got %d results", len(rs))
	}
	if rs[0].Failure != "bad_thing" || rs[0].Error != "" {
		t.Errorf("failure: %+v", rs[0])
	}
	if rs[1].Error != "custom" {
		t.Errorf("other: %+v", rs[1])
	}
	if rs[2].Error != "panic: boom" {
		t.Errorf("panic: %+v", rs[2])
	}
	if !strings.HasPrefix(rs[3].Error, "panic: index out of bounds") {
		t.Errorf("index panic: %+v", rs[3])
	}
	for _, i := range []int{4, 5} {
		if !strings.Contains(rs[i].Error, "NaN or infinite") {
			t.Errorf("result %d: %+v", i, rs[i])
		}
	}
	if rs[6].Error != "panic: owned 7" {
		t.Errorf("string panic: %+v", rs[6])
	}
	if !strings.HasPrefix(rs[7].Error, "panic:") {
		t.Errorf("non-string panic: %+v", rs[7])
	}
	if !reflect.DeepEqual(rawOut(rs[8]), []string{"5.0"}) || !reflect.DeepEqual(rawOut(rs[9]), []string{"-0.0"}) {
		t.Errorf("outputs: %v %v", rawOut(rs[8]), rawOut(rs[9]))
	}
	// The harness requests: a missing or empty nonce, bad JSON and a missing
	// vectors list end the run with exit 2 and no document on stdout.
	for _, bad := range []string{`{"vectors":[]}`, `{"nonce":"","vectors":[]}`, `{"nonce":5,"vectors":[]}`, `not json`, ``, `{"nonce":"x"}`, `{"nonce":"x","vectors":[]} trailing`} {
		so, _, code := run(bad)
		if code != 2 || so != "" {
			t.Errorf("request %q: exit %d stdout %q, want exit 2 and no stdout", bad, code, so)
		}
	}
	so, _, code := run(request())
	if code != 0 || len(results(t, so)) != 0 {
		t.Errorf("empty vector list: exit %d %q", code, so)
	}
}

func TestRustHarnessMultiAndZeroOutputs(t *testing.T) {
	c := contract.Contract{Verb: "Split", Object: "String.Pair", Inputs: []contract.Param{{Name: "text", Type: "string"}}, Outputs: []string{"string", "int64"}}
	run := build(t, c, "pub fn run(text: String) -> Result<(String, i64), BurrowError> { let n = text.len() as i64; Ok((text, n)) }\n")
	so, _, code := run(request(vec(`"héllo"`)))
	if code != 0 {
		t.Fatalf("exit %d", code)
	}
	if got := rawOut(results(t, so)[0]); !reflect.DeepEqual(got, []string{`"héllo"`, `6`}) {
		t.Errorf("got %v", got)
	}
	c = contract.Contract{Verb: "Ping", Object: "Thing.Set", Inputs: []contract.Param{{Name: "n", Type: "int64"}}}
	run = build(t, c, "pub fn run(n: i64) -> Result<(), BurrowError> { let _ = n; Ok(()) }\n")
	so, _, code = run(request(vec(`1`)))
	if rs := results(t, so); code != 0 || len(rs) != 1 || rs[0].Error != "" || len(rs[0].Output) != 0 {
		t.Errorf("zero outputs: %d %+v", code, rs)
	}
	c = contract.Contract{Verb: "Now", Object: "Clock.Value", Outputs: []string{"int64"}}
	run = build(t, c, "pub fn run() -> Result<i64, BurrowError> { Ok(7) }\n")
	so, _, _ = run(request(vec()))
	if got := rawOut(results(t, so)[0]); !reflect.DeepEqual(got, []string{`7`}) {
		t.Errorf("zero inputs: %v", got)
	}
}

func TestRustHarnessCompileErrors(t *testing.T) {
	rustcBin(t)
	// A body with the wrong run signature must not compile.
	p, err := Lang{}.Generate(trimContract(t), []byte("pub fn run(text: i64) -> Result<String, BurrowError> { Ok(String::new()) }\n"))
	if err != nil {
		t.Fatal(err)
	}
	if code, _ := compile(t, writeFiles(t, p)); code == 0 {
		t.Fatal("wrong signature compiled")
	}
}

// TestRustHostileWitness skips the Go lint (the generated project is edited
// after Generate) to show that the capabilities the lint refuses are real, and
// that the harness limits what they can do. The lint refuses each body too.
func TestRustHostileWitness(t *testing.T) {
	rustcBin(t)
	c := contract.Contract{Verb: "Ping", Object: "Thing.Set"}
	clean := "pub fn run() -> Result<(), BurrowError> { Ok(()) }\n"
	p, err := Lang{}.Generate(c, []byte(clean))
	if err != nil {
		t.Fatal(err)
	}
	// 1. unsafe code is refused by the crate attribute even when the lint is skipped.
	unsafeBody := "pub fn run() -> Result<(), BurrowError> { let x = 1u8; let y = unsafe { *(&x as *const u8) }; let _ = y; Ok(()) }\n"
	if err := (Lang{}).Lint([]byte(unsafeBody)); err == nil {
		t.Error("lint accepted unsafe")
	}
	p.Files["body.rs"] = []byte(unsafeBody)
	if code, out := compile(t, writeFiles(t, p)); code == 0 || !strings.Contains(out, "unsafe") {
		t.Errorf("unsafe body compiled or wrong error (exit %d):\n%s", code, out)
	}
	// 2. The saved stdout is reachable through a /dev/fd path with safe std
	// code: the witness that the lint on fs and /dev/ is needed. The write
	// cannot carry the nonce, so it only spoils the run (a second document).
	forge := "pub fn run() -> Result<(), BurrowError> {\n" +
		"    use std::io::Write;\n" +
		"    let mut f = std::fs::OpenOptions::new().write(true).open(\"/dev/fd/3\").expect(\"open fd 3\");\n" +
		"    f.write_all(b\"{\\\"nonce\\\":\\\"guess\\\",\\\"results\\\":[]}\\n\").expect(\"write\");\n" +
		"    Ok(())\n}\n"
	if err := (Lang{}).Lint([]byte(forge)); err == nil {
		t.Error("lint accepted the fd 3 body")
	}
	p.Files["body.rs"] = []byte(forge)
	dir := writeFiles(t, p)
	if code, out := compile(t, dir); code != 0 {
		t.Fatalf("witness body did not compile:\n%s", out)
	}
	so, _, _ := runner(t, dir)(request(vec()))
	if _, err := plugin.ParseResults([]byte(so), nonce); err == nil {
		t.Fatalf("witness failed: the forged write did not reach the real stdout, so the lint rule is untested here: %s", so)
	}
	if strings.Contains(so, nonce) && !strings.Contains(so, "guess") {
		t.Error("unexpected stdout")
	}
}

// TestRustInternalsNotNameable: the harness internals live in a private
// module, so a lint-clean body cannot name the parser or the JSON value type,
// implement Drop for them (which would run with the request, nonce included,
// as they are dropped), or call the helper functions. The compiler refuses
// each of these bodies, and the lint accepts all of them (the protection is the
// module boundary, not the lint).
func TestRustInternalsNotNameable(t *testing.T) {
	rustcBin(t)
	c := contract.Contract{Verb: "Ping", Object: "Thing.Set"}
	tail := "pub fn run() -> Result<(), BurrowError> { Ok(()) }\n"
	bodies := map[string]string{
		"drop parser":   "impl<'a> Drop for BurrowParser<'a> { fn drop(&mut self) { eprintln!(\"{:?}\", self.b); } }\n" + tail,
		"drop J":        "impl Drop for J { fn drop(&mut self) { if let J::Str(s) = self { eprintln!(\"{}\", s); } } }\n" + tail,
		"parse request": "fn f() { let _ = burrow_parse(b\"{}\"); }\n" + tail,
		"null static":   "fn f() -> &'static J { &BURROW_NULL }\n" + tail,
		"field helper":  "fn f(o: &[(String, i32)]) { let _ = burrow_field(o, \"nonce\"); }\n" + tail,
		"path to J":     "fn f(_: burrow_internal::J) {}\n" + tail,
		"path to start": "fn f() { burrow_internal::burrow_vector; }\n" + tail,
	}
	for name, body := range bodies {
		t.Run(name, func(t *testing.T) {
			if err := (Lang{}).Lint([]byte(body)); err != nil {
				t.Fatalf("lint refused the body, so the module boundary is untested: %v", err)
			}
			p, err := Lang{}.Generate(c, []byte(body))
			if err != nil {
				t.Fatal(err)
			}
			if code, out := compile(t, writeFiles(t, p)); code == 0 {
				t.Fatalf("body compiled; it can reach the harness internals:\n%s", out)
			}
		})
	}
	// What a body can still name is its own contract surface: BurrowError, fail
	// and the FAIL_ constants. Control: a body using only those compiles.
	p, err := Lang{}.Generate(c, []byte("pub fn run() -> Result<(), BurrowError> { let _ = fail(\"x\"); Ok(()) }\n"))
	if err != nil {
		t.Fatal(err)
	}
	if code, out := compile(t, writeFiles(t, p)); code != 0 {
		t.Fatalf("control body failed:\n%s", out)
	}
}

// TestRustHostileAliasAndMacro: lint-skipped witnesses for the two bypasses
// of the token lint. A use-group alias (use std::{fs as f}) reaches the saved
// stdout, and a macro pastes a module name (std::$m) that the token scan never
// sees. Both capabilities are real; the lint refuses both bodies.
func TestRustHostileAliasAndMacro(t *testing.T) {
	rustcBin(t)
	c := contract.Contract{Verb: "Ping", Object: "Thing.Set"}
	p, err := Lang{}.Generate(c, []byte("pub fn run() -> Result<(), BurrowError> { Ok(()) }\n"))
	if err != nil {
		t.Fatal(err)
	}
	alias := "use std::{fs as f};\n" +
		"pub fn run() -> Result<(), BurrowError> {\n" +
		"    use std::io::Write;\n" +
		"    let mut h = f::OpenOptions::new().write(true).open(format!(\"/dev/{}/3\", \"fd\")).expect(\"open\");\n" +
		"    h.write_all(b\"{\\\"nonce\\\":\\\"guess\\\",\\\"results\\\":[]}\\n\").expect(\"write\");\n" +
		"    Ok(())\n}\n"
	macro := "macro_rules! paste { ($m:ident) => { std::$m::exit(3) }; }\n" +
		"pub fn run() -> Result<(), BurrowError> { paste!(process) }\n"
	for name, body := range map[string]string{"alias": alias, "macro": macro} {
		t.Run(name, func(t *testing.T) {
			if err := (Lang{}).Lint([]byte(body)); err == nil {
				t.Fatal("lint accepted the body")
			}
			p.Files["body.rs"] = []byte(body)
			dir := writeFiles(t, p)
			if code, out := compile(t, dir); code != 0 {
				t.Fatalf("witness body did not compile:\n%s", out)
			}
			so, _, code := runner(t, dir)(request(vec()))
			switch name {
			case "alias":
				if _, err := plugin.ParseResults([]byte(so), nonce); err == nil {
					t.Fatalf("witness failed: no second document reached stdout: %s", so)
				}
			case "macro":
				if code != 3 || so != "" {
					t.Fatalf("witness failed: exit %d stdout %q, want exit 3 and no document", code, so)
				}
			}
		})
	}
}

// The empty record: {} in and out, in collections and next to other records; null, arrays and scalars refused. The
// encoder writes "{" and "}" for a record with no fields (it once wrote only the closing brace).
func TestRustHarnessEmptyRecord(t *testing.T) {
	c := contract.Contract{
		Verb: "Log", Object: "Log.Line",
		Inputs:  []contract.Param{{Name: "text", Type: "string"}, {Name: "meta", Type: "record{}"}, {Name: "maybe", Type: "optional<record{}>"}},
		Outputs: []string{"record{}", "list<record{}>", "optional<record{}>", "map<string,record{}>", "record{a:record{},b:int64}"},
	}
	p, err := Lang{}.Generate(c, []byte("pub fn run(text: String, meta: Rec1, maybe: Option<Rec1>) -> Result<(Rec1, Vec<Rec1>, Option<Rec1>, std::collections::BTreeMap<String, Rec1>, Rec2), BurrowError> { Ok((meta, vec![Rec1 {}, Rec1 {}], maybe, std::collections::BTreeMap::from([(\"k\".to_string(), Rec1 {})]), Rec2 { a: Rec1 {}, b: 3 })) }\n"))
	if err != nil {
		t.Fatal(err)
	}
	dir := writeFiles(t, p)
	if code, out := compile(t, dir); code != 0 {
		t.Fatalf("rustc exit %d:\n%s", code, out)
	}
	stdout, stderr, code := runner(t, dir)(request(
		vec(`"a"`, `{}`, `null`),
		vec(`"a"`, `{ }`, `{}`),
		vec(`"a"`, `null`, `null`),
		vec(`"a"`, `[]`, `null`),
		vec(`"a"`, `"x"`, `null`),
		vec(`"a"`, `0`, `null`),
	))
	if code != 0 {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	rs := results(t, stdout)
	if len(rs) != 6 {
		t.Fatalf("%d results", len(rs))
	}
	const want = `[{} [{},{}] null {"k":{}} {"a":{},"b":3}]`
	if got := rawOut(rs[0]); strings.Join(got, " ") != strings.Trim(want, "[]") {
		t.Errorf("first output %q, want %q", got, want)
	}
	if got := rawOut(rs[1]); got[2] != "{}" {
		t.Errorf("optional record{} with {}: %q", got)
	}
	for i := 2; i < 6; i++ {
		if rs[i].Error == "" || len(rs[i].Output) != 0 {
			t.Errorf("result %d: %+v, want an error", i, rs[i])
		}
	}
}

func TestRustTypeEmptyRecord(t *testing.T) {
	ts := NewTypes()
	ty, err := contract.ParseType("record{}")
	if err != nil {
		t.Fatal(err)
	}
	name, err := ts.RustType(ty)
	if err != nil || name != "Rec1" {
		t.Fatalf("RustType = %q, %v", name, err)
	}
	enc, err := ts.rustEncodeExpr(ty)
	if err != nil || !strings.Contains(enc, `o.push_str("{")`) {
		t.Errorf("encoder for the empty record must open the object: %s (%v)", enc, err)
	}
}
