package verify

import (
	"bytes"
	"context"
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
	"github.com/TeamGopher/burrow/plugin/rustcode"
	"github.com/TeamGopher/burrow/vector"
)

// runLocalRust generates the Rust project for an example, compiles it with the
// laptop's rustc using the flags of the sandbox spec, and runs the binary. It
// runs only the hand-written bodies under examples/, never untrusted code.
// Skips without rustc.
func runLocalRust(t *testing.T, dir, bodyFile string) (vector.Suite, []plugin.Result) {
	t.Helper()
	if testing.Short() {
		t.Skip("short mode")
	}
	rustc, err := exec.LookPath("rustc")
	if err != nil {
		if _, serr := os.Stat("/opt/homebrew/bin/rustc"); serr != nil {
			t.Skip("rustc not found")
		}
		rustc = "/opt/homebrew/bin/rustc"
	}
	ex := filepath.Join(examplesDir(), dir)
	body, err := os.ReadFile(filepath.Join(ex, bodyFile))
	if err != nil {
		t.Fatal(err)
	}
	var c contract.Contract
	raw, err := os.ReadFile(filepath.Join(ex, "contract.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &c); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(filepath.Join(ex, "vectors.json"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	suite, err := vector.Load(f)
	if err != nil {
		t.Fatal(err)
	}
	proj, err := rustcode.Lang{}.Generate(c, body)
	if err != nil {
		t.Fatal(err)
	}
	work := t.TempDir()
	for n, b := range proj.Files {
		if err := os.WriteFile(filepath.Join(work, n), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	stdin, err := buildStdin("local-nonce", suite)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 180*time.Second)
	defer cancel()
	bin := filepath.Join(work, "h")
	build := exec.CommandContext(ctx, rustc, "--edition", "2021", "-C", "opt-level=1", "-C", "debuginfo=0", "-C", "panic=unwind", "-o", bin, "main.rs")
	build.Dir = work
	build.Env = append(os.Environ(), "TMPDIR="+work)
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("rustc: %v\n%s", err, out)
	}
	cmd := exec.CommandContext(ctx, bin)
	cmd.Dir = work
	cmd.Env = []string{"HOME=" + work}
	cmd.Stdin = bytes.NewReader(stdin)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			t.Fatalf("run: exit %d: %s", ee.ExitCode(), stderr.String())
		}
		t.Fatal(err)
	}
	results, err := plugin.ParseResults(stdout.Bytes(), "local-nonce")
	if err != nil {
		t.Fatal(err)
	}
	return suite, results
}

// TestRustExamplesMatchGoBehavior is the cross-language acceptance test: the
// hand-written Rust bodies pass every example vector and hash to the same
// behavior hash as the Go reference.
func TestRustExamplesMatchGoBehavior(t *testing.T) {
	for _, tc := range []struct{ dir, prefix string }{
		{"hmac", "e85f251f9958"},
		{"trim", "fe415bcae6e6"},
	} {
		t.Run(tc.dir, func(t *testing.T) {
			suite, results := runLocalRust(t, tc.dir, "body.rs.txt")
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
		})
	}
}

func TestRustBuggyHMACFails(t *testing.T) {
	suite, results := runLocalRust(t, "hmac", "body_buggy.rs.txt")
	_, fails, err := evaluate(suite, results)
	if err != nil {
		t.Fatal(err)
	}
	if len(fails) == 0 {
		t.Fatal("buggy body passed every vector")
	}
}

// TestRustFloatOutputCanonicalMatchesGo: an integral float64 of 1e21 or more
// must reach verify.canonical in the same form Go's encoder gives it, or the
// Rust body could never match an expected value such as 1e+23.
func TestRustFloatOutputCanonicalMatchesGo(t *testing.T) {
	rustc, err := exec.LookPath("rustc")
	if err != nil {
		if _, serr := os.Stat("/opt/homebrew/bin/rustc"); serr != nil || testing.Short() {
			t.Skip("rustc not found or short mode")
		}
		rustc = "/opt/homebrew/bin/rustc"
	}
	c := contract.Contract{Verb: "Echo", Object: "Value.Set",
		Inputs: []contract.Param{{Name: "x", Type: "float64"}}, Outputs: []string{"float64"}}
	proj, err := rustcode.Lang{}.Generate(c, []byte("pub fn run(x: f64) -> Result<f64, BurrowError> { Ok(x) }\n"))
	if err != nil {
		t.Fatal(err)
	}
	work := t.TempDir()
	for n, b := range proj.Files {
		if err := os.WriteFile(filepath.Join(work, n), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	bin := filepath.Join(work, "h")
	build := exec.Command(rustc, "--edition", "2021", "-C", "opt-level=1", "-C", "debuginfo=0", "-C", "panic=unwind", "-o", bin, "main.rs")
	build.Dir = work
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("rustc: %v\n%s", err, out)
	}
	inputs := []float64{1e23, 1e21, 1e22, 1e20, 123456789012345678, 2e-7, 0.1, 1.5, 1000, -1e23, 5e-324, 1.7976931348623157e308}
	var vs []string
	for _, f := range inputs {
		b, _ := json.Marshal(f)
		vs = append(vs, `{"input":[`+string(b)+`]}`)
	}
	cmd := exec.Command(bin)
	cmd.Dir = work
	cmd.Stdin = strings.NewReader(`{"nonce":"n","vectors":[` + strings.Join(vs, ",") + `]}`)
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	rs, err := plugin.ParseResults(stdout.Bytes(), "n")
	if err != nil || len(rs) != len(inputs) {
		t.Fatalf("results: %v %d", err, len(rs))
	}
	for i, f := range inputs {
		goForm, _ := json.Marshal(f)
		want, err := Canonical(goForm)
		if err != nil {
			t.Fatal(err)
		}
		got, err := Canonical(rs[i].Output[0])
		if err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Errorf("%v: rust %s canonicalizes to %s, go %s to %s", f, rs[i].Output[0], got, goForm, want)
		}
	}
}
