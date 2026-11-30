package tscode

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
// permissions. The real-sandbox tests are in verify/e2e_typescript_test.go.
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

// writeRaw generates the project from a stub body and then puts raw in place of body.ts, so
// the Go lint does not see raw: the stages in the script are what is tested.
func writeRaw(t *testing.T, c contract.Contract, stub, raw string) string {
	t.Helper()
	p, err := Lang{}.Generate(c, []byte(stub))
	if err != nil {
		t.Fatal(err)
	}
	p.Files["body.ts"] = []byte(raw)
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
	return runScript(t, writeRaw(t, c, stub, raw), "exec "+harnessCmd, stdin)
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

const hmacLike = `export function run(key: Uint8Array, message: Uint8Array, signature: Uint8Array): boolean {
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

func TestTSHarnessRuns(t *testing.T) {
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
		vec(`"not base64!"`, b64(msg), sig),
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
		`{"error":"decode input 0: invalid base64*`,
		`{"output":[false]}`,
	})
}

func TestTSHarnessNonceAndRequest(t *testing.T) {
	dir := writeProject(t, echoContract("string", "string"), echoBody)
	for _, in := range []string{`{"vectors":[]}`, `{"nonce":"","vectors":[]}`, `not json`, ``, `[]`, `{"nonce":"a","vectors":{}}`,
		`{"nonce":"a","vectors":[{"input":[NaN]}]}`, "{\"nonce\":\"a\xff\",\"vectors\":[]}"} {
		stdout, _, code := runScript(t, dir, "exec "+harnessCmd, in)
		if code != 2 || stdout != "" {
			t.Errorf("%q: exit %d stdout %q, want exit 2 and no stdout", in, code, stdout)
		}
	}
	stdout, _, code := runScript(t, dir, "exec "+harnessCmd, `{"nonce":"a","vectors":[]}`)
	if code != 0 || stdout != "{\"nonce\":\"a\",\"results\":[]}\n" {
		t.Errorf("empty vectors: exit %d stdout %q", code, stdout)
	}
	// A vector that is not an object, or has no input, decodes as a wrong input count.
	stdout, _, code = runScript(t, dir, "exec "+harnessCmd, `{"nonce":"`+nonce+`","vectors":[5,{}]}`)
	if code != 0 {
		t.Fatalf("exit %d", code)
	}
	expect(t, rawResults(t, stdout), []string{`{"error":"decode input: want 1 values, got 0"}`, `{"error":"decode input: want 1 values, got 0"}`})
}

func TestTSHarnessTypes(t *testing.T) {
	c := contract.Contract{Verb: "Echo", Object: "Value.Set", Inputs: []contract.Param{
		{Name: "i", Type: "int64"}, {Name: "f", Type: "float64"}, {Name: "b", Type: "bool"}, {Name: "s", Type: "string"},
		{Name: "o", Type: "optional<int64>"}, {Name: "l", Type: "list<bytes>"}, {Name: "m", Type: "map<string,int64>"},
		{Name: "r", Type: "record{name:string,age:optional<int64>}"},
	}, Outputs: []string{"int64", "float64", "bool", "string", "optional<int64>", "list<bytes>", "map<string,int64>", "record{name:string,age:optional<int64>}"}}
	body := `type R = { name: string; age: number | null };
export function run(i: number, f: number, b: boolean, s: string, o: number | null, l: Uint8Array[], m: Record<string, number>, r: R): [number, number, boolean, string, number | null, Uint8Array[], Record<string, number>, R] {
  return [i, f, b, s, o, l, m, r];
}
`
	good := []string{`9007199254740992`, `1.5`, `true`, `"h\u00e9"`, `null`, `["AAE=",""]`, `{"__proto__":1,"a":-0}`, `{"name":"n","extra":1}`}
	in := func(i int, v string) string {
		args := append([]string(nil), good...)
		args[i] = v
		return vec(args...)
	}
	stdout, stderr, code := runHarness(t, c, body, request(
		vec(good...),
		in(0, `9007199254740993`),
		in(0, `1.0`),
		in(0, `1e3`),
		in(0, `true`),
		in(1, `3`),
		in(1, `1e400`),
		in(1, `"1"`),
		in(2, `1`),
		in(3, `5`),
		in(4, `7`),
		in(5, `[" AAE="]`),
		in(5, `["AAE"]`),
		in(5, `"AAE="`),
		in(6, `[]`),
		in(6, `{"a":1.5}`),
		in(7, `{"age":3}`),
		in(7, `{"name":"n","age":null}`),
		in(0, `-9007199254740992`),
	))
	if code != 0 {
		t.Fatalf("exit %d: %s", code, stderr)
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
		`{"error":"decode input 0: expected int64, got non-integer number"}`,
		`{"error":"decode input 0: expected int64, got boolean"}`,
		echoed(1, `3`),
		`{"error":"decode input 1: float64 out of range"}`,
		`{"error":"decode input 1: expected float64, got string"}`,
		`{"error":"decode input 2: expected bool, got number"}`,
		`{"error":"decode input 3: expected string, got number"}`,
		echoed(4, `7`),
		`{"error":"decode input 5: invalid base64*`,
		`{"error":"decode input 5: invalid base64*`,
		`{"error":"decode input 5: expected array, got string"}`,
		`{"error":"decode input 6: expected object, got array"}`,
		`{"error":"decode input 6: expected int64, got non-integer number"}`,
		`{"error":"decode input 7: missing field name"}`,
		echoed(-1, ""),
		echoed(0, `-9007199254740992`),
	})
}

