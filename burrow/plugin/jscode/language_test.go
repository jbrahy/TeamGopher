package jscode

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/TeamGopher/burrow/contract"
	"github.com/TeamGopher/burrow/plugin"
)

var _ plugin.Language = Lang{}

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

// echoContract has one input x of type in and one output of type out.
func echoContract(in, out string) contract.Contract {
	return contract.Contract{Verb: "Echo", Object: "Value.Set", Inputs: []contract.Param{{Name: "x", Type: in}}, Outputs: []string{out}}
}

const echoBody = "export function run(x) {\n  return x;\n}\n"

const hmacStub = `export function run(key, message, signature) {
  if (key.length === 0) {
    throw Fail(FAIL_INVALID_INPUT);
  }
  return message.length === signature.length;
}
`

func TestJSGenerateFiles(t *testing.T) {
	p, err := Lang{}.Generate(hmacContract(t), []byte(hmacStub))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for n := range p.Files {
		names = append(names, n)
		if !plugin.ValidProjectPath(n) {
			t.Errorf("invalid project path %q", n)
		}
	}
	sort.Strings(names)
	if got := strings.Join(names, ","); got != "body.js,burrow.d.ts,deno.json,harness.js,lint.js,sig.ts" {
		t.Fatalf("files = %s", got)
	}
	if string(p.Files["body.js"]) != hmacStub {
		t.Error("body.js is not the body verbatim")
	}
	h := string(p.Files["harness.js"])
	for _, want := range []string{
		`const IN_TYPES = ["bytes","bytes","bytes"];`,
		`const OUT_TYPES = ["bool"];`,
		`["FAIL_INVALID_INPUT","invalid_input"]`,
		`await import("./body.js")`,
		"class Failure",
	} {
		if !strings.Contains(h, want) {
			t.Errorf("harness.js missing %q", want)
		}
	}
	sig := string(p.Files["sig.ts"])
	for _, want := range []string{`from "./body.js"`, "(key: Uint8Array, message: Uint8Array, signature: Uint8Array) => boolean = run"} {
		if !strings.Contains(sig, want) {
			t.Errorf("sig.ts missing %q:\n%s", want, sig)
		}
	}
	d := string(p.Files["burrow.d.ts"])
	for _, want := range []string{`declare function Fail(kind: "invalid_input"): Failure;`, `declare const FAIL_INVALID_INPUT: "invalid_input";`} {
		if !strings.Contains(d, want) {
			t.Errorf("burrow.d.ts missing %q:\n%s", want, d)
		}
	}
	if !strings.Contains(string(p.Files["lint.js"]), `const PARAMS = ["key","message","signature"];`) {
		t.Error("lint.js missing PARAMS")
	}
	var cfg struct {
		CompilerOptions map[string]any `json:"compilerOptions"`
	}
	if err := json.Unmarshal(p.Files["deno.json"], &cfg); err != nil {
		t.Fatalf("deno.json: %v", err)
	}
	if cfg.CompilerOptions["checkJs"] != true || cfg.CompilerOptions["strict"] != true {
		t.Errorf("deno.json does not check JavaScript: %v", cfg.CompilerOptions)
	}
	for n, b := range p.Files {
		if strings.Contains(string(b), "body.ts") {
			t.Errorf("%s mentions body.ts", n)
		}
		if n != "body.js" && strings.ContainsRune(string(b), '\u2014') {
			t.Errorf("%s has an em dash", n)
		}
	}
}

