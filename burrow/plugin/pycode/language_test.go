package pycode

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

func TestPyGenerateFiles(t *testing.T) {
	body := readBody(t, "hmac/body.py.txt")
	p, err := Lang{}.Generate(hmacContract(t), body)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for n := range p.Files {
		names = append(names, n)
	}
	sort.Strings(names)
	if got := strings.Join(names, ","); got != "body.py,check.py,harness.py" {
		t.Fatalf("files = %s", got)
	}
	if string(p.Files["body.py"]) != string(body) {
		t.Error("body.py is not the body verbatim")
	}
	h := string(p.Files["harness.py"])
	for _, want := range []string{
		`IN_TYPES = ("bytes", "bytes", "bytes")`,
		`OUT_TYPES = ("bool",)`,
		`FAIL_INVALID_INPUT = "invalid_input"`,
		"class Failure(Exception)",
		"def Fail(kind)",
		"def decode(t, v)",
		"def encode(t, v)",
		"os.dup2(2, 1)",
	} {
		if !strings.Contains(h, want) {
			t.Errorf("harness.py missing %q", want)
		}
	}
	if !strings.Contains(string(p.Files["check.py"]), `PARAMS = ("key", "message", "signature")`) {
		t.Error("check.py missing PARAMS")
	}
	for n, b := range p.Files {
		if n != "body.py" && strings.ContainsRune(string(b), '\u2014') {
			t.Errorf("%s has an em dash", n)
		}
	}
}

func TestPyEffectsRejected(t *testing.T) {
	c := hmacContract(t)
	c.Effects = []string{"fs"}
	_, err := Lang{}.Generate(c, readBody(t, "hmac/body.py.txt"))
	if !errors.Is(err, plugin.ErrInput) || !errors.Is(err, plugin.ErrContract) || !strings.Contains(err.Error(), "effects not supported") {
		t.Fatalf("got %v", err)
	}
	bad := hmacContract(t)
	bad.Inputs = []contract.Param{{Name: "m", Type: "map<int64,string>"}}
	if _, err := (Lang{}).Generate(bad, []byte("def run(m):\n    return True\n")); err == nil {
		t.Fatal("unsupported type accepted")
	}
}

func TestPyLint(t *testing.T) {
	good := "def run(x):\n    return x\n"
	cases := []struct{ name, body, want string }{
		{"import os", "import os\n" + good, "body.py:1: import not allowed: os"},
		{"import sys", "import sys\n" + good, "import not allowed: sys"},
		{"import comma", "import json, subprocess\n" + good, "import not allowed: subprocess"},
		{"import alias", "import socket as s\n" + good, "import not allowed: socket"},
		{"from import", "from pathlib import Path\n" + good, "import not allowed: pathlib"},
		{"from dotted", "from os.path import join\n" + good, "import not allowed: os.path"},
		{"relative import", "from . import x\n" + good, "import not allowed: ."},
		{"ctypes", "import ctypes\n" + good, "import not allowed: ctypes"},
		{"importlib", "import importlib\n" + good, "import not allowed: importlib"},
		{"builtins", "import builtins\n" + good, "import not allowed: builtins"},
		{"__import__", good + "m = __import__('os')\n", "body.py:3: name not allowed: __import__"},
		{"eval", good + "y = eval('1')\n", "name not allowed: eval"},
		{"exec", good + "exec('x = 1')\n", "name not allowed: exec"},
		{"compile", good + "compile('1', 'a', 'eval')\n", "name not allowed: compile"},
		{"open", good + "f = open('x')\n", "name not allowed: open"},
		{"input", good + "input()\n", "name not allowed: input"},
		{"getattr", good + "getattr(1, 'a')\n", "name not allowed: getattr"},
		{"globals", good + "globals()\n", "name not allowed: globals"},
		{"exit", good + "exit(1)\n", "name not allowed: exit"},
		{"dunder attr", good + "z = (1).__class__\n", "attribute not allowed: __class__"},
		{"dunder spaced", good + "z = (1) . __subclasses__()\n", "attribute not allowed: __subclasses__"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := Lang{}.Lint([]byte(tc.body))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v, want %q", err, tc.want)
			}
			if errors.Is(err, plugin.ErrInput) {
				t.Error("Lint must return the raw error")
			}
			_, gerr := Lang{}.Generate(trimContractX(), []byte(tc.body))
			if !errors.Is(gerr, plugin.ErrInput) || errors.Is(gerr, plugin.ErrContract) || !strings.Contains(gerr.Error(), tc.want) {
				t.Errorf("Generate: %v", gerr)
			}
		})
	}
}

func trimContractX() contract.Contract {
	return contract.Contract{Verb: "Echo", Object: "Value.Set", Inputs: []contract.Param{{Name: "x", Type: "string"}}, Outputs: []string{"string"}}
}

