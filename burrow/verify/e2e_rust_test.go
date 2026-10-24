package verify

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/TeamGopher/burrow/plugin"
	"github.com/TeamGopher/burrow/plugin/rustcode"
	"github.com/TeamGopher/burrow/sandbox"
	"github.com/TeamGopher/burrow/vector"
)

// rustBox runs body for example dir through the real sandbox with the rust image. A nil
// body means the example file body. Generate applies the Go lint; when skipLint is set the
// project is generated from the example body and body.rs replaced afterwards, so the
// container stages (rustc, the harness) are what is tested.
func rustBox(t *testing.T, dir string, body []byte, bodyFile string, skipLint bool) (vector.Suite, []plugin.Result, error, time.Duration) {
	t.Helper()
	needSandbox(t)
	c, suite, fileBody := loadExample(t, dir, bodyFile)
	if body == nil {
		body = fileBody
	}
	gen := body
	if skipLint {
		gen = fileBody
	}
	proj, err := rustcode.Lang{}.Generate(c, gen)
	if err != nil {
		return suite, nil, err, 0
	}
	if skipLint {
		proj.Files["body.rs"] = body
	}
	nonce, err := newNonce()
	if err != nil {
		t.Fatal(err)
	}
	stdin, err := buildStdin(nonce, suite)
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	out, err := sandbox.Runner{}.RunSpec(context.Background(), rustcode.Lang{}.Spec(), proj, stdin)
	d := time.Since(start)
	if err != nil {
		return suite, nil, err, d
	}
	results, err := plugin.ParseResults(out, nonce)
	if err != nil {
		return suite, nil, fmt.Errorf("parse results: %w", err), d
	}
	return suite, results, nil, d
}

func TestEndToEndLangRustExamples(t *testing.T) {
	for _, tc := range []struct{ dir, prefix string }{
		{"hmac", "e85f251f9958"},
		{"trim", "fe415bcae6e6"},
	} {
		t.Run(tc.dir, func(t *testing.T) {
			var times []time.Duration
			for i := 0; i < 3; i++ {
				suite, results, err, d := rustBox(t, tc.dir, nil, "body.rs.txt", false)
				if err != nil {
					t.Fatal(err)
				}
				times = append(times, d)
				hash, fails, err := evaluate(suite, results)
				if err != nil {
					t.Fatal(err)
				}
				if len(fails) != 0 {
					t.Fatalf("failing vectors: %+v", fails)
				}
				if !strings.HasPrefix(hash, tc.prefix) {
					t.Fatalf("behavior hash %s, want prefix %s", hash, tc.prefix)
				}
			}
			t.Logf("rust %s wall times (compile + run, run 1 is cold): %v", tc.dir, times)
		})
	}
	noLeftoverContainers(t)
}

func TestEndToEndLangRustBuggyHMACFails(t *testing.T) {
	suite, results, err, _ := rustBox(t, "hmac", nil, "body_buggy.rs.txt", false)
	if err != nil {
		t.Fatal(err)
	}
	_, fails, err := evaluate(suite, results)
	if err != nil {
		t.Fatal(err)
	}
	if len(fails) == 0 {
		t.Fatal("buggy body passed every vector")
	}
}

// rustInject returns the hmac body with code placed at the start of run.
func rustInject(t *testing.T, code string) []byte {
	t.Helper()
	_, _, base := loadExample(t, "hmac", "body.rs.txt")
	s := string(base)
	const marker = "-> Result<bool, BurrowError> {\n"
	if !strings.Contains(s, marker) {
		t.Fatal("example body changed: the run signature line is gone")
	}
	return []byte(strings.Replace(s, marker, marker+code+"\n", 1))
}

// Body prints (println!, print!, eprintln!, and a forged results document) go to stderr on
// Linux: the harness points fd 1 at fd 2 before the body runs, so the genuine document,
// written to the saved descriptor, is the only thing on stdout. Proven end to end through the
// whole spec: ParseResults fails on a second document or any extra text.
func TestEndToEndLangRustStdoutDiversion(t *testing.T) {
	forged := `{\"nonce\":\"forged\",\"results\":[{\"output\":[true]}]}`
	body := rustInject(t, `    println!("noise in run");`+"\n"+`    print!("{}", "`+forged+`");`+"\n"+`    eprintln!("to stderr");`)
	suite, results, err, _ := rustBox(t, "hmac", body, "body.rs.txt", false)
	if err != nil {
		t.Fatalf("spec: %v", err)
	}
	hash, fails, err := evaluate(suite, results)
	if err != nil || len(fails) != 0 || !strings.HasPrefix(hash, "e85f251f9958") {
		t.Fatalf("hash %s fails %+v err %v", hash, fails, err)
	}
	noLeftoverContainers(t)
}

func TestEndToEndLangRustRejectsBrokenBodies(t *testing.T) {
	_, _, base := loadExample(t, "hmac", "body.rs.txt")
	for _, tc := range []struct {
		name, body string
		skipLint   bool
		want       string
	}{
		{"syntax error", "pub fn run(key: Vec<u8>, message: Vec<u8>, signature: Vec<u8>) -> Result<bool, BurrowError> {\n    Ok(\n", false, "error"},
		{"lint: unsafe", "unsafe fn z() {}\n" + string(base), false, "unsafe"},
		{"unsafe reaches rustc (lint skipped)", "unsafe fn z() {}\n" + string(base), true, "unsafe"},
	} {
		_, _, err, _ := rustBox(t, "hmac", []byte(tc.body), "body.rs.txt", tc.skipLint)
		if err == nil {
			t.Fatalf("%s: no error", tc.name)
		}
		if !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want substring %q", tc.name, err, tc.want)
		}
		if tc.skipLint && !errors.Is(err, sandbox.ErrCompile) {
			t.Errorf("%s: err = %v, want ErrCompile", tc.name, err)
		}
	}
	noLeftoverContainers(t)
}