func TestJSGenerateSignatures(t *testing.T) {
	c := contract.Contract{Verb: "Split", Object: "Value.Set", Inputs: []contract.Param{{Name: "max-count", Type: "int64"}}, Outputs: []string{"string", "list<optional<int64>>"}}
	p, err := Lang{}.Generate(c, []byte("export function run(maxCount) {\n  return [\"\", [maxCount]];\n}\n"))
	if err != nil {
		t.Fatal(err)
	}
	// Several outputs are checked as an array of their types: JavaScript infers no tuples.
	if !strings.Contains(string(p.Files["sig.ts"]), "(maxCount: number) => Array<string | Array<number | null>> = run") {
		t.Errorf("sig.ts:\n%s", p.Files["sig.ts"])
	}
	none := contract.Contract{Verb: "Echo", Object: "Value.Set", Inputs: []contract.Param{{Name: "x", Type: "string"}}}
	p, err = Lang{}.Generate(none, []byte("export function run(x) {\n  console.log(x);\n}\n"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(p.Files["sig.ts"]), "(x: string) => void = run") {
		t.Errorf("sig.ts:\n%s", p.Files["sig.ts"])
	}
	p, err = Lang{}.Generate(echoContract("string", "string"), []byte(echoBody))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(p.Files["burrow.d.ts"]), "declare function Fail(kind: never): Failure;") {
		t.Errorf("burrow.d.ts:\n%s", p.Files["burrow.d.ts"])
	}
}

func TestJSEffectsRejected(t *testing.T) {
	c := hmacContract(t)
	c.Effects = []string{"fs"}
	_, err := Lang{}.Generate(c, []byte(hmacStub))
	if !errors.Is(err, plugin.ErrInput) || !errors.Is(err, plugin.ErrContract) || !strings.Contains(err.Error(), "effects not supported") {
		t.Fatalf("got %v", err)
	}
	bad := hmacContract(t)
	bad.Inputs = []contract.Param{{Name: "m", Type: "map<int64,string>"}}
	if _, err := (Lang{}).Generate(bad, []byte("export function run(m) {\n  return true;\n}\n")); !errors.Is(err, plugin.ErrContract) {
		t.Fatalf("unsupported type: %v", err)
	}
	dup := echoContract("string", "string")
	dup.Inputs = append(dup.Inputs, contract.Param{Name: "X", Type: "string"})
	if _, err := (Lang{}).Generate(dup, []byte(echoBody)); !errors.Is(err, plugin.ErrContract) {
		t.Fatalf("duplicate input name: %v", err)
	}
}

func TestJSBodyErrorIsInputNotContract(t *testing.T) {
	_, err := Lang{}.Generate(echoContract("string", "string"), []byte("export function run(y) {\n  return y;\n}\n"))
	if !errors.Is(err, plugin.ErrInput) || errors.Is(err, plugin.ErrContract) {
		t.Fatalf("got %v", err)
	}
}

