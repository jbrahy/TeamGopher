package rustcode

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/TeamGopher/burrow/contract"
	"github.com/TeamGopher/burrow/plugin"
	"github.com/TeamGopher/burrow/sandbox"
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

func TestRustGenerateFiles(t *testing.T) {
	p, err := Lang{}.Generate(hmacContract(t), readBody(t, "hmac/body.rs.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Files) != 2 || p.Files["main.rs"] == nil || p.Files["body.rs"] == nil {
		t.Fatalf("files = %v", keys(p.Files))
	}
	if string(p.Files["body.rs"]) != string(readBody(t, "hmac/body.rs.txt")) {
		t.Error("body.rs is not the body verbatim")
	}
	main := string(p.Files["main.rs"])
	if strings.Count(main, `include!("body.rs");`) != 1 {
		t.Errorf("want exactly one include!(\"body.rs\")")
	}
	for _, want := range []string{"#![deny(unsafe_code)]", "pub enum BurrowError", "Fail(&'static str)", "Other(String)",
		"pub fn fail(kind: &'static str) -> BurrowError", `pub const FAIL_INVALID_INPUT: &str = "invalid_input";`,
		"catch_unwind", "set_hook", "fn dup(fd: i32) -> i32", "fn dup2(a: i32, b: i32) -> i32"} {
		if !strings.Contains(main, want) {
			t.Errorf("main.rs missing %q", want)
		}
	}
	if strings.Count(main, "#[allow(unsafe_code)]") != 1 {
		t.Error("want exactly one allow(unsafe_code)")
	}
	if strings.Contains(main, "serde") {
		t.Error("main.rs must not use serde")
	}
	// Zero input and zero output contracts still generate.
	c := contract.Contract{Verb: "Ping", Object: "Thing.Set"}
	if _, err := (Lang{}).Generate(c, []byte("pub fn run() -> Result<(), BurrowError> { Ok(()) }\n")); err != nil {
		t.Fatal(err)
	}
}

func keys(m map[string][]byte) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	return out
}

func TestRustEffectsRejected(t *testing.T) {
	c := trimContract(t)
	c.Effects = []string{"network"}
	_, err := Lang{}.Generate(c, readBody(t, "trim/body.rs.txt"))
	if err == nil || !errors.Is(err, plugin.ErrInput) || !errors.Is(err, plugin.ErrContract) || !strings.Contains(err.Error(), "effects not supported") {
		t.Fatalf("err = %v", err)
	}
	c = trimContract(t)
	c.Inputs[0].Type = "map<int64,string>"
	_, err = Lang{}.Generate(c, readBody(t, "trim/body.rs.txt"))
	if !errors.Is(err, plugin.ErrContract) {
		t.Fatalf("bad type: %v", err)
	}
	c = trimContract(t)
	c.Inputs = append(c.Inputs, contract.Param{Name: "text", Type: "string"})
	if _, err = (Lang{}).Generate(c, []byte("pub fn run(a: String, b: String) -> Result<String, BurrowError> { Ok(a) }")); err == nil || !strings.Contains(err.Error(), "duplicate input name") {
		t.Fatalf("duplicate input: %v", err)
	}
	c = trimContract(t)
	c.Failures = []string{"a_b", "aB"}
	if _, err = (Lang{}).Generate(c, readBody(t, "trim/body.rs.txt")); err == nil || !strings.Contains(err.Error(), "duplicate failure constant") {
		t.Fatalf("duplicate failure: %v", err)
	}
}