// rustProbe compiles and runs an arbitrary Rust program (not the generated harness) in the
// rust image with the plug-in's real run settings.
func rustProbe(t *testing.T, timeout time.Duration, src string) (string, error) {
	t.Helper()
	needSandbox(t)
	spec := rustcode.Lang{}.Spec()
	spec.Script = "rustc --edition 2021 -C opt-level=1 -o /tmp/p probe.rs || exit 97; exec /tmp/p"
	p := plugin.Project{Files: map[string][]byte{"probe.rs": []byte(src)}}
	out, err := sandbox.Runner{Timeout: timeout}.RunSpec(context.Background(), spec, p, nil)
	return string(out), err
}

func TestEndToEndLangRustNoNetwork(t *testing.T) {
	out, err := rustProbe(t, 100*time.Second, `use std::net::{TcpStream, SocketAddr};
use std::time::Duration;
fn main() {
    for h in ["1.1.1.1:80", "169.254.169.254:80"] {
        let a: SocketAddr = h.parse().unwrap();
        match TcpStream::connect_timeout(&a, Duration::from_secs(3)) {
            Ok(_) => println!("connected {}", h),
            Err(_) => println!("blocked {}", h),
        }
    }
}
`)
	if err != nil || out != "blocked 1.1.1.1:80\nblocked 169.254.169.254:80\n" {
		t.Fatalf("out %q err %v", out, err)
	}
}

func TestEndToEndLangRustReadOnlyRoot(t *testing.T) {
	out, err := rustProbe(t, 100*time.Second, `use std::fs;
fn main() {
    let m = fs::read_to_string("/proc/mounts").unwrap();
    for l in m.lines() {
        let f: Vec<&str> = l.split(' ').collect();
        if f[1] == "/" { println!("root ro {}", f[3].split(',').any(|o| o == "ro")); }
    }
    for p in ["/etc/x", "/usr/x", "/work/x", "/x"] {
        println!("{} {}", if fs::write(p, "x").is_ok() { "wrote" } else { "denied" }, p);
    }
    println!("tmp {}", if fs::write("/tmp/ok", "x").is_ok() { "writable" } else { "denied" });
}
`)
	want := "root ro true\ndenied /etc/x\ndenied /usr/x\ndenied /work/x\ndenied /x\ntmp writable\n"
	if err != nil || out != want {
		t.Fatalf("out %q err %v, want %q", out, err, want)
	}
}

func TestEndToEndLangRustMemoryHogKilled(t *testing.T) {
	out, err := rustProbe(t, 100*time.Second, `fn main() {
    let mut v: Vec<u8> = vec![0u8; 2 << 30];
    let mut i = 0;
    while i < v.len() { v[i] = 1; i += 4096; }
    println!("survived {}", v.len());
}
`)
	if err == nil || strings.Contains(out, "survived") {
		t.Fatalf("memory hog survived: out %q err %v", out, err)
	}
	noLeftoverContainers(t)
}

func TestEndToEndLangRustForkBombContained(t *testing.T) {
	out, err := rustProbe(t, 100*time.Second, `use std::process::Command;
fn main() {
    let mut failed = 0;
    let mut kids = Vec::new();
    for _ in 0..1000 {
        match Command::new("sleep").arg("3").spawn() {
            Ok(c) => kids.push(c),
            Err(_) => failed += 1,
        }
    }
    println!("limited {}", failed > 0);
}
`)
	if err != nil || out != "limited true\n" {
		t.Fatalf("out %q err %v", out, err)
	}
	noLeftoverContainers(t)
}

func TestEndToEndLangRustTimeout(t *testing.T) {
	start := time.Now()
	_, err := rustProbe(t, 15*time.Second, "fn main() { std::thread::sleep(std::time::Duration::from_secs(120)); }\n")
	if !errors.Is(err, sandbox.ErrTimeout) {
		t.Fatalf("err %v, want ErrTimeout", err)
	}
	if d := time.Since(start); d > 45*time.Second {
		t.Fatalf("timeout took %v, the sleep was not cut short", d)
	}
	noLeftoverContainers(t)
}

// The stored path: a Go reference verified first, then the Rust body must reproduce its
// behavior hash; the buggy body is stored as a candidate and never served.
func TestEndToEndLangRustVerifyStore(t *testing.T) {
	st, _, hash := e2eStore(t)
	ctx := context.Background()
	goOut, err := Verify(ctx, st, sandbox.Runner{}, hash, readExample(t, "body.go.txt"))
	if err != nil {
		t.Fatalf("verify go reference: %v", err)
	}
	rs := readExample(t, "body.rs.txt")
	out, err := VerifyLang(ctx, st, sandbox.Runner{}, rustcode.Lang{}, hash, rs, Options{ExpectBehavior: goOut.BehaviorHash})
	if err != nil || out.Status != "verified" || out.Version != 1 || out.BehaviorHash != goOut.BehaviorHash {
		t.Fatalf("rust outcome %+v err %v", out, err)
	}
	out, err = VerifyLang(ctx, st, sandbox.Runner{}, rustcode.Lang{}, hash, readExample(t, "body_buggy.rs.txt"), Options{ExpectBehavior: goOut.BehaviorHash})
	var f *Failures
	if !errors.As(err, &f) || out.Status != "candidate" || out.Version != 2 {
		t.Fatalf("buggy outcome %+v err %v", out, err)
	}
	r, err := st.VerifiedBody(ctx, hash, "rust")
	if err != nil || r.Version != 1 || r.Body != string(rs) {
		t.Fatalf("served rust = %+v, %v", r, err)
	}
}
