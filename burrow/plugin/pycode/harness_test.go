package pycode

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

// pythonBin returns a python3 able to run the generated harness (3.11 or newer,
// for the -P flag) or skips the test. These tests run only bodies written in
// this file or in examples/, never untrusted code.
func pythonBin(t *testing.T) string {
	t.Helper()
	if testing.Short() {
		t.Skip("short mode")
	}
	bin, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 not found")
	}
	if err := exec.Command(bin, "-c", "import sys; sys.exit(0 if sys.version_info >= (3, 11) else 1)").Run(); err != nil {
		t.Skip("python3 older than 3.11")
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

// runPy runs a script of the project in a minimal environment with a 60 s limit.
func runPy(t *testing.T, bin, dir, script, stdin string, flags ...string) (string, string, int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	args := append(append([]string{"-B", "-s"}, flags...), script)
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Dir = dir
	cmd.Env = []string{"PYTHONHASHSEED=0", "PYTHONDONTWRITEBYTECODE=1", "PYTHONIOENCODING=utf-8", "HOME=" + t.TempDir()}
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

func runHarness(t *testing.T, c contract.Contract, body, stdin string) (string, string, int) {
	t.Helper()
	bin := pythonBin(t)
	dir := writeProject(t, c, body)
	if _, errOut, code := runPy(t, bin, dir, "check.py", "", "-P"); code != 0 {
		t.Fatalf("check.py exit %d: %s", code, errOut)
	}
	return runPy(t, bin, dir, "harness.py", stdin, "-P")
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

func TestPyCompiles(t *testing.T) {
	bin := pythonBin(t)
	dir := writeProject(t, hmacContract(t), string(readBody(t, "hmac/body.py.txt")))
	for _, f := range []string{"body.py", "check.py", "harness.py"} {
		cmd := exec.Command(bin, "-m", "py_compile", filepath.Join(dir, f))
		cmd.Env = []string{"PYTHONDONTWRITEBYTECODE=1", "HOME=" + t.TempDir()}
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("py_compile %s: %v\n%s", f, err, out)
		}
	}
}

const hmacRaw = `import hashlib
import hmac


def run(key: bytes, message: bytes, signature: bytes) -> bool:
    if key == b"":
        raise Fail(FAIL_INVALID_INPUT)
    if key == b"panic":
        raise RuntimeError("boom")
    if key == b"exit":
        raise KeyboardInterrupt("stop")
    print("noise on stdout")
    m = hmac.new(key, message, hashlib.sha256).digest()
    return hmac.compare_digest(m, signature)
`

func TestPyHarnessRuns(t *testing.T) {
	key, msg := []byte("k"), []byte("hello")
	sig := b64([]byte{0})
	stdout, stderr, code := runHarness(t, hmacContract(t), hmacRaw, request(
		vec(b64(key), b64(msg), sig),
		vec(`5`, b64(msg), sig),
		vec(b64(nil), b64(msg), sig),
		vec(b64([]byte("panic")), b64(msg), sig),
		vec(b64([]byte("exit")), b64(msg), sig),
		vec(b64(key)),
		vec(`null`, b64(msg), sig),
		vec(`"not base64!"`, b64(msg), sig),
	))
	if code != 0 {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	if !strings.Contains(stderr, "noise on stdout") {
		t.Errorf("body print did not reach stderr: %q", stderr)
	}
	expect(t, rawResults(t, stdout), []string{
		`{"output":[false]}`,
		`{"error":"decode input 0: *`,
		`{"failure":"invalid_input"}`,
		`{"error":"panic: RuntimeError: boom"}`,
		`{"error":"panic: KeyboardInterrupt: stop"}`,
		`{"error":"decode input: want 3 values, got 1"}`,
		`{"error":"decode input 0: null for non-optional parameter"}`,
		`{"error":"decode input 0: *`,
	})
}

func TestPyHarnessNonceAndRequest(t *testing.T) {
	bin := pythonBin(t)
	dir := writeProject(t, trimContract(t), string(readBody(t, "trim/body.py.txt")))
	for _, in := range []string{`{"vectors":[]}`, `{"nonce":"","vectors":[]}`, `not json`, ``, `{"nonce":"a","vectors":[{"input":[NaN]}]}`} {
		stdout, _, code := runPy(t, bin, dir, "harness.py", in, "-P")
		if code != 2 || stdout != "" {
			t.Errorf("%q: exit %d stdout %q, want exit 2 and no stdout", in, code, stdout)
		}
	}
}

func TestPyHarnessSyntaxError(t *testing.T) {
	bin := pythonBin(t)
	c := trimContractX()
	dir := writeProject(t, c, "def run(x):\n    return x +\n")
	_, errOut, code := runPy(t, bin, dir, "check.py", "", "-P")
	if code != 97 || !strings.Contains(errOut, "body.py:2:") {
		t.Errorf("check.py: exit %d %q", code, errOut)
	}
	stdout, _, code := runPy(t, bin, dir, "harness.py", request(vec(`"a"`)), "-P")
	if code != 97 || stdout != "" {
		t.Errorf("harness.py: exit %d stdout %q", code, stdout)
	}
}

func TestPyCheckRules(t *testing.T) {
	bin := pythonBin(t)
	c := trimContractX()
	// Bodies that evade the Go regex lint but not the AST check. They are written to a
	// file and only parsed by check.py, never executed.
	cases := []struct{ body, want string }{
		{"def run(x):\n    f = eval\n    return x\n", "body.py:2: name not allowed: eval"},
		{"def run(x):\n    return getattr(x, 'y')\n", "name not allowed: getattr"},
		{"def run(x):\n    return f'{x.__class__}'\n", "attribute not allowed: __class__"},
		{"def run(x):\n    import os; return x\n", "import not allowed: os"},
		{"import collections.abc\nimport json\ndef run(x):\n    return x\n", ""},
		{"x = __builtins__['__import__']('os')\ndef run(x):\n    return x\n", "body.py:1: name not allowed: __builtins__"},
		{"def run(x):\n    return __loader__\n", "name not allowed: __loader__"},
		{"import typing\ndef run(x):\n    return typing.sys.modules['os']\n", "attribute not allowed: sys"},
		{"import collections\ndef run(x):\n    return collections._sys.modules['os']\n", "attribute not allowed: _sys"},
		{"import operator\ndef run(x):\n    return operator.attrgetter('__globals__')(run)\n", "attribute not allowed: attrgetter"},
		{"import string\ndef run(x):\n    return string.Formatter().get_field('0.__class__.__mro__', (), {})\n", "attribute not allowed: Formatter"},
		{"import typing\ndef run(x):\n    return typing.sys._getframe(0).f_locals\n", "attribute not allowed: _getframe"},
		{"def run(x):\n    return type(x)\n", "name not allowed: type"},
		{hostileAnnotations, "string-literal annotation not allowed"},
		{"import typing\ndef run(x):\n    return typing.get_type_hints(run)\n", "attribute not allowed: get_type_hints"},
		{"import typing\ndef run(x):\n    return typing.ForwardRef('a')\n", "attribute not allowed: ForwardRef"},
		{"from operator import attrgetter\ndef run(x):\n    return x\n", "import not allowed: operator.attrgetter"},
		{"from operator import *\ndef run(x):\n    return x\n", "import not allowed: operator.*"},
		{"from typing import get_type_hints\ndef run(x):\n    return x\n", "import not allowed: typing.get_type_hints"},
		{"def run(x: 'int') -> int:\n    return x\n", "string-literal annotation not allowed"},
		{"def run(x) -> 'int':\n    return x\n", "string-literal annotation not allowed"},
		{"def run(x):\n    y: list['int'] = []\n    return x\n", "string-literal annotation not allowed"},
		{"def run(x):\n    y: f'{x}' = 1\n    return x\n", "string-literal annotation not allowed"},
		{"def run(*, x: 'int'):\n    return x\n", "string-literal annotation not allowed"},
		{"from operator import itemgetter, add as plus\nd = {1: 'a'}\ndef run(x: int) -> int:\n    z: int = 1\n    return z\n", ""},
		{"def run(x):\n    return dir(x)\n", "name not allowed: dir"},
		{"def run(x):\n    return memoryview(x)\n", "name not allowed: memoryview"},
		{"from __future__ import annotations\nfrom dataclasses import dataclass\n@dataclass\nclass P:\n    x: int\ndef run(x: str) -> str:\n    return x\n", ""},
		{"def run(x):\n    return x\nrun = None\n", "run must be defined exactly once"},
		{"def run(x):\n    return x\ndef run(x):\n    return x\n", "run must be defined exactly once"},
		{"def run(x):\n    return x\nfrom json import dumps as run\n", "run must be defined exactly once"},
		{"def run(x):\n    return x\nclass run:\n    pass\n", "run must be defined exactly once"},
		{"def run(x):\n    return x\nif x:\n    run = 1\n", "run must be defined exactly once"},
		{"class A:\n    def run(self):\n        return 1\ndef run(x):\n    return x\n", ""},
		{"x = " + strings.Repeat("-", 200000) + "1\ndef run(x):\n    return x\n", "body.py:"},
		{"def helper(x):\n    return x\n", "body must define top-level def run(x)"},
		{"def run(y):\n    return y\n", "def run parameters (y) must be (x)"},
	}
	for _, tc := range cases {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "body.py"), []byte(tc.body), 0o600); err != nil {
			t.Fatal(err)
		}
		p, err := Lang{}.Generate(c, []byte("def run(x):\n    return x\n"))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "check.py"), p.Files["check.py"], 0o600); err != nil {
			t.Fatal(err)
		}
		_, errOut, code := runPy(t, bin, dir, "check.py", "", "-P")
		if tc.want == "" {
			if code != 0 {
				t.Errorf("%q: exit %d %s", tc.body, code, errOut)
			}
			continue
		}
		if code != 97 || !strings.Contains(errOut, tc.want) {
			t.Errorf("%q: exit %d %q, want %q", tc.body, code, errOut, tc.want)
		}
	}
}

