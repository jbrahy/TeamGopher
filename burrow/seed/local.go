package seed

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/TeamGopher/burrow/contract"
	"github.com/TeamGopher/burrow/plugin"
	"github.com/TeamGopher/burrow/plugin/gocode"
	"github.com/TeamGopher/burrow/vector"
	"github.com/TeamGopher/burrow/verify"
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

// goVersionParts reads the leading numeric fields of "go1.26.8", "1.27" or
// "go1.27rc1" (a pre-release suffix is ignored).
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

// goOlderThan reports whether toolchain version have is older than want.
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

// LocalGo returns the local go binary, or a reason it cannot be used: no go on
// PATH, or a go older than go.mod's directive or older than the go directive of
// the projects Generate emits (checked with GOTOOLCHAIN=local so it never
// downloads). go.mod is looked up from the working directory upward; the
// generated project's directive does not depend on the working directory, so
// the skip also fires where no go.mod is near (the box's test harness).
func LocalGo() (bin, skip string) {
	goBin, err := exec.LookPath("go")
	if err != nil {
		return "", "go not found"
	}
	cmd := exec.Command(goBin, "env", "GOVERSION")
	cmd.Env = append(os.Environ(), "GOTOOLCHAIN=local")
	out, err := cmd.Output()
	if err != nil {
		return goBin, ""
	}
	have := strings.TrimSpace(string(out))
	wants := []string{gocode.ModuleGo()}
	if mod := findGoMod(); mod != nil {
		wants = append(wants, goModDirective(mod))
	}
	for _, want := range wants {
		if older, ok := goOlderThan(have, want); ok && older {
			return "", fmt.Sprintf("local go %s is older than the go %s the generated project needs", have, want)
		}
	}
	return goBin, ""
}

func findGoMod() []byte {
	dir, err := os.Getwd()
	if err != nil {
		return nil
	}
	for {
		if b, err := os.ReadFile(filepath.Join(dir, "go.mod")); err == nil {
			return b
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return nil
		}
		dir = parent
	}
}

// RunLocal generates the harness project for body, builds and runs it with the
// local go toolchain and returns one result per vector. The body must pass
// gocode.LintGenerated first. Only agent-written library bodies run here.
func RunLocal(c contract.Contract, suite vector.Suite, body []byte) ([]plugin.Result, error) {
	goBin, skip := LocalGo()
	if skip != "" {
		return nil, errors.New(skip)
	}
	if err := gocode.LintGenerated(body); err != nil {
		return nil, fmt.Errorf("lint: %w", err)
	}
	proj, err := gocode.Lang{}.Generate(c, body)
	if err != nil {
		return nil, fmt.Errorf("generate: %w", err)
	}
	work, err := os.MkdirTemp("", "burrow-local-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(work)
	for n, b := range proj.Files {
		if err := os.WriteFile(filepath.Join(work, n), b, 0o600); err != nil {
			return nil, err
		}
	}
	env := append(os.Environ(), "GOFLAGS=-mod=mod", "GOPROXY=off", "CGO_ENABLED=0", "GOTOOLCHAIN=local")
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	exe := filepath.Join(work, "h.bin")
	build := exec.CommandContext(ctx, goBin, "build", "-o", exe, ".")
	build.Dir, build.Env = work, env
	if out, err := build.CombinedOutput(); err != nil {
		return nil, fmt.Errorf("go build: %v\n%s", err, out)
	}
	type vec struct {
		Input []json.RawMessage `json:"input"`
	}
	req := struct {
		Nonce   string `json:"nonce"`
		Vectors []vec  `json:"vectors"`
	}{Nonce: "local-nonce", Vectors: make([]vec, 0, len(suite))}
	for _, v := range suite {
		req.Vectors = append(req.Vectors, vec{Input: v.Input})
	}
	stdin, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	cmd := exec.CommandContext(ctx, exe)
	cmd.Dir, cmd.Env = work, env
	cmd.Stdin = bytes.NewReader(stdin)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			return nil, fmt.Errorf("harness exit %d: %s", ee.ExitCode(), stderr.String())
		}
		return nil, err
	}
	return plugin.ParseResults(stdout.Bytes(), "local-nonce")
}

// capText cuts s to at most 200 bytes on a rune boundary.
func capText(s string) string {
	if len(s) <= 200 {
		return s
	}
	n := 200
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n] + "..."
}

// describeFailures renders failing vectors with expected and actual values.
func describeFailures(fails []verify.VectorFailure) []string {
	out := make([]string, 0, len(fails))
	for _, f := range fails {
		out = append(out, fmt.Sprintf("vector %q: expected %s, got %s", f.Name, capText(f.Expected), capText(f.Actual)))
	}
	return out
}

// compareRuns is the determinism check: the reversed run must have no failures
// and the same behavior hash as the first run.
func compareRuns(hashA, hashB string, failsB []verify.VectorFailure) []string {
	var p []string
	for _, s := range describeFailures(failsB) {
		p = append(p, "reversed run: "+s)
	}
	if hashA != hashB {
		p = append(p, "behavior hash differs between the forward and the reversed run")
	}
	return p
}

// mutantProblems reports a mutant that no vector kills.
func mutantProblems(failsM []verify.VectorFailure) []string {
	if len(failsM) == 0 {
		return []string{"mutant survives: no vector fails against it"}
	}
	return nil
}

func reverseSuite(s vector.Suite) vector.Suite {
	r := make(vector.Suite, len(s))
	for i, v := range s {
		r[len(s)-1-i] = v
	}
	return r
}

func reverseResults(rs []plugin.Result) []plugin.Result {
	r := make([]plugin.Result, len(rs))
	for i, v := range rs {
		r[len(rs)-1-i] = v
	}
	return r
}

// CheckLocal runs the three local checks (a: every vector passes, b:
// determinism, c: the mutant fails a vector) and returns the problems found. An
// error means the check could not run (no toolchain, a body that does not
// lint, build or harness failure).
func CheckLocal(c contract.Contract, suite vector.Suite, body, mutant []byte) ([]string, error) {
	var problems []string
	resA, err := RunLocal(c, suite, body)
	if err != nil {
		return nil, err
	}
	hashA, failsA, err := verify.Evaluate(suite, resA)
	if err != nil {
		return nil, err
	}
	for _, s := range describeFailures(failsA) {
		problems = append(problems, "body: "+s)
	}
	resRev, err := RunLocal(c, reverseSuite(suite), body)
	if err != nil {
		return nil, err
	}
	hashB, failsB, err := verify.Evaluate(suite, reverseResults(resRev))
	if err != nil {
		return nil, err
	}
	problems = append(problems, compareRuns(hashA, hashB, failsB)...)
	resM, err := RunLocal(c, suite, mutant)
	if err != nil {
		return nil, err
	}
	_, failsM, err := verify.Evaluate(suite, resM)
	if err != nil {
		return nil, err
	}
	return append(problems, mutantProblems(failsM)...), nil
}