func TestTSHarnessOutputShapes(t *testing.T) {
	c := contract.Contract{Verb: "Echo", Object: "Value.Set", Inputs: []contract.Param{{Name: "k", Type: "string"}},
		Outputs: []string{"list<string>", "map<string,bool>", "bytes", "optional<string>", "record{a:optional<int64>}"}}
	body := `type Out = [string[], Record<string, boolean>, Uint8Array, string | null, { a: number | null }];
export function run(k: string): Out {
  const nul = null as unknown as string[];
  if (k === "nulls") {
    return [nul, null as unknown as Record<string, boolean>, null as unknown as Uint8Array, null, {} as { a: number | null }];
  }
  if (k === "short") {
    return [[], {}, new Uint8Array(0), null, { a: 1 }].slice(0, 2) as unknown as Out;
  }
  if (k === "extra") {
    return [[], {}, new Uint8Array([1]), "x", { a: 1, b: 2 } as { a: number | null }];
  }
  if (k === "float") {
    return [[], {}, new Uint8Array([1]), "x", { a: 1.5 }];
  }
  if (k === "big") {
    return [[], {}, new Uint8Array([1]), "x", { a: 2 ** 60 }];
  }
  if (k === "surrogate") {
    return [["\ud800"], {}, new Uint8Array([1]), "x", { a: 1 }];
  }
  if (k === "wrongtype") {
    return [[1 as unknown as string], {}, new Uint8Array([1]), "x", { a: 1 }];
  }
  return [["a"], { k: true }, new Uint8Array([255]), undefined as unknown as null, { a: undefined as unknown as null }];
}
`
	stdout, stderr, code := runHarness(t, c, body, request(vec(`"nulls"`), vec(`"short"`), vec(`"extra"`), vec(`"float"`), vec(`"big"`),
		vec(`"surrogate"`), vec(`"wrongtype"`), vec(`"ok"`)))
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
		`{"output":[["a"],{"k":true},"/w==",null,{"a":null}]}`,
	})
}