func TestPyLintAccepts(t *testing.T) {
	ok := []string{
		"import hashlib\nimport hmac\nfrom collections import abc, defaultdict\nimport collections.abc\nfrom typing import Optional\n" +
			"def run(x):\n    return x\n",
		// Words in comments and strings are not code.
		"# open the eval exec import os\ndef run(x):\n    s = 'open(1) import os __import__'\n    return \"eval\" + s\n",
		"def run(x):\n    '''\n    open() eval() import os x.__class__\n    '''\n    return x.open\n",
		"def run(x):\n    return x.exec(1)\n",
		"def run(x):\n    return reopen(x) + compile_all(x) + inputs\n",
	}
	for _, b := range ok {
		if err := (Lang{}).Lint([]byte(b)); err != nil {
			t.Errorf("rejected %q: %v", b, err)
		}
	}
	for _, name := range []string{"hmac/body.py.txt", "hmac/body_buggy.py.txt", "trim/body.py.txt"} {
		if err := (Lang{}).Lint(readBody(t, name)); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestPyRunDeclaration(t *testing.T) {
	c := hmacContract(t)
	cases := []struct{ name, body, want string }{
		{"missing", "x = 1\n", "body must define top-level def run(key, message, signature)"},
		{"nested only", "class A:\n    def run(self, key, message, signature):\n        return True\n", "body must define top-level def run(key, message, signature)"},
		{"wrong names", "def run(k, message, signature):\n    return True\n", "def run parameters (k, message, signature) must be (key, message, signature)"},
		{"wrong order", "def run(message, key, signature):\n    return True\n", "must be (key, message, signature)"},
		{"too few", "def run(key, message):\n    return True\n", "must be (key, message, signature)"},
		{"star", "def run(*key):\n    return True\n", "must be (key, message, signature)"},
		{"default", "def run(key, message, signature=None):\n    return True\n", "must be (key, message, signature)"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Lang{}.Generate(c, []byte(tc.body))
			if !errors.Is(err, plugin.ErrInput) || errors.Is(err, plugin.ErrContract) || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v", err)
			}
		})
	}
	good := []string{
		"def run(key: bytes, message: bytes, signature: bytes) -> bool:\n    return True\n",
		"def run(\n    key: bytes,\n    message: dict[str, int | None],\n    signature: bytes,\n) -> bool:\n    return True\n",
		"def run(key,message,signature): return True\n",
	}
	for _, b := range good {
		if _, err := (Lang{}).Generate(c, []byte(b)); err != nil {
			t.Errorf("rejected %q: %v", b, err)
		}
	}
}

func TestPyConventions(t *testing.T) {
	got, err := Lang{}.Conventions(hmacContract(t))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"def run(key: bytes, message: bytes, signature: bytes) -> bool:",
		"raise Fail(FAIL_INVALID_INPUT)",
		`FAIL_INVALID_INPUT = "invalid_input"`,
		"hashlib", "hmac", "unicodedata", "collections.abc",
		"no print to stdout, no I/O",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("conventions missing %q:\n%s", want, got)
		}
	}
	if strings.ContainsRune(got, '\u2014') {
		t.Error("em dash in conventions")
	}
	none, err := Lang{}.Conventions(trimContract(t))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(none, "def run(text: str) -> str:") || !strings.Contains(none, "declares no failures") {
		t.Errorf("trim conventions:\n%s", none)
	}
	multi := contract.Contract{Verb: "Split", Object: "Value.Set",
		Inputs:  []contract.Param{{Name: "max-attempts", Type: "list<optional<int64>>"}},
		Outputs: []string{"bool", "int64"}}
	m, err := Lang{}.Conventions(multi)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(m, "def run(max_attempts: list[int | None]) -> tuple[bool, int]:") {
		t.Errorf("multi conventions:\n%s", m)
	}
	zero := contract.Contract{Verb: "Store", Object: "Value.Item", Inputs: []contract.Param{{Name: "x", Type: "int64"}}}
	z, err := Lang{}.Conventions(zero)
	if err != nil || !strings.Contains(z, "def run(x: int) -> None:") {
		t.Errorf("zero conventions: %v\n%s", err, z)
	}
}

func TestPySpec(t *testing.T) {
	l := Lang{}
	if l.Name() != "python" || l.BodyFile() != "body.py" {
		t.Fatalf("got %q %q", l.Name(), l.BodyFile())
	}
	want := plugin.RunSpec{
		Image:     "localhost/burrow-python:1",
		Script:    "python3 -B -s check.py || exit 97; exec python3 -B -s -P harness.py",
		Env:       []string{"PYTHONHASHSEED=0", "PYTHONDONTWRITEBYTECODE=1", "PYTHONIOENCODING=utf-8"},
		Timeout:   60 * time.Second,
		Memory:    "512m",
		TmpfsSize: "64m",
	}
	got := l.Spec()
	if got.Image != want.Image || got.Script != want.Script || strings.Join(got.Env, " ") != strings.Join(want.Env, " ") ||
		got.Timeout != want.Timeout || got.Memory != want.Memory || got.TmpfsSize != want.TmpfsSize {
		t.Fatalf("got %+v", got)
	}
}
