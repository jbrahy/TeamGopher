package verify

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/TeamGopher/burrow/plugin"
	"github.com/TeamGopher/burrow/plugin/jscode"
	"github.com/TeamGopher/burrow/sandbox"
	"github.com/TeamGopher/burrow/vector"
)

// jsLibraryPaths are verified library functions with hand-written JavaScript bodies under
// examples/javascript/<path>/ (body.js.txt passes, body_buggy.js.txt is a wrong version).
// The contract, vectors and Go reference are read from library/<path> and never written.
// The helpers shared with the TypeScript tests are in e2e_typescript_test.go.
var jsLibraryPaths = []string{"text/words/count", "list/strings/dedupe", "semver/version/compare"}

func readJSFixture(t *testing.T, path, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(examplesDir(), "javascript", filepath.FromSlash(path), name))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// jsBox runs a JavaScript body for library/<path> through the real sandbox with the
// javascript image. With raw set, the body bypasses the Go lint (the project is generated
// from the passing fixture and body.js is replaced), so the container stages are what is
// tested; script, when not empty, replaces the plug-in script.
func jsBox(t *testing.T, path string, body []byte, raw bool, script string) (vector.Suite, []plugin.Result, error, time.Duration) {
	t.Helper()
	needSandbox(t)
	c, suite, _ := loadLibrary(t, path)
	gen := body
	if raw {
		gen = readJSFixture(t, path, "body.js.txt")
	}
	proj, err := jscode.Lang{}.Generate(c, gen)
	if err != nil {
		t.Fatal(err)
	}
	proj.Files["body.js"] = body
	spec := jscode.Lang{}.Spec()
	if script != "" {
		spec.Script = script
	}
	results, err, d := boxRun(t, spec, proj, suite)
	return suite, results, err, d
}

// Proof of the plug-in: each hand-written body passes every vector of a verified library
// function in the real sandbox and reproduces the behavior hash of the Go reference, and a
// deliberately wrong version passes the lint and the JavaScript check but fails at least one vector.
func TestEndToEndLangJavaScriptLibrary(t *testing.T) {
	for _, path := range jsLibraryPaths {
		t.Run(path, func(t *testing.T) {
			want := goReferenceHash(t, path)
			var times []time.Duration
			n := 0
			for i := 0; i < 2; i++ {
				suite, results, err, d := jsBox(t, path, readJSFixture(t, path, "body.js.txt"), false, "")
				n = len(suite)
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
				if hash != want {
					t.Fatalf("behavior hash %s, Go reference %s", hash, want)
				}
			}
			t.Logf("javascript %s: %d vectors pass, behavior hash %s matches Go; wall times (run 1 is cold): %v", path, n, want[:12], times)

			suite, results, err, _ := jsBox(t, path, readJSFixture(t, path, "body_buggy.js.txt"), false, "")
			if err != nil {
				t.Fatalf("buggy body must build and run, got %v", err)
			}
			_, fails, err := evaluate(suite, results)
			if err != nil {
				t.Fatal(err)
			}
			if len(fails) == 0 {
				t.Fatal("buggy body passed every vector")
			}
			t.Logf("javascript %s buggy body fails %d of %d vectors, first: %s", path, len(fails), len(suite), fails[0].Name)
		})
	}
	noLeftoverContainers(t)
}

// A body that prints a forged results document, at load time and in run: console output is
// bound to stderr before the body loads, so the genuine document is the only thing on stdout.
func TestEndToEndLangJavaScriptPrintingBodyDoesNotCorruptResults(t *testing.T) {
	path := "list/strings/dedupe"
	base := string(readJSFixture(t, path, "body.js.txt"))
	forged := `console.log('{"nonce":"forged","results":[{"output":[[]]}]}');` + "\n" + base
	changed := strings.Replace(forged, "  const seen", "  console.log(\"noise in run\");\n  const seen", 1)
	if changed == forged {
		t.Fatal("fixture changed: the print-in-run insertion point is gone")
	}
	suite, results, err, _ := jsBox(t, path, []byte(changed), false, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, fails, err := evaluate(suite, results); err != nil || len(fails) != 0 {
		t.Fatalf("fails %+v err %v", fails, err)
	}
}

func TestEndToEndLangJavaScriptRejectsBrokenBodies(t *testing.T) {
	path := "text/words/count"
	base := string(readJSFixture(t, path, "body.js.txt"))
	for _, tc := range []struct {
		name, body string
		compile    bool
		want       string
	}{
		{"syntax error", "export function run(text) {\n  return (1;\n}\n", true, "body.js"},
		{"type error", "export function run(text) {\n  return String(text);\n}\n", true, "TS2322"},
		{"type annotation", "export function run(text: string): number {\n  return 1;\n}\n", true, "body.js"},
		{"lint", "export function run(text) {\n  return \\u0044eno.pid;\n}\n", true, "name not allowed: Deno"},
		{"lint ignored", "// deno-lint-ignore-file\nexport function run(text) {\n  return Date.now();\n}\n", true, "directive not allowed"},
		{"silent (dies at load)", "throw new Error(\"no results for you\");\n" + base, false, "harness exit 2"},
	} {
		_, _, err, _ := jsBox(t, path, []byte(tc.body), true, "")
		if err == nil {
			t.Fatalf("%s: no error", tc.name)
		}
		if tc.compile != errors.Is(err, sandbox.ErrCompile) {
			t.Errorf("%s: err = %v, compile error = %v, want %v", tc.name, err, errors.Is(err, sandbox.ErrCompile), tc.compile)
		}
		if !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want substring %q", tc.name, err, tc.want)
		}
	}
	noLeftoverContainers(t)
}