func TestRustLint(t *testing.T) {
	ok := "pub fn run() -> Result<(), BurrowError> { Ok(()) }\n"
	bad := []struct{ name, body, token string }{
		{"no run", "fn other() {}\n", "fn run("},
		{"unsafe", "pub fn run() { unsafe { } }\n", "unsafe"},
		{"extern", "extern \"C\" { fn getpid() -> i32; }\n" + ok, "extern"},
		{"allow unsafe", "#[allow(unsafe_code)]\n" + ok, "allow(unsafe"},
		{"allow unsafe spaced", "#[ allow ( unsafe_code ) ]\n" + ok, "unsafe"},
		{"process", "fn f() { std::process::exit(0); }\n" + ok, "std::process"},
		{"process spaced", "fn f() { std :: process :: exit(0); }\n" + ok, "std::process"},
		{"process newline", "fn f() { std::\nprocess::exit(0); }\n" + ok, "std::process"},
		{"process grouped", "use std::{process};\nfn f() { process::exit(0); }\n" + ok, "process"},
		{"net", "use std::net::TcpStream;\n" + ok, "std::net"},
		{"fs", "use std::fs::File;\n" + ok, "std::fs"},
		{"fs grouped", "use std::{fs::File};\n" + ok, "fs"},
		{"alias group", "use std::{fs as f, process as p};\n" + ok, "fs"},
		{"alias process only", "use std::{process as p};\n" + ok, "process"},
		{"alias io stdin", "use std::io::{stdin as s};\n" + ok, "stdin"},
		{"alias io stdout", "use std::io::{stdout as s};\n" + ok, "stdout"},
		{"alias thread", "use std::{thread as th};\n" + ok, "thread"},
		{"alias arch", "use std::{arch as a};\n" + ok, "arch"},
		{"macro_rules", "macro_rules! p { ($a:ident) => { std::$a::exit(3) }; }\n" + ok, "macro_rules"},
		{"macro_rules spaced", "macro_rules ! p { () => {}; }\n" + ok, "macro_rules"},
		{"macro_export", "#[macro_export]\n" + ok, "macro_export"},
		{"env", "fn f() { let _ = std::env::var(\"A\"); }\n" + ok, "std::env"},
		{"os", "use std::os::fd::AsRawFd;\n" + ok, "std::os"},
		{"thread", "fn f() { std::thread::spawn(|| {}); }\n" + ok, "std::thread"},
		{"stdin", "fn f() { let _ = std::io::stdin(); }\n" + ok, "std::io::stdin"},
		{"stdout", "fn f() { let _ = std::io::stdout(); }\n" + ok, "std::io::stdout"},
		{"arch", "use core::arch::asm;\n" + ok, "core::arch"},
		{"include", "include!(\"x.rs\");\n" + ok, "include!"},
		{"include spaced", "include ! (\"x.rs\");\n" + ok, "include!"},
		{"include_str", "const S: &str = include_str!(\"x\");\n" + ok, "include_str!"},
		{"include_bytes", "const S: &[u8] = include_bytes!(\"x\");\n" + ok, "include_bytes!"},
		{"env macro", "const S: &str = env!(\"HOME\");\n" + ok, "env!"},
		{"option_env", "const S: Option<&str> = option_env!(\"HOME\");\n" + ok, "option_env!"},
		{"asm", "fn f() { asm!(\"nop\"); }\n" + ok, "asm!"},
		{"global_asm", "global_asm!(\"nop\");\n" + ok, "global_asm!"},
		{"link", "#[link(name = \"c\")]\n" + ok, "#[link"},
		{"no_mangle", "#[no_mangle]\n" + ok, "#[no_mangle]"},
		{"export_name", "#[export_name = \"x\"]\n" + ok, "#[export_name"},
		{"fn main", "fn main() {}\n" + ok, "fn main"},
		{"fn main spaced", "fn   main() {}\n" + ok, "fn main"},
		{"mod", "mod inner { }\n" + ok, "mod "},
		{"pub mod", "pub mod inner { }\n" + ok, "mod "},
		{"inner attr", "#![allow(dead_code)]\n" + ok, "#!["},
		{"inner attr spaced", "# ! [allow(dead_code)]\n" + ok, "#!["},
		{"proc path", "fn f() { let _ = \"/proc/self/fd/3\"; }\n" + ok, "/proc"},
		{"dev path", "fn f() { let _ = \"/dev/fd/3\"; }\n" + ok, "/dev/"},
		{"NUL", "\x00" + ok, "NUL"},
	}
	for _, tc := range bad {
		t.Run(tc.name, func(t *testing.T) {
			err := Lang{}.Lint([]byte(tc.body))
			if err == nil || !strings.Contains(err.Error(), tc.token) {
				t.Fatalf("err = %v, want containing %q", err, tc.token)
			}
			if _, gerr := (Lang{}).Generate(contract.Contract{Verb: "Ping", Object: "Thing.Set"}, []byte(tc.body)); !errors.Is(gerr, plugin.ErrInput) || errors.Is(gerr, plugin.ErrContract) {
				t.Fatalf("Generate err = %v, want ErrInput only", gerr)
			}
		})
	}
	good := []string{
		ok,
		"use std::collections::BTreeMap;\nuse std::fmt::Write;\n\npub fn run(m: BTreeMap<String, i64>) -> Result<i64, BurrowError> {\n    let mut s = String::new();\n    write!(s, \"{}\", m.len()).unwrap();\n    Ok(m.values().sum())\n}\n",
		"#[derive(Clone)]\nstruct Pair(u8, u8);\nfn helper(p: &Pair) -> u8 { p.0 ^ p.1 }\npub fn run() -> Result<(), BurrowError> { Ok(()) }\n",
		"pub fn run(x: f64) -> Result<f64, BurrowError> { if x.is_nan() { return Err(fail(\"bad\")); } Ok(x.abs()) }\n",
		"fn model_input() {}\nfn environment() {}\nfn transmod() {}\npub fn run() -> Result<(), BurrowError> { Ok(()) }\n",
	}
	for i, b := range good {
		if err := (Lang{}).Lint([]byte(b)); err != nil {
			t.Errorf("good %d rejected: %v", i, err)
		}
	}
	for _, name := range []string{"hmac/body.rs.txt", "hmac/body_buggy.rs.txt", "trim/body.rs.txt"} {
		if err := (Lang{}).Lint(readBody(t, name)); err != nil {
			t.Errorf("%s rejected: %v", name, err)
		}
	}
}