func TestJSLint(t *testing.T) {
	good := echoBody
	cases := []struct{ name, body, want string }{
		{"good", good, ""},
		{"import", "import x from \"./y.js\";\n" + good, "body.js:1: import not allowed"},
		{"dynamic import", good + "const m = import(\"node:fs\");\n", "body.js:4: import not allowed"},
		{"import meta", good + "const u = import.meta.url;\n", "import not allowed"},
		{"require", good + "const fs = require(\"fs\");\n", "name not allowed: require"},
		{"export const", good + "export const y = 1;\n", "body.js:4: export not allowed"},
		{"export default", good + "export default run;\n", "export not allowed"},
		{"export list", good + "export { good };\n", "export not allowed"},
		{"Deno", good + "const p = Deno.pid;\n", "name not allowed: Deno"},
		{"globalThis", good + "const g = globalThis;\n", "name not allowed: globalThis"},
		{"Date", good + "const d = Date.now();\n", "name not allowed: Date"},
		{"new Date", good + "const d = new Date();\n", "name not allowed: Date"},
		{"performance", good + "const t = performance.now();\n", "name not allowed: performance"},
		{"crypto", good + "const r = crypto.randomUUID();\n", "name not allowed: crypto"},
		{"Math.random", good + "const r = Math.random();\n", "attribute not allowed: random"},
		{"Math random spaced", good + "const r = Math\n  .random();\n", "attribute not allowed: random"},
		{"eval", good + "eval(\"1\");\n", "name not allowed: eval"},
		{"Function", good + "const f = new Function(\"return 1\");\n", "name not allowed: Function"},
		{"fetch", good + "fetch(\"http://x\");\n", "name not allowed: fetch"},
		{"setTimeout", good + "setTimeout(() => 1, 1);\n", "name not allowed: setTimeout"},
		{"Reflect", good + "Reflect.get({}, \"a\");\n", "name not allowed: Reflect"},
		{"Proxy", good + "new Proxy({}, {});\n", "name not allowed: Proxy"},
		{"Intl", good + "new Intl.DateTimeFormat().format();\n", "name not allowed: Intl"},
		{"Temporal", good + "Temporal.Now.instant();\n", "name not allowed: Temporal"},
		{"WeakRef", good + "new WeakRef({});\n", "name not allowed: WeakRef"},
		{"arguments", "export function run(x) {\n  return arguments[0];\n}\n", "name not allowed: arguments"},
		{"constructor attr", good + "const F = [].constructor.constructor;\n", "attribute not allowed: constructor"},
		{"constructor index", good + "const F = [][\"constructor\"];\n", "attribute not allowed: constructor"},
		{"proto attr", good + "const p = ({}).__proto__;\n", "attribute not allowed: __proto__"},
		{"prototype", good + "Array.prototype.push = null;\n", "attribute not allowed: prototype"},
		{"dunder name", good + "const __x = 1;\n", "name not allowed: __x"},
		{"defineProperty", good + "Object.defineProperty({}, \"a\", {});\n", "attribute not allowed: defineProperty"},
		{"async", good + "async function f() {}\n", "body.js:4: async not allowed"},
		{"await", "export function run(x) {\n  await 1;\n  return x;\n}\n", "await not allowed"},
		{"lint ignore", "// deno-lint-ignore-file\n" + good, "body.js:1: directive not allowed: deno-lint-ignore"},
		{"ts nocheck", "// @ts-nocheck\n" + good, "directive not allowed: @ts-"},
		{"ts ignore", good + "// @ts-ignore\nconst a = 1;\n", "directive not allowed: @ts-"},
		{"reference", "/// <reference lib=\"deno.ns\" />\n" + good, "directive not allowed: <reference"},
		{"deno types", "// @deno-types=\"x\"\n" + good, "directive not allowed: @deno-types"},
		{"not utf8", "export function run(x) {\n  return \"\xff\";\n}\n", "valid UTF-8"},
		// any, declare and namespace are ordinary identifiers in JavaScript.
		{"any is a name", "export function run(x) {\n  const any = [x];\n  const o = { a: any, b: [x, any] };\n  return o.a[0];\n}\n", ""},
		{"declare is a name", "export function run(x) {\n  let declare = x;\n  return declare;\n}\n", ""},
		{"comment mentions Date", "// Date is not used here\n" + good, ""},
		{"string mentions Deno", "export function run(x) {\n  return x + \"Deno Date eval\";\n}\n", ""},
		{"template mentions fetch", "export function run(x) {\n  return `fetch ${x} Date`;\n}\n", ""},
		{"template expr Deno", "export function run(x) {\n  return `a ${Deno.pid} b`;\n}\n", "name not allowed: Deno"},
		{"property key Date ok", "export function run(x) {\n  const o = { date: 1 };\n  return x + o.date;\n}\n", ""},
		{"dollar name ok", "export function run(x) {\n  const $Date = 1;\n  return x + $Date;\n}\n", ""},
		{"regex mentions eval", "export function run(x) {\n  return x.replace(/eval/g, \"\");\n}\n", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := Lang{}.Lint([]byte(tc.body))
			if tc.want == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v, want %q", err, tc.want)
			}
		})
	}
}