// jsHarnessOnly is the plug-in run command without the lint and type-check stages.
func jsHarnessOnly() string {
	s := jscode.Lang{}.Spec().Script
	return s[strings.LastIndex(s, "exec deno run"):]
}

// Run without the lint stages (the test-only path), a hostile body in the real sandbox still
// finds no clock, randomness, host access or code generation.
func TestEndToEndLangJavaScriptHarnessHardening(t *testing.T) {
	path := "text/words/count"
	raw := `const g = globalThis;
export function run(text) {
  const probes = {
    deno: () => g.Deno,
    date: () => g.Date,
    perf: () => g.performance,
    crypto: () => g.crypto,
    fetch: () => g.fetch,
    temporal: () => g.Temporal,
    intl: () => g.Intl,
  };
  const f = probes[text];
  if (f) {
    return f() === undefined ? 0 : 1;
  }
  if (text === "random") {
    return Math.random();
  }
  if (text === "codegen") {
    return [].constructor.constructor("return 7")();
  }
  return -1;
}
`
	needSandbox(t)
	c, _, _ := loadLibrary(t, path)
	proj, err := jscode.Lang{}.Generate(c, readJSFixture(t, path, "body.js.txt"))
	if err != nil {
		t.Fatal(err)
	}
	proj.Files["body.js"] = []byte(raw)
	spec := jscode.Lang{}.Spec()
	spec.Script = jsHarnessOnly()
	var suite vector.Suite
	for _, n := range []string{"deno", "date", "perf", "crypto", "fetch", "temporal", "intl", "random", "codegen"} {
		suite = append(suite, vector.Vector{Name: n, Input: []json.RawMessage{json.RawMessage(`"` + n + `"`)}})
	}
	results, err, _ := boxRun(t, spec, proj, suite)
	if err != nil {
		t.Fatal(err)
	}
	for i, r := range results[:7] {
		if r.Error != "" || len(r.Output) != 1 || string(r.Output[0]) != "0" {
			t.Errorf("%s: reachable in the sandbox: %+v", suite[i].Name, r)
		}
	}
	if !strings.Contains(results[7].Error, "Math.random is not available") {
		t.Errorf("random: %+v", results[7])
	}
	if !strings.Contains(results[8].Error, "Code generation from strings disallowed") {
		t.Errorf("codegen: %+v", results[8])
	}
}

// jsProbe runs arbitrary JavaScript (not the generated harness, so neither the lint nor the
// harness hardening applies) in the javascript image with the plug-in's real run settings,
// granting the deno permissions in perms so that the container limits are what is tested.
func jsProbe(t *testing.T, timeout time.Duration, perms, src string) (string, error) {
	t.Helper()
	needSandbox(t)
	spec := jscode.Lang{}.Spec()
	spec.Script = "exec deno run -q --no-prompt --no-config --no-lock " + perms + " probe.js"
	p := plugin.Project{Files: map[string][]byte{"probe.js": []byte(src)}}
	out, err := sandbox.Runner{Timeout: timeout}.RunSpec(context.Background(), spec, p, nil)
	return string(out), err
}

func TestEndToEndLangJavaScriptNoNetwork(t *testing.T) {
	out, err := jsProbe(t, 40*time.Second, "--allow-net", `for (const host of ["1.1.1.1", "169.254.169.254"]) {
  try {
    const c = await Deno.connect({ hostname: host, port: 80 });
    c.close();
    console.log("connected", host);
  } catch {
    console.log("blocked", host);
  }
}
`)
	if err != nil || out != "blocked 1.1.1.1\nblocked 169.254.169.254\n" {
		t.Fatalf("out %q err %v", out, err)
	}
}

// Without --allow-net the harness's own run has no network permission at all.
func TestEndToEndLangJavaScriptNoNetPermission(t *testing.T) {
	out, err := jsProbe(t, 40*time.Second, "", `try {
  await fetch("http://1.1.1.1/");
  console.log("fetched");
} catch (e) {
  console.log(e instanceof Deno.errors.NotCapable || e instanceof Deno.errors.PermissionDenied ? "denied" : "other " + e);
}
`)
	if err != nil || out != "denied\n" {
		t.Fatalf("out %q err %v", out, err)
	}
}

