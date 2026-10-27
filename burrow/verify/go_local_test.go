package verify

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/TeamGopher/burrow/contract"
	"github.com/TeamGopher/burrow/plugin"
	"github.com/TeamGopher/burrow/plugin/gocode"
	"github.com/TeamGopher/burrow/vector"
)

// goModDirective returns the version of the go directive in a go.mod, or "".
func goModDirective(mod []byte) string {
	for _, line := range strings.Split(string(mod), "\n") {
		f := strings.Fields(line)
		if len(f) == 2 && f[0] == "go" {
			return f[1]
		}
	}
	return ""
}

// goVersionParts reads the leading numeric fields of a version such as
// "go1.26.8", "1.27" or "go1.27rc1" (a pre-release suffix is ignored).
func goVersionParts(v string) ([]int, bool) {
	v = strings.TrimPrefix(v, "go")
	var parts []int
	for _, p := range strings.Split(v, ".") {
		end := 0
		for end < len(p) && p[end] >= '0' && p[end] <= '9' {
			end++
		}
		if end == 0 {
			break
		}
		n, _ := strconv.Atoi(p[:end])
		parts = append(parts, n)
		if end < len(p) {
			break
		}
	}
	return parts, len(parts) >= 2
}

// goOlderThan reports whether toolchain version have (GOVERSION) is older than
// want (a go.mod directive). ok is false when either cannot be parsed.
func goOlderThan(have, want string) (older, ok bool) {
	h, hok := goVersionParts(have)
	w, wok := goVersionParts(want)
	if !hok || !wok {
		return false, false
	}
	for i := 0; i < 3; i++ {
		var a, b int
		if i < len(h) {
			a = h[i]
		}
		if i < len(w) {
			b = w[i]
		}
		if a != b {
			return a < b, true
		}
	}
	return false, true
}

// skipIfGoTooOld skips when the local go is older than go.mod's go directive or
// than the go directive of the projects Generate emits: the generated project
// cannot build with it. The generated directive does not depend on the working
// directory, so the skip fires on the box, where the tests run from elsewhere.
func skipIfGoTooOld(t *testing.T, goBin string) {
	t.Helper()
	verCmd := exec.Command(goBin, "env", "GOVERSION")
	verCmd.Env = append(os.Environ(), "GOTOOLCHAIN=local")
	out, err := verCmd.Output()
	if err != nil {
		return
	}
	have := strings.TrimSpace(string(out))
	wants := []string{gocode.ModuleGo()}
	if mod, err := os.ReadFile(filepath.Join("..", "go.mod")); err == nil {
		wants = append(wants, goModDirective(mod))
	}
	for _, want := range wants {
		if older, ok := goOlderThan(have, want); ok && older {
			t.Skipf("local go %s is older than the go %s the generated project needs", have, want)
		}
	}
}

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
	skipIfGoTooOld(t, goBin)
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
	env := append(os.Environ(), "GOFLAGS=-mod=mod", "GOPROXY=off", "CGO_ENABLED=0", "GOTOOLCHAIN=local")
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
// and logline bodies against every example vector with the local go toolchain.
func TestGoGeneratedExamplesPassLocally(t *testing.T) {
	for _, dir := range []string{"slugify", "clamp", "logline"} {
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