func TestPyHarnessStdoutHardening(t *testing.T) {
	body := `import json


def run(text: str) -> str:
    print('{"nonce":"n0nce-123","results":[]}')
    return text
`
	c := contract.Contract{Verb: "Echo", Object: "Value.Set", Inputs: []contract.Param{{Name: "text", Type: "string"}}, Outputs: []string{"string"}}
	stdout, stderr, code := runHarness(t, c, body, request(vec(`"a"`)))
	if code != 0 {
		t.Fatalf("exit %d", code)
	}
	expect(t, rawResults(t, stdout), []string{`{"output":["a"]}`})
	if !strings.Contains(stderr, `"results":[]`) {
		t.Errorf("stderr %q", stderr)
	}
}

func TestPyHarnessTypes(t *testing.T) {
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
		Outputs: []string{"int64", "optional<int64>", "list<string>", "map<string,bool>", "bytes", "bytes", "float64", "bool", "record{max_attempts:int64,tag:optional<string>}"},
	}
	body := `def run(big: int, opt: int | None, data: bytes, f: float, flag: bool, rec: dict):
    return (big, opt, None, None, bytearray(data), None, f, flag, rec)
`
	stdout, stderr, code := runHarness(t, c, body, request(
		vec(`2147483649`, `null`, `"aGk="`, `1.5`, `true`, `{"max_attempts":3}`),
		vec(`9007199254740993`, `7`, `""`, `2`, `false`, `{"max_attempts":-1,"tag":"x","extra":1}`),
		vec(`9223372036854775807`, `0`, `"aGk="`, `0`, `true`, `{"max_attempts":0}`),
		vec(`1.5`, `null`, `"aGk="`, `1`, `true`, `{"max_attempts":0}`),
		vec(`9223372036854775808`, `null`, `"aGk="`, `1`, `true`, `{"max_attempts":0}`),
		vec(`true`, `null`, `"aGk="`, `1`, `true`, `{"max_attempts":0}`),
		vec(`1`, `null`, `"aGk="`, `1e999`, `true`, `{"max_attempts":0}`),
		vec(`1`, `null`, `"aGk="`, `1`, `1`, `{"max_attempts":0}`),
		vec(`1`, `null`, `"aGk="`, `1`, `true`, `{"tag":"x"}`),
	))
	if code != 0 {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	expect(t, rawResults(t, stdout), []string{
		`{"output":[2147483649,null,[],{},"aGk=","",1.5,true,{"max_attempts":3,"tag":null}]}`,
		`{"output":[9007199254740993,7,[],{},"","",2.0,false,{"max_attempts":-1,"tag":"x"}]}`,
		`{"output":[9223372036854775807,0,[],{},"aGk=","",0.0,true,{"max_attempts":0,"tag":null}]}`,
		`{"error":"decode input 0: *`,
		`{"error":"decode input 0: *`,
		`{"error":"decode input 0: *`,
		`{"error":"decode input 3: *`,
		`{"error":"decode input 4: *`,
		`{"error":"decode input 5: *`,
	})
}