func TestEndToEndLangJavaScriptReadOnlyRoot(t *testing.T) {
	out, err := jsProbe(t, 40*time.Second, "--allow-all", `const mounts = Deno.readTextFileSync("/proc/mounts").split("\n");
for (const l of mounts) {
  const f = l.split(" ");
  if (f[1] === "/") console.log("root ro", f[3].split(",").includes("ro"));
}
for (const p of ["/etc/x", "/usr/x", "/work/x", "/x"]) {
  try {
    Deno.writeTextFileSync(p, "x");
    console.log("wrote", p);
  } catch {
    console.log("denied", p);
  }
}
Deno.writeTextFileSync("/tmp/ok", "x");
console.log("tmp writable");
`)
	want := "root ro true\ndenied /etc/x\ndenied /usr/x\ndenied /work/x\ndenied /x\ntmp writable\n"
	if err != nil || out != want {
		t.Fatalf("out %q err %v, want %q", out, err, want)
	}
}

func TestEndToEndLangJavaScriptMemoryHogKilled(t *testing.T) {
	out, err := jsProbe(t, 40*time.Second, "--v8-flags=--max-old-space-size=4096", `const parts = [];
for (let i = 0; i < 64; i++) {
  const b = new Uint8Array(32 << 20);
  for (let j = 0; j < b.length; j += 4096) b[j] = 1;
  parts.push(b);
}
console.log("survived", parts.length);
`)
	if err == nil || strings.Contains(out, "survived") {
		t.Fatalf("memory hog survived: out %q err %v", out, err)
	}
	noLeftoverContainers(t)
}

func TestEndToEndLangJavaScriptForkBombContained(t *testing.T) {
	out, err := jsProbe(t, 60*time.Second, "--allow-run", `let failed = 0;
const kids = [];
for (let i = 0; i < 1000; i++) {
  try {
    kids.push(new Deno.Command("sleep", { args: ["3"] }).spawn());
  } catch {
    failed++;
  }
}
console.log("limited", failed > 0);
`)
	// Either the probe sees spawns fail, or the pids limit leaves deno itself unable to start a
	// thread and it exits; both mean the limit stopped the bomb.
	stopped := err != nil && strings.Contains(err.Error(), "unable to create worker threads")
	if !stopped && (err != nil || out != "limited true\n") {
		t.Fatalf("out %q err %v", out, err)
	}
	noLeftoverContainers(t)
}

// A body that never returns is cut off by the run timeout.
func TestEndToEndLangJavaScriptTimeout(t *testing.T) {
	needSandbox(t)
	path := "text/words/count"
	c, suite, _ := loadLibrary(t, path)
	proj, err := jscode.Lang{}.Generate(c, []byte("export function run(text) {\n  let n = text.length;\n  while (n >= 0) {\n    n = (n + 1) % 7;\n  }\n  return n;\n}\n"))
	if err != nil {
		t.Fatal(err)
	}
	nonce, err := newNonce()
	if err != nil {
		t.Fatal(err)
	}
	stdin, err := buildStdin(nonce, suite[:1])
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	_, err = sandbox.Runner{Timeout: 10 * time.Second}.RunSpec(context.Background(), jscode.Lang{}.Spec(), proj, stdin)
	if !errors.Is(err, sandbox.ErrTimeout) {
		t.Fatalf("err %v, want ErrTimeout", err)
	}
	if d := time.Since(start); d > 45*time.Second {
		t.Fatalf("timeout took %v", d)
	}
	noLeftoverContainers(t)
}

// TestEndToEndLangJavaScriptPeakMemory logs the container's peak memory over the full
// pipeline (directive scan, lint, type check, harness) for the largest proof body.
func TestEndToEndLangJavaScriptPeakMemory(t *testing.T) {
	needSandbox(t)
	path := "semver/version/compare"
	c, _, _ := loadLibrary(t, path)
	proj, err := jscode.Lang{}.Generate(c, readJSFixture(t, path, "body.js.txt"))
	if err != nil {
		t.Fatal(err)
	}
	spec := jscode.Lang{}.Spec()
	if !strings.Contains(spec.Script, "exec deno run") {
		t.Fatal("javascript spec script changed: update this test")
	}
	spec.Script = strings.Replace(spec.Script, "exec deno run", "deno run", 1) + " </dev/null >/dev/null 2>&1; cat /sys/fs/cgroup/memory.peak"
	start := time.Now()
	out, err := sandbox.Runner{}.RunSpec(context.Background(), spec, proj, nil)
	var peak int64
	fmt.Sscanf(strings.TrimSpace(string(out)), "%d", &peak)
	t.Logf("javascript lint+check+run: %v peak memory %.1f MiB (limit %s) err %v", time.Since(start), float64(peak)/(1<<20), spec.Memory, err)
	if err != nil || peak == 0 {
		t.Fatalf("err %v out %q", err, out)
	}
}
