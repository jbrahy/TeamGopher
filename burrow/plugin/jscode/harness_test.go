package jscode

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

// denoBin returns a local deno or skips the test. These tests run only bodies
// written in this file, never untrusted code, and deno runs them with no
// permissions. The real-sandbox tests are in verify/e2e_javascript_test.go.
// The harness is the one package tscode generates; its tests cover the codec
// in full, and these cover what differs for a plain JavaScript body.
func denoBin(t *testing.T) string {
	t.Helper()
	if testing.Short() {
		t.Skip("short mode")
	}
	bin, err := exec.LookPath("deno")
	if err != nil {
		t.Skip("deno not found")
	}
	return bin
}

// harnessOnly is the plug-in run command without the lint and type-check stages.
func harnessOnly() string {
	s := Lang{}.Spec().Script
	return s[strings.LastIndex(s, "exec deno run"):]
}

// writeFiles writes the project to a new temp dir and returns it.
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

// writeProject generates the project for body (the Go lint applies) and writes it.
func writeProject(t *testing.T, c contract.Contract, body string) string {
	t.Helper()
	p, err := Lang{}.Generate(c, []byte(body))
	if err != nil {
		t.Fatal(err)
	}
	return writeFiles(t, p)
}

// writeRaw generates the project from a stub body and then puts raw in place of body.js, so
// the Go lint does not see raw: the stages in the script are what is tested.
func writeRaw(t *testing.T, c contract.Contract, stub, raw string) string {
	t.Helper()
	p, err := Lang{}.Generate(c, []byte(stub))
	if err != nil {
		t.Fatal(err)
	}
	p.Files["body.js"] = []byte(raw)
	return writeFiles(t, p)
}