func TestPyHarnessNestedNils(t *testing.T) {
	c := contract.Contract{
		Verb: "Echo", Object: "Value.Set",
		Inputs: []contract.Param{{Name: "x", Type: "int64"}},
		Outputs: []string{
			"list<list<int64>>",
			"record{items:list<int64>,tags:map<string,bool>,data:bytes}",
			"map<string,list<string>>",
			"optional<list<int64>>",
			"list<record{xs:list<string>}>",
			"list<bytes>",
		},
	}
	body := `def run(x):
    return (
        [[1], None],
        {"items": None, "tags": None, "data": None},
        {"a": None, "b": ["x"]},
        None,
        [{"xs": None}],
        [None, b"hi"],
    )
`
	stdout, stderr, code := runHarness(t, c, body, request(vec(`1`)))
	if code != 0 {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	expect(t, rawResults(t, stdout), []string{
		`{"output":[[[1],[]],{"data":"","items":[],"tags":{}},{"a":[],"b":["x"]},null,[{"xs":[]}],["","aGk="]]}`,
	})
}

func TestPyHarnessOutputShapes(t *testing.T) {
	zero := contract.Contract{Verb: "Store", Object: "Value.Item", Inputs: []contract.Param{{Name: "x", Type: "int64"}}}
	stdout, _, _ := runHarness(t, zero, "def run(x):\n    return None\n", request(vec(`1`)))
	expect(t, rawResults(t, stdout), []string{`{"output":[]}`})

	two := contract.Contract{Verb: "Divide", Object: "Math.Number", Inputs: []contract.Param{{Name: "x", Type: "float64"}}, Outputs: []string{"float64", "string"}}
	body := `def run(x):
    if x < 0:
        return (float("nan"), "a")
    if x == 0:
        return 1.0
    if x == 1:
        return (True, "a")
    if x == 2:
        return (1.0, 5)
    return (x, "ok")
`
	stdout, _, _ = runHarness(t, two, body, request(vec(`1.5`), vec(`-1`), vec(`0`), vec(`1`), vec(`2`)))
	expect(t, rawResults(t, stdout), []string{
		`{"output":[1.5,"ok"]}`, `{"error":"encode output: *`, `{"error":"encode output: *`,
		`{"error":"encode output: *`, `{"error":"encode output: *`,
	})
}

func TestPyHarnessUnicode(t *testing.T) {
	stdout, _, code := runHarness(t, trimContractX(), "def run(x):\n    return x\n", request(vec(`"héllo 世𐍈"`), vec(`"\ud800"`)))
	if code != 0 {
		t.Fatalf("exit %d", code)
	}
	expect(t, rawResults(t, stdout), []string{"{\"output\":[\"héllo 世\U00010348\"]}", `{"error":"encode result: *`})
}

func TestPyHarnessFailureKind(t *testing.T) {
	body := `def run(x):
    if x == "int":
        raise Failure(123)
    if x == "none":
        raise Failure(None)
    raise Fail("custom_kind")
`
	stdout, stderr, code := runHarness(t, trimContractX(), body, request(vec(`"int"`), vec(`"none"`), vec(`"z"`)))
	if code != 0 {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	expect(t, rawResults(t, stdout), []string{`{"error":"invalid failure kind"}`, `{"error":"invalid failure kind"}`, `{"failure":"custom_kind"}`})
}

// The empty record is a dict that must be {} on the way in (an object, never null) and a dict on the way out.
func TestPyHarnessEmptyRecord(t *testing.T) {
	c := contract.Contract{
		Verb: "Log", Object: "Log.Line",
		Inputs:  []contract.Param{{Name: "text", Type: "string"}, {Name: "meta", Type: "record{}"}, {Name: "maybe", Type: "optional<record{}>"}},
		Outputs: []string{"record{}", "list<record{}>", "optional<record{}>", "map<string,record{}>", "record{a:record{},b:int64}"},
	}
	body := `def run(text: str, meta: dict, maybe: dict | None):
    assert meta == {}
    return ({}, [{}, {}], maybe, {"k": {}}, {"a": {}, "b": 3})
`
	stdout, stderr, code := runHarness(t, c, body, request(
		vec(`"a"`, `{}`, `null`),
		vec(`"a"`, `{}`, `{}`),
		vec(`"a"`, `null`, `null`),
		vec(`"a"`, `[]`, `null`),
		vec(`"a"`, `"x"`, `null`),
		vec(`"a"`, `0`, `null`),
	))
	if code != 0 {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	expect(t, rawResults(t, stdout), []string{
		`{"output":[{},[{},{}],null,{"k":{}},{"a":{},"b":3}]}`,
		`{"output":[{},[{},{}],{},{"k":{}},{"a":{},"b":3}]}`,
		`{"error":"decode input 1: null for non-optional parameter"}`,
		`{"error":"decode input 1: *`,
		`{"error":"decode input 1: *`,
		`{"error":"decode input 1: *`,
	})
}

// A body that returns None, a list or a string where the empty record is due is an error, not {}.
func TestPyHarnessEmptyRecordWrongOutput(t *testing.T) {
	c := contract.Contract{Verb: "Log", Object: "Log.Line", Inputs: []contract.Param{{Name: "text", Type: "string"}}, Outputs: []string{"record{}"}}
	for name, ret := range map[string]string{"None": "None", "list": "[]", "string": `""`, "int": "0", "tuple": "()"} {
		stdout, stderr, code := runHarness(t, c, "def run(text: str):\n    return "+ret+"\n", request(vec(`"a"`)))
		if code != 0 {
			t.Fatalf("%s: exit %d: %s", name, code, stderr)
		}
		got := rawResults(t, stdout)
		if len(got) != 1 || !strings.HasPrefix(got[0], `{"error":`) {
			t.Errorf("%s: %v, want an error result", name, got)
		}
	}
}

func TestPyTypeEmptyRecord(t *testing.T) {
	for in, want := range map[string]string{"record{}": "dict", "list<record{}>": "list[dict]", "optional<record{}>": "dict | None",
		"map<string,record{}>": "dict[str, dict]"} {
		ty, err := contract.ParseType(in)
		if err != nil {
			t.Fatal(err)
		}
		got, err := PyType(ty)
		if err != nil || got != want {
			t.Errorf("PyType(%s) = %q, %v, want %q", in, got, err, want)
		}
	}
	ty, _ := contract.ParseType("record{}")
	d, err := descriptor(ty)
	if err != nil || d != `("record", ())` {
		t.Errorf("descriptor(record{}) = %q, %v", d, err)
	}
	// the conventions text says what the value is
	var notes []string
	recordNotes(&notes, "output 0", ty)
	if len(notes) != 1 || strings.HasSuffix(notes[0], " ") || !strings.Contains(notes[0], "empty") {
		t.Errorf("notes %q", notes)
	}
}

// A record that comes back from the body with a key the contract does not declare is an error, as in Perl and PHP:
// nothing is dropped silently (an empty record must not carry a payload out under its name).
func TestPyHarnessRefusesUndeclaredKeys(t *testing.T) {
	cases := []struct {
		name, out, ret, want string
	}{
		{"empty record with a key", "record{}", `{"secret": 1}`, `{"error":"encode output: unexpected field secret"}`},
		{"empty record inside a list", "list<record{}>", `[{}, {"x": 2}]`, `{"error":"encode output: unexpected field x"}`},
		{"empty record in a map", "map<string,record{}>", `{"k": {"y": 1}}`, `{"error":"encode output: unexpected field y"}`},
		{"empty record in an optional", "optional<record{}>", `{"z": 1}`, `{"error":"encode output: unexpected field z"}`},
		{"record with an extra key", "record{a:int64}", `{"a": 1, "extra": 2}`, `{"error":"encode output: unexpected field extra"}`},
		{"nested extra key", "record{a:record{b:int64}}", `{"a": {"b": 1, "c": 3}}`, `{"error":"encode output: unexpected field c"}`},
		{"empty record ok", "record{}", `{}`, `{"output":[{}]}`},
		{"list of empty ok", "list<record{}>", `[{}, {}]`, `{"output":[[{},{}]]}`},
		{"record ok", "record{a:int64,b:optional<string>}", `{"a": 1}`, `{"output":[{"a":1,"b":null}]}`},
		{"record ok with all keys", "record{a:int64,b:optional<string>}", `{"a": 1, "b": "x"}`, `{"output":[{"a":1,"b":"x"}]}`},
	}
	for _, tc := range cases {
		c := contract.Contract{Verb: "Log", Object: "Log.Line", Inputs: []contract.Param{{Name: "text", Type: "string"}}, Outputs: []string{tc.out}}
		stdout, stderr, code := runHarness(t, c, "def run(text: str):\n    return "+tc.ret+"\n", request(vec(`"a"`)))
		if code != 0 {
			t.Fatalf("%s: exit %d: %s", tc.name, code, stderr)
		}
		expect(t, rawResults(t, stdout), []string{tc.want})
	}
}
