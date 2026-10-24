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
	"github.com/TeamGopher/burrow/plugin/pycode"
	"github.com/TeamGopher/burrow/vector"
)

// runLocalPython generates the Python project for an example, runs its check and
// harness with the laptop's python3 (3.11 or newer) and returns the results. It runs
// only the hand-written bodies under examples/, never untrusted code. Skips without python3.
func runLocalPython(t *testing.T, dir, bodyFile string) (vector.Suite, []plugin.Result) {
	t.Helper()
	if testing.Short() {
		t.Skip("short mode")
	}
	py, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 not found")
	}
	if exec.Command(py, "-c", "import sys; sys.exit(0 if sys.version_info >= (3, 11) else 1)").Run() != nil {
		t.Skip("python3 older than 3.11")
	}
	ex := filepath.Join("..", "examples", dir)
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
	body, err := os.ReadFile(filepath.Join(ex, bodyFile))
	if err != nil {
		t.Fatal(err)
	}
	proj, err := pycode.Lang{}.Generate(c, body)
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
	run := func(stdin []byte, args ...string) []byte {
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, py, append([]string{"-B", "-s"}, args...)...)
		cmd.Dir = work
		cmd.Env = []string{"PYTHONHASHSEED=0", "PYTHONDONTWRITEBYTECODE=1", "PYTHONIOENCODING=utf-8", "HOME=" + work}
		cmd.Stdin = bytes.NewReader(stdin)
		var stdout, stderr bytes.Buffer
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
		if err := cmd.Run(); err != nil {
			var ee *exec.ExitError
			if errors.As(err, &ee) {
				t.Fatalf("python %v: exit %d: %s", args, ee.ExitCode(), stderr.String())
			}
			t.Fatal(err)
		}
		return stdout.Bytes()
	}
	run(nil, "check.py")
	results, err := plugin.ParseResults(run(stdin, "-P", "harness.py"), "local-nonce")
	if err != nil {
		t.Fatal(err)
	}
	return suite, results
}

// TestPythonExamplesMatchGoBehavior is the cross-language acceptance test: the
// hand-written Python bodies pass every example vector and hash to the same
// behavior hash as the Go reference.
func TestPythonExamplesMatchGoBehavior(t *testing.T) {
	for _, tc := range []struct{ dir, prefix string }{
		{"hmac", "e85f251f9958"},
		{"trim", "fe415bcae6e6"},
	} {
		t.Run(tc.dir, func(t *testing.T) {
			suite, results := runLocalPython(t, tc.dir, "body.py.txt")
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

func TestPythonBuggyHMACFails(t *testing.T) {
	suite, results := runLocalPython(t, "hmac", "body_buggy.py.txt")
	_, fails, err := evaluate(suite, results)
	if err != nil {
		t.Fatal(err)
	}
	if len(fails) == 0 {
		t.Fatal("buggy body passed every vector")
	}
}
