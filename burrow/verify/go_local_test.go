package verify

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/TeamGopher/burrow/contract"
	"github.com/TeamGopher/burrow/plugin"
	"github.com/TeamGopher/burrow/plugin/gocode"
	"github.com/TeamGopher/burrow/vector"
)

// runLocalGo generates the Go project for an example body, builds and runs it
// with the laptop's go toolchain and returns the suite and results. It runs only
// the hand-written bodies under examples/, never untrusted code. Skips without go.
func runLocalGo(t *testing.T, dir string, body []byte) (vector.Suite, []plugin.Result) {
	t.Helper()
	if testing.Short() {
		t.Skip("short mode")
	}
	goBin, err := exec.LookPath("go")
	if err != nil {
		t.Skip("go not found")
	}
	ex := filepath.Join(examplesDir(), dir)
	raw, err := os.ReadFile(filepath.Join(ex, "contract.json"))
	if err != nil {
		t.Fatal(err)
	}
	var c contract.Contract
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
	proj, err := gocode.Lang{}.Generate(c, body)
	if err != nil {
		t.Fatal(err)
	}
	work := t.TempDir()
	for n, b := range proj.Files {
		if err := os.WriteFile(filepath.Join(work, n), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	env := append(os.Environ(), "GOFLAGS=-mod=mod", "GOPROXY=off", "CGO_ENABLED=0")
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	exe := filepath.Join(t.TempDir(), "h")
	build := exec.CommandContext(ctx, goBin, "build", "-o", exe, ".")
	build.Dir, build.Env = work, env
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	stdin, err := buildStdin("local-nonce", suite)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(ctx, exe)
	cmd.Dir, cmd.Env = work, env
	cmd.Stdin = bytes.NewReader(stdin)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			t.Fatalf("harness exit %d: %s", ee.ExitCode(), stderr.String())
		}
		t.Fatal(err)
	}
	results, err := plugin.ParseResults(stdout.Bytes(), "local-nonce")
	if err != nil {
		t.Fatal(err)
	}
	return suite, results
}

// TestGoGeneratedExamplesPassLocally runs the hand-written slugify and clamp
// bodies against every example vector with the local go toolchain.
func TestGoGeneratedExamplesPassLocally(t *testing.T) {
	for _, dir := range []string{"slugify", "clamp"} {
		t.Run(dir, func(t *testing.T) {
			body, err := os.ReadFile(filepath.Join(examplesDir(), dir, "body.go.txt"))
			if err != nil {
				t.Fatal(err)
			}
			suite, results := runLocalGo(t, dir, body)
			_, fails, err := evaluate(suite, results)
			if err != nil {
				t.Fatal(err)
			}
			if len(fails) != 0 {
				t.Fatalf("failing vectors: %+v", fails)
			}
		})
	}
}