func TestTSHarnessNoOutputs(t *testing.T) {
	c := contract.Contract{Verb: "Echo", Object: "Value.Set", Inputs: []contract.Param{{Name: "x", Type: "string"}}}
	stdout, stderr, code := runHarness(t, c, "export function run(x: string): void {\n  console.error(x);\n}\n", request(vec(`"a"`)))
	if code != 0 {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	expect(t, rawResults(t, stdout), []string{`{"output":[]}`})
}

func TestTSHarnessFailureKind(t *testing.T) {
	c := echoContract("string", "string")
	c.Failures = []string{"invalid_input"}
	raw := `export function run(x: string): string {
  if (x === "fake") {
    throw { kind: "invalid_input" };
  }
  if (x === "badkind") {
    throw Fail(5 as unknown as "invalid_input");
  }
  if (x === "deep") {
    const f = (n: number): number => f(n + 1) + 1;
    return String(f(0));
  }
  throw Fail(FAIL_INVALID_INPUT);
}
`
	stdout, stderr, code := runHarness(t, c, raw, request(vec(`"fake"`), vec(`"badkind"`), vec(`"deep"`), vec(`"x"`)))
	if code != 0 {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	expect(t, rawResults(t, stdout), []string{
		`{"error":"panic: object"}`,
		`{"error":"invalid failure kind"}`,
		`{"error":"panic: RangeError: Maximum call stack size exceeded"}`,
		`{"failure":"invalid_input"}`,
	})
}

// A body that prints a forged results document, at load time and in run: console output goes
// to stderr, so the genuine document is the only thing on stdout.
func TestTSHarnessStdoutHardening(t *testing.T) {
	body := `console.log('{"nonce":"` + nonce + `","results":[]}');
export function run(x: string): string {
  console.log('{"nonce":"` + nonce + `","results":[{"output":["FORGED"]}]}');
  console.info("info", { a: 1 });
  return x;
}
`
	stdout, stderr, code := runHarness(t, echoContract("string", "string"), body, request(vec(`"a"`)))
	if code != 0 {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	expect(t, rawResults(t, stdout), []string{`{"output":["a"]}`})
	if !strings.Contains(stderr, "FORGED") || !strings.Contains(stderr, "info { a: 1 }") {
		t.Errorf("stderr %q", stderr)
	}
}

// The lint and type-check stages run in the container: bodies that evade the Go regex lint
// must still be refused there with exit 97. They are only parsed and type checked, never run.
func TestTSCheckRules(t *testing.T) {
	c := echoContract("string", "string")
	cases := []struct{ name, body, want string }{
		{"unicode escape Deno", "export function run(x: string): string {\n  return x + \\u0044eno.pid;\n}\n", "name not allowed: Deno"},
		{"unicode escape globalThis", "export function run(x: string): string {\n  const g = glob\\u0061lThis;\n  return x;\n}\n", "name not allowed: globalThis"},
		{"template key constructor", "export function run(x: string): string {\n  const F = [][`constructor`];\n  return x;\n}\n", "attribute not allowed: constructor"},
		{"concat key is runtime only", "export function run(x: string): string {\n  return x;\n}\nconst k = \"r\" + \"andom\";\n", ""},
		{"destructured random", "export function run(x: string): string {\n  const { random: r } = Math;\n  return x + r();\n}\n", "attribute not allowed: random"},
		{"proto literal key", "export function run(x: string): string {\n  const o = { \"__proto__\": null };\n  return x;\n}\n", "attribute not allowed: __proto__"},
		{"class constructor ok", "class P {\n  v: string;\n  constructor(v: string) {\n    this.v = v;\n  }\n}\nexport function run(x: string): string {\n  return new P(x).v;\n}\n", ""},
		{"generator ok", "function* g(): Generator<number> {\n  yield 1;\n}\nexport function run(x: string): string {\n  return x + [...g()].length;\n}\n", ""},
		{"run generator", "export function* run(x: string): Generator<string> {\n  yield x;\n}\n", "run must be a plain function"},
		{"export alias", "function f(x: string): string {\n  return x;\n}\nexport { f as run };\n", "export not allowed"},
		{"var run in block", "export function run(x: string): string {\n  return x;\n}\n{\n  var run = 1;\n}\n", "run must be defined exactly once"},
		{"run assigned in function", "export function run(x: string): string {\n  return x;\n}\nfunction g() {\n  run = (x: string) => x;\n}\n", "run must be defined exactly once"},
		{"type any in generic", "export function run(x: string): string {\n  const a: Array<any> = [];\n  return x;\n}\n", "type any not allowed"},
		{"type error", "export function run(x: string): string {\n  return 5;\n}\n", "TS2322"},
		{"wrong signature", "export function run(x: number): string {\n  return String(x);\n}\n", "TS2322"},
		{"implicit any", "export function run(x): string {\n  return x;\n}\n", "TS7006"},
		{"Deno types absent", "export function run(x: string): string {\n  return x + Dino.pid;\n}\n", "TS2304"},
		{"console type ok", "export function run(x: string): string {\n  console.log(new TextEncoder().encode(x), btoa(\"a\"));\n  return x;\n}\n", ""},
		{"syntax error", "export function run(x: string): string {\n  return (x;\n}\n", "body.ts"},
		{"lint ignore file", "// deno-lint-ignore-file\nexport function run(x: string): string {\n  return x + Deno.pid;\n}\n", "directive not allowed: deno-lint-ignore"},
		{"ts expect error", "export function run(x: string): string {\n  // @ts-expect-error\n  return 5;\n}\n", "directive not allowed: @ts-"},
		{"declare global", "declare global {\n  var Deno: unknown;\n}\nexport function run(x: string): string {\n  return x;\n}\n", "not allowed"},
		{"async run", "export async function run(x: string): Promise<string> {\n  return x;\n}\n", "async not allowed"},
		{"for await", "export function run(x: string): string {\n  return x;\n}\nasync function g() {\n  for await (const y of []) {}\n}\n", "async not allowed"},
		{"arguments", "export function run(x: string): string {\n  return String(arguments.length);\n}\n", "name not allowed: arguments"},
		{"Atomics", "export function run(x: string): string {\n  return x + typeof Atomics;\n}\n", "name not allowed: Atomics"},
		{"callee attr", "export function run(x: string): string {\n  const o = { f: 1 };\n  return x + o[\"callee\"];\n}\n", "attribute not allowed: callee"},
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
func TestTSHarnessRuntimeHardening(t *testing.T) {
	c := echoContract("string", "string")
	raw := `const g = globalThis as any;
const probes: Record<string, () => unknown> = {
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
  tojson: () => { (Object.prototype as any).toJSON = () => "FORGED"; return "set"; },
  stringify: () => { (JSON as any).stringify = () => "FORGED"; return "set"; },
  arraymap: () => { (Array.prototype as any).join = () => "FORGED"; return "set"; },
  mathrandom: () => { (Math as any).random = () => 4; return "set"; },
  readfile: () => typeof (g.Deno && g.Deno.readTextFileSync),
};
export function run(x: string): string {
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

// A body that never returns is stopped by the time limit of the run, not by the harness. A
// body that fails while loading makes the harness exit 2 with no document.
func TestTSHarnessBodyLoadFailure(t *testing.T) {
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