func TestRustConventions(t *testing.T) {
	conv, err := Lang{}.Conventions(hmacContract(t))
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{
		"pub fn run(key: Vec<u8>, message: Vec<u8>, signature: Vec<u8>) -> Result<bool, BurrowError>",
		"Err(fail(FAIL_INVALID_INPUT))", `pub const FAIL_INVALID_INPUT: &str = "invalid_input";`,
		"BurrowError", "no comments", "Rust standard library only",
	} {
		if !strings.Contains(conv, s) {
			t.Errorf("conventions missing %q:\n%s", s, conv)
		}
	}
	// Every lint token and word is named in the text so the translator can avoid it.
	for _, w := range forbiddenWords {
		if !strings.Contains(conv, w) {
			t.Errorf("conventions do not name forbidden word %q", w)
		}
	}
	for _, w := range forbiddenTokens {
		if !strings.Contains(conv, w) {
			t.Errorf("conventions do not name forbidden token %q", w)
		}
	}
	for _, w := range forbiddenModules {
		if !strings.Contains(conv, w) {
			t.Errorf("conventions do not name forbidden module %q", w)
		}
	}
	c := contract.Contract{Verb: "Pick", Object: "Item.Set",
		Inputs:   []contract.Param{{Name: "items", Type: "list<record{id:int64,type:string}>"}, {Name: "max-count", Type: "optional<int64>"}, {Name: "fn", Type: "map<string,bytes>"}},
		Outputs:  []string{"record{id:int64,type:string}", "float64"},
		Failures: []string{"not_found", "bad-kind"}}
	conv, err = Lang{}.Conventions(c)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{
		"pub fn run(items: Vec<Rec1>, max_count: Option<i64>, r#fn: std::collections::BTreeMap<String, Vec<u8>>) -> Result<(Rec1, f64), BurrowError>",
		"pub struct Rec1 {", "pub id: i64,", "pub r#type: String,",
		"FAIL_NOT_FOUND", "FAIL_BAD_KIND", "return a tuple",
	} {
		if !strings.Contains(conv, s) {
			t.Errorf("conventions missing %q:\n%s", s, conv)
		}
	}
	conv, _ = Lang{}.Conventions(trimContract(t))
	if !strings.Contains(conv, "declares no failures") || !strings.Contains(conv, "pub fn run(text: String) -> Result<String, BurrowError>") {
		t.Errorf("trim conventions:\n%s", conv)
	}
	c = contract.Contract{Verb: "Ping", Object: "Thing.Set"}
	conv, _ = Lang{}.Conventions(c)
	if !strings.Contains(conv, "pub fn run() -> Result<(), BurrowError>") {
		t.Errorf("empty conventions:\n%s", conv)
	}
}

func TestRustSpec(t *testing.T) {
	l := Lang{}
	if l.Name() != "rust" || l.BodyFile() != "body.rs" {
		t.Fatalf("got %q %q", l.Name(), l.BodyFile())
	}
	got := l.Spec()
	wantScript := "rustc --edition 2021 -C opt-level=1 -C debuginfo=0 -C panic=unwind -o /tmp/h main.rs || exit 97; exec /tmp/h"
	if got.Image != "localhost/burrow-rust:1" || got.Script != wantScript ||
		strings.Join(got.Env, ",") != "TMPDIR=/tmp" ||
		got.Timeout != 180*time.Second || got.Memory != "768m" || got.TmpfsSize != "256m" {
		t.Fatalf("got %+v", got)
	}
	p, err := l.Generate(trimContract(t), readBody(t, "trim/body.rs.txt"))
	if err != nil {
		t.Fatal(err)
	}
	r := sandbox.Runner{Podman: filepath.Join(t.TempDir(), "no-such-podman")}
	_, err = r.RunSpec(context.Background(), got, p, nil)
	if err == nil || strings.Contains(err.Error(), "invalid run spec") || strings.Contains(err.Error(), "invalid project file name") {
		t.Fatalf("spec or project files rejected by the sandbox: %v", err)
	}
}