func TestJSCheckRun(t *testing.T) {
	c := contract.Contract{Verb: "Join", Object: "Value.Set", Inputs: []contract.Param{{Name: "a", Type: "string"}, {Name: "b", Type: "string"}}, Outputs: []string{"string"}}
	cases := []struct{ name, body, want string }{
		{"good", "export function run(a, b) {\n  return a + b;\n}\n", ""},
		{"multiline params", "export function run(\n  a,\n  b,\n) {\n  return a + b;\n}\n", ""},
		{"missing", "function helper(a) {\n  return a;\n}\n", "body must define top-level export function run(a, b)"},
		{"wrong names", "export function run(b, a) {\n  return a + b;\n}\n", "export function run parameters (b, a) must be (a, b)"},
		{"too few", "export function run(a) {\n  return a;\n}\n", "export function run parameters (a) must be (a, b)"},
		{"default", "export function run(a, b = \"x\") {\n  return a + b;\n}\n", "parameters (a, b=default) must be (a, b)"},
		{"rest", "export function run(a, ...b) {\n  return a;\n}\n", "must be (a, b)"},
		{"destructured", "export function run(a, { b }) {\n  return a;\n}\n", "must be (a, b)"},
		{"twice", "export function run(a, b) {\n  return a;\n}\nexport function run(a, b) {\n  return b;\n}\n", "run must be defined exactly once"},
		{"reassigned", "export function run(a, b) {\n  return a;\n}\nrun = null;\n", "run must be defined exactly once"},
		{"const run", "export function run(a, b) {\n  return a;\n}\nconst run = 1;\n", "run must be defined exactly once"},
		{"not exported", "function run(a, b) {\n  return a;\n}\n", "body must define top-level export function run(a, b)"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Lang{}.Generate(c, []byte(tc.body))
			if tc.want == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v, want %q", err, tc.want)
			}
		})
	}
}

func TestJSSpec(t *testing.T) {
	s := Lang{}.Spec()
	if s.Image != "localhost/burrow-javascript:1" || s.Memory != "512m" || s.Timeout != 60*time.Second {
		t.Fatalf("spec %+v", s)
	}
	for _, want := range []string{"deno lint --config deno.json body.js", "deno check", "exit 97", "exec deno run", "--no-prompt", "--no-remote", "--no-npm",
		"--disallow-code-generation-from-strings", "--seed=0", "harness.js"} {
		if !strings.Contains(s.Script, want) {
			t.Errorf("script missing %q: %s", want, s.Script)
		}
	}
	if strings.Contains(s.Script, "--allow-") || strings.Contains(s.Script, "-A ") || strings.Contains(s.Script, "body.ts") {
		t.Errorf("script grants a permission or names body.ts: %s", s.Script)
	}
	if (Lang{}).Name() != "javascript" || (Lang{}).BodyFile() != "body.js" {
		t.Fatalf("name %q body %q", Lang{}.Name(), Lang{}.BodyFile())
	}
}

func TestJSConventions(t *testing.T) {
	text, err := Lang{}.Conventions(hmacContract(t))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"export function run(key, message, signature)\n",
		"plain JavaScript: no type annotations",
		"run(key: Uint8Array, message: Uint8Array, signature: Uint8Array): boolean",
		"throw Fail(FAIL_INVALID_INPUT)",
		"FAIL_INVALID_INPUT = \"invalid_input\"",
		"Uint8Array",
		"2^53",
		"Date",
		"Math.random",
		"deno-lint-ignore",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("conventions missing %q:\n%s", want, text)
		}
	}
	for _, not := range []string{"the type any", "strict mode", "body.ts"} {
		if strings.Contains(text, not) {
			t.Errorf("conventions mention %q:\n%s", not, text)
		}
	}
	rec := contract.Contract{Verb: "Echo", Object: "Value.Set", Inputs: []contract.Param{{Name: "p", Type: "list<record{name:string,age:optional<int64>}>"}}, Outputs: []string{"record{}", "int64"}}
	text, err = Lang{}.Conventions(rec)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"p items are objects with keys: age: number | null, name: string", "output 0 is an object with no keys",
		"It returns an array (tuple) of 2 values in this order.", "): [Record<string, never>, number]."} {
		if !strings.Contains(text, want) {
			t.Errorf("conventions missing %q:\n%s", want, text)
		}
	}
	if strings.ContainsRune(text, '\u2014') {
		t.Error("conventions contain an em dash")
	}
	none, err := Lang{}.Conventions(echoContract("string", "string"))
	if err != nil || !strings.Contains(none, "declares no failures") {
		t.Fatalf("got %q %v", none, err)
	}
}