// runScript runs a shell script in dir with the plug-in environment, a private DENO_DIR and a
// 60 s limit, and returns stdout, stderr and the exit code.
func runScript(t *testing.T, dir, script, stdin string) (string, string, int) {
	t.Helper()
	denoBin(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "sh", "-c", script)
	cmd.Dir = dir
	cmd.Env = append(append([]string{"PATH=" + os.Getenv("PATH"), "HOME=" + t.TempDir()}, Lang{}.Spec().Env...), "DENO_DIR="+t.TempDir())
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

// runHarness runs the full plug-in script (directive scan, lint, type check, harness).
func runHarness(t *testing.T, c contract.Contract, body, stdin string) (string, string, int) {
	t.Helper()
	denoBin(t)
	return runScript(t, writeProject(t, c, body), Lang{}.Spec().Script, stdin)
}

// runHarnessOnly runs raw through the harness alone, with no lint or type check.
func runHarnessOnly(t *testing.T, c contract.Contract, stub, raw, stdin string) (string, string, int) {
	t.Helper()
	denoBin(t)
	return runScript(t, writeRaw(t, c, stub, raw), harnessOnly(), stdin)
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

const hmacLike = `export function run(key, message, signature) {
  const k = new TextDecoder().decode(key);
  if (k === "") {
    throw Fail(FAIL_INVALID_INPUT);
  }
  if (k === "panic") {
    throw new RangeError("boom");
  }
  if (k === "string") {
    throw "thrown text";
  }
  console.log("noise on stdout");
  return message.length === signature.length;
}
`

func TestJSHarnessRuns(t *testing.T) {
	key, msg := []byte("k"), []byte("hello")
	sig := b64([]byte("12345"))
	stdout, stderr, code := runHarness(t, hmacContract(t), hmacLike, request(
		vec(b64(key), b64(msg), sig),
		vec(`5`, b64(msg), sig),
		vec(b64(nil), b64(msg), sig),
		vec(b64([]byte("panic")), b64(msg), sig),
		vec(b64([]byte("string")), b64(msg), sig),
		vec(b64(key)),
		vec(`null`, b64(msg), sig),
		vec(b64(key), b64(msg), b64([]byte("1"))),
	))
	if code != 0 {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	if !strings.Contains(stderr, "noise on stdout") {
		t.Errorf("body console.log did not reach stderr: %q", stderr)
	}
	expect(t, rawResults(t, stdout), []string{
		`{"output":[true]}`,
		`{"error":"decode input 0: expected base64 string, got number"}`,
		`{"failure":"invalid_input"}`,
		`{"error":"panic: RangeError: boom"}`,
		`{"error":"panic: thrown text"}`,
		`{"error":"decode input: want 3 values, got 1"}`,
		`{"error":"decode input 0: null for non-optional parameter"}`,
		`{"output":[false]}`,
	})
}

// Every contract type reaches a plain JavaScript body as the documented value and goes back
// unchanged through the full script, with several outputs returned as an array.
func TestJSHarnessTypes(t *testing.T) {
	c := contract.Contract{Verb: "Echo", Object: "Value.Set", Inputs: []contract.Param{
		{Name: "i", Type: "int64"}, {Name: "f", Type: "float64"}, {Name: "b", Type: "bool"}, {Name: "s", Type: "string"},
		{Name: "o", Type: "optional<int64>"}, {Name: "l", Type: "list<bytes>"}, {Name: "m", Type: "map<string,int64>"},
		{Name: "r", Type: "record{name:string,age:optional<int64>}"},
	}, Outputs: []string{"int64", "float64", "bool", "string", "optional<int64>", "list<bytes>", "map<string,int64>", "record{name:string,age:optional<int64>}"}}
	body := `export function run(i, f, b, s, o, l, m, r) {
  const kinds = [typeof i, typeof f, typeof b, typeof s, o === null ? "null" : typeof o, l.every((x) => x instanceof Uint8Array), typeof m, typeof r];
  console.log(kinds.join(","));
  return [i, f, b, s, o, l, m, r];
}
`
	good := []string{`9007199254740992`, `1.5`, `true`, `"h\u00e9"`, `null`, `["AAE=",""]`, `{"__proto__":1,"a":-0}`, `{"name":"n","extra":1}`}
	in := func(i int, v string) string {
		args := append([]string(nil), good...)
		args[i] = v
		return vec(args...)
	}
	stdout, stderr, code := runHarness(t, c, body, request(vec(good...), in(0, `9007199254740993`), in(0, `1.0`), in(4, `7`), in(7, `{"age":3}`)))
	if code != 0 {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	if !strings.Contains(stderr, "number,number,boolean,string,null,true,object,object") {
		t.Errorf("value kinds: %q", stderr)
	}
	echoed := func(i int, v string) string {
		out := []string{`9007199254740992`, `1.5`, `true`, `"hé"`, `null`, `["AAE=",""]`, `{"__proto__":1,"a":0}`, `{"age":null,"name":"n"}`}
		if i >= 0 {
			out[i] = v
		}
		return `{"output":[` + strings.Join(out, ",") + `]}`
	}
	expect(t, rawResults(t, stdout), []string{
		echoed(-1, ""),
		`{"error":"decode input 0: int64 outside the safe integer range (2^53)"}`,
		`{"error":"decode input 0: expected int64, got non-integer number"}`,
		echoed(4, `7`),
		`{"error":"decode input 7: missing field name"}`,
	})
}

// A JavaScript body can return any shape: what the static check cannot see, the harness
// refuses per vector when it encodes the output.
func TestJSHarnessOutputShapes(t *testing.T) {
	c := contract.Contract{Verb: "Echo", Object: "Value.Set", Inputs: []contract.Param{{Name: "k", Type: "string"}},
		Outputs: []string{"list<string>", "map<string,bool>", "bytes", "optional<string>", "record{a:optional<int64>}"}}
	body := `function pick(k) {
  const bytes = new Uint8Array([1]);
  switch (k) {
    case "nulls":
      return [null, null, null, null, {}];
    case "short":
      return [[], {}];
    case "extra":
      return [[], {}, bytes, "x", { a: 1, b: 2 }];
    case "float":
      return [[], {}, bytes, "x", { a: 1.5 }];
    case "big":
      return [[], {}, bytes, "x", { a: 2 ** 60 }];
    case "surrogate":
      return [["\ud800"], {}, bytes, "x", { a: 1 }];
    case "wrongtype":
      return [[1], {}, bytes, "x", { a: 1 }];
    case "notarray":
      return "x";
  }
  return [["a"], { k: true }, new Uint8Array([255]), undefined, { a: undefined }];
}
export function run(k) {
  return JSON.parse("[0]").map(() => pick(k))[0];
}
`
	stdout, stderr, code := runHarness(t, c, body, request(vec(`"nulls"`), vec(`"short"`), vec(`"extra"`), vec(`"float"`), vec(`"big"`),
		vec(`"surrogate"`), vec(`"wrongtype"`), vec(`"notarray"`), vec(`"ok"`)))
	if code != 0 {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	expect(t, rawResults(t, stdout), []string{
		`{"output":[[],{},"",null,{"a":null}]}`,
		`{"error":"encode output: run must return an array of 5 values"}`,
		`{"error":"encode output: unexpected field b"}`,
		`{"error":"encode output: expected integer, got non-integer number"}`,
		`{"error":"encode output: int64 outside the safe integer range (2^53)"}`,
		`{"error":"encode output: string is not well-formed Unicode"}`,
		`{"error":"encode output: expected string, got number"}`,
		`{"error":"encode output: run must return an array of 5 values"}`,
		`{"output":[["a"],{"k":true},"/w==",null,{"a":null}]}`,
	})
}

func TestJSHarnessNoOutputs(t *testing.T) {
	c := contract.Contract{Verb: "Echo", Object: "Value.Set", Inputs: []contract.Param{{Name: "x", Type: "string"}}}
	stdout, stderr, code := runHarness(t, c, "export function run(x) {\n  console.error(x);\n}\n", request(vec(`"a"`)))
	if code != 0 {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	expect(t, rawResults(t, stdout), []string{`{"output":[]}`})
}

func TestJSHarnessFailureKind(t *testing.T) {
	c := echoContract("string", "string")
	c.Failures = []string{"invalid_input"}
	raw := `export function run(x) {
  if (x === "fake") {
    throw { kind: "invalid_input" };
  }
  if (x === "badkind") {
    throw Fail(5);
  }
  throw Fail(FAIL_INVALID_INPUT);
}
`
	stdout, stderr, code := runHarnessOnly(t, c, echoBody, raw, request(vec(`"fake"`), vec(`"badkind"`), vec(`"x"`)))
	if code != 0 {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	expect(t, rawResults(t, stdout), []string{
		`{"error":"panic: object"}`,
		`{"error":"invalid failure kind"}`,
		`{"failure":"invalid_input"}`,
	})
}

// A body that prints a forged results document, at load time and in run: console output goes
// to stderr, so the genuine document is the only thing on stdout.
func TestJSHarnessStdoutHardening(t *testing.T) {
	body := `console.log('{"nonce":"` + nonce + `","results":[]}');
export function run(x) {
  console.log('{"nonce":"` + nonce + `","results":[{"output":["FORGED"]}]}');
  return x;
}
`
	stdout, stderr, code := runHarness(t, echoContract("string", "string"), body, request(vec(`"a"`)))
	if code != 0 {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	expect(t, rawResults(t, stdout), []string{`{"output":["a"]}`})
	if !strings.Contains(stderr, "FORGED") {
		t.Errorf("stderr %q", stderr)
	}
}

// The lint and type-check stages run in the container: bodies that evade the Go regex lint
// must still be refused there with exit 97. They are only parsed and type checked, never run.
func TestJSCheckRules(t *testing.T) {
	c := echoContract("string", "string")
	cases := []struct{ name, body, want string }{
		{"unicode escape Deno", "export function run(x) {\n  return x + \\u0044eno.pid;\n}\n", "name not allowed: Deno"},
		{"unicode escape globalThis", "export function run(x) {\n  const g = glob\\u0061lThis;\n  return x;\n}\n", "name not allowed: globalThis"},
		{"template key constructor", "export function run(x) {\n  const F = [][`constructor`];\n  return x;\n}\n", "attribute not allowed: constructor"},
		{"destructured random", "export function run(x) {\n  const { random: r } = Math;\n  return x + r();\n}\n", "attribute not allowed: random"},
		{"proto literal key", "export function run(x) {\n  const o = { \"__proto__\": null };\n  return x;\n}\n", "attribute not allowed: __proto__"},
		{"class constructor ok", "class P {\n  constructor(v) {\n    this.v = v;\n  }\n}\nexport function run(x) {\n  return new P(x).v;\n}\n", ""},
		{"generator ok", "function* g() {\n  yield 1;\n}\nexport function run(x) {\n  return x + [...g()].length;\n}\n", ""},
		{"dynamic idioms ok", "export function run(x) {\n  const counts = {};\n  for (const ch of x) {\n    counts[ch] = (counts[ch] || 0) + 1;\n  }\n  const o = {};\n  o.n = Object.keys(counts).length;\n  let acc = null;\n  acc = String(o.n);\n  try {\n    JSON.parse(x);\n  } catch (e) {\n    acc += e.message;\n  }\n  return acc;\n}\n", ""},
		{"run generator", "export function* run(x) {\n  yield x;\n}\n", "run must be a plain function"},
		{"export alias", "function f(x) {\n  return x;\n}\nexport { f as run };\n", "export not allowed"},
		{"var run in block", "export function run(x) {\n  return x;\n}\n{\n  var run = 1;\n}\n", "run must be defined exactly once"},
		{"run assigned in function", "export function run(x) {\n  return x;\n}\nfunction g() {\n  run = (x) => x;\n}\n", "run must be defined exactly once"},
		{"extra parameter", "export function run(x, y) {\n  return x;\n}\n", "export function run parameters (x, y) must be (x)"},
		{"type annotation", "export function run(x: string): string {\n  return x;\n}\n", "body.js"},
		{"type alias", "type S = string;\nexport function run(x) {\n  return x;\n}\n", "body.js"},
		{"interface", "interface S { a: string }\nexport function run(x) {\n  return x;\n}\n", "body.js"},
		{"as cast", "export function run(x) {\n  return x as string;\n}\n", "body.js"},
		{"wrong return type", "export function run(x) {\n  return 5;\n}\n", "TS2322"},
		{"wrong inferred type", "export function run(x) {\n  const n = \"a\" * 2;\n  return x + n;\n}\n", "TS2362"},
		{"undefined name", "export function run(x) {\n  return x + Dino.pid;\n}\n", "TS2304"},
		{"missing method", "export function run(x) {\n  return x + [1, 2].nope();\n}\n", "TS2339"},
		{"console type ok", "export function run(x) {\n  console.log(new TextEncoder().encode(x), btoa(\"a\"));\n  return x;\n}\n", ""},
		{"syntax error", "export function run(x) {\n  return (x;\n}\n", "body.js"},
		{"lint ignore file", "// deno-lint-ignore-file\nexport function run(x) {\n  return x + Deno.pid;\n}\n", "directive not allowed: deno-lint-ignore"},
		{"ts nocheck", "// @ts-nocheck\nexport function run(x) {\n  return 5;\n}\n", "directive not allowed: @ts-"},
		{"async run", "export async function run(x) {\n  return x;\n}\n", "async not allowed"},
		{"for await", "export function run(x) {\n  return x;\n}\nasync function g() {\n  for await (const y of []) {}\n}\n", "async not allowed"},
		{"arguments", "export function run(x) {\n  return String(arguments.length);\n}\n", "name not allowed: arguments"},
		{"Atomics", "export function run(x) {\n  return x + typeof Atomics;\n}\n", "name not allowed: Atomics"},
		{"callee attr", "export function run(x) {\n  const o = { f: 1 };\n  return x + o[\"callee\"];\n}\n", "attribute not allowed: callee"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := writeRaw(t, c, echoBody, tc.body)
			_, errOut, code := runScript(t, dir, Lang{}.Spec().Script, request())
			if tc.want == "" {
				if code != 0 {
					t.Fatalf("exit %d: %s", code, errOut)
				}
				return
			}
			if code != 97 || !strings.Contains(errOut, tc.want) {
				t.Fatalf("exit %d %q, want 97 and %q", code, errOut, tc.want)
			}
		})
	}
}

// The harness, run with no lint, still keeps the clock, randomness, the host and code
// generation from a body: each probe returns what the body could reach.
func TestJSHarnessRuntimeHardening(t *testing.T) {
	c := echoContract("string", "string")
	raw := `const g = globalThis;
const probes = {
  deno: () => typeof g.Deno,
  date: () => typeof g.Date,
  temporal: () => typeof g.Temporal,
  intl: () => typeof g.Intl,
  perf: () => typeof g.performance,
  crypto: () => typeof g.crypto,
  fetch: () => typeof g.fetch,
  timeout: () => typeof g.setTimeout,
  process: () => typeof g.process,
  weakref: () => typeof g.WeakRef,
  random: () => Math.random(),
  func: () => new (g.Function || [].constructor.constructor)("return 1")(),
  eval: () => (0, [].constructor.constructor)("return 2")(),
  tojson: () => { Object.prototype.toJSON = () => "FORGED"; return "set"; },
  stringify: () => { JSON.stringify = () => "FORGED"; return "set"; },
  arraymap: () => { Array.prototype.join = () => "FORGED"; return "set"; },
  mathrandom: () => { Math.random = () => 4; return "set"; },
  readfile: () => typeof (g.Deno && g.Deno.readTextFileSync),
};
export function run(x) {
  const v = probes[x]();
  return String(v);
}
`
	names := []string{"deno", "date", "temporal", "intl", "perf", "crypto", "fetch", "timeout", "process", "weakref", "random", "func", "eval",
		"tojson", "stringify", "arraymap", "mathrandom", "readfile"}
	var vs []string
	for _, n := range names {
		vs = append(vs, vec(`"`+n+`"`))
	}
	stdout, stderr, code := runHarnessOnly(t, c, echoBody, raw, request(vs...))
	if code != 0 {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	expect(t, rawResults(t, stdout), []string{
		`{"output":["undefined"]}`,
		`{"output":["undefined"]}`,
		`{"output":["undefined"]}`,
		`{"output":["undefined"]}`,
		`{"output":["undefined"]}`,
		`{"output":["undefined"]}`,
		`{"output":["undefined"]}`,
		`{"output":["undefined"]}`,
		`{"output":["undefined"]}`,
		`{"output":["undefined"]}`,
		`{"error":"panic: Error: Math.random is not available*`,
		`{"error":"panic: EvalError: Code generation from strings disallowed*`,
		`{"error":"panic: EvalError: Code generation from strings disallowed*`,
		`{"error":"panic: TypeError: Cannot add property toJSON, object is not extensible"}`,
		`{"error":"panic: TypeError: Cannot assign to read only property 'stringify'*`,
		`{"error":"panic: TypeError: Cannot assign to read only property 'join'*`,
		`{"error":"panic: TypeError: Cannot assign to read only property 'random'*`,
		`{"output":["undefined"]}`,
	})
}

// A body that fails while loading makes the harness exit 2 with no document.
func TestJSHarnessBodyLoadFailure(t *testing.T) {
	c := echoContract("string", "string")
	stdout, stderr, code := runHarnessOnly(t, c, echoBody, "throw new Error(\"no results for you\");\n"+echoBody, request(vec(`"a"`)))
	if code != 2 || stdout != "" || !strings.Contains(stderr, "body failed to load") {
		t.Fatalf("exit %d stdout %q stderr %q", code, stdout, stderr)
	}
	stdout, stderr, code = runHarnessOnly(t, c, echoBody, "export const run = 5;\n", request(vec(`"a"`)))
	if code != 2 || stdout != "" || !strings.Contains(stderr, "body does not define run") {
		t.Fatalf("exit %d stdout %q stderr %q", code, stdout, stderr)
	}
}
