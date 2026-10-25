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
	"testing"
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

// localGo returns the local go binary or skips: no go, -short, or a go older
// than go.mod's directive (checked with GOTOOLCHAIN=local so it never downloads).
func localGo(t *testing.T) string {
	t.Helper()
	if testing.Short() {
		t.Skip("short mode")
	}
	goBin, err := exec.LookPath("go")
	if err != nil {
		t.Skip("go not found")
	}
	mod, err := os.ReadFile(filepath.Join("..", "go.mod"))
	if err != nil {
		return goBin
	}
	cmd := exec.Command(goBin, "env", "GOVERSION")
	cmd.Env = append(os.Environ(), "GOTOOLCHAIN=local")
	out, err := cmd.Output()
	if err != nil {
		return goBin
	}
	have, want := strings.TrimSpace(string(out)), goModDirective(mod)
	if older, ok := goOlderThan(have, want); ok && older {
		t.Skipf("local go %s is older than go.mod's go %s", have, want)
	}
	return goBin
}

// runLocal generates the harness project for body, builds and runs it with the
// local go toolchain and returns one result per vector. The body must pass
// gocode.LintGenerated first. Only agent-written library bodies run here.
func runLocal(t *testing.T, c contract.Contract, suite vector.Suite, body []byte) []plugin.Result {
	t.Helper()
	goBin := localGo(t)
	if err := gocode.LintGenerated(body); err != nil {
		t.Fatalf("lint: %v", err)
	}
	proj, err := gocode.Lang{}.Generate(c, body)
	if err != nil {
		t.Fatalf("generate: %v", err)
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
	return results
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

// checkBody runs the three local checks (a: every vector passes, b:
// determinism, c: the mutant fails a vector) and returns the problems found.
func checkBody(t *testing.T, c contract.Contract, suite vector.Suite, body, mutant []byte) []string {
	t.Helper()
	var problems []string
	resA := runLocal(t, c, suite, body)
	hashA, failsA, err := verify.Evaluate(suite, resA)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range describeFailures(failsA) {
		problems = append(problems, "body: "+s)
	}
	rev := reverseSuite(suite)
	resB := reverseResults(runLocal(t, c, rev, body))
	hashB, failsB, err := verify.Evaluate(suite, resB)
	if err != nil {
		t.Fatal(err)
	}
	problems = append(problems, compareRuns(hashA, hashB, failsB)...)
	_, failsM, err := verify.Evaluate(suite, runLocal(t, c, suite, mutant))
	if err != nil {
		t.Fatal(err)
	}
	return append(problems, mutantProblems(failsM)...)
}

// parseFiles decodes contract and vector bytes.
func parseFiles(t *testing.T, contractJSON, vectorsJSON []byte) (contract.Contract, vector.Suite) {
	t.Helper()
	c, err := contract.Load(bytes.NewReader(contractJSON))
	if err != nil {
		t.Fatalf("contract: %v", err)
	}
	suite, err := vector.Load(bytes.NewReader(vectorsJSON))
	if err != nil {
		t.Fatalf("vectors: %v", err)
	}
	return c, suite
}

// loadFixture reads contract, vectors, body and mutant from a directory; a
// missing body or mutant file is returned as nil.
func loadFixture(t *testing.T, dir string) (contract.Contract, vector.Suite, []byte, []byte) {
	t.Helper()
	read := func(n string) []byte {
		b, err := os.ReadFile(filepath.Join(dir, n))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
		return b
	}
	c, suite := parseFiles(t, read("contract.json"), read("vectors.json"))
	return c, suite, read("body.go.txt"), read("mutant.go.txt")
}

// TestLibraryLocal checks every complete library entry on the laptop before
// anything is stored: the body passes every vector, is order independent and
// the mutant is killed.
func TestLibraryLocal(t *testing.T) {
	root := filepath.Join("..", "library")
	cat, err := LoadCatalog(filepath.Join(root, "catalog.json"))
	if errors.Is(err, os.ErrNotExist) {
		t.Log("no library/catalog.json yet: 0 complete entries")
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	entries, err := LoadEntries(root, cat, "")
	if err != nil {
		t.Fatal(err)
	}
	complete := 0
	for _, e := range entries {
		if e.Dropped != "" || e.Contract == nil || e.Vectors == nil || e.Body == nil || e.Mutant == nil {
			continue
		}
		complete++
		t.Run(strings.ReplaceAll(e.Path, "/", "_"), func(t *testing.T) {
			c, suite := parseFiles(t, e.Contract, e.Vectors)
			for _, p := range checkBody(t, c, suite, e.Body, e.Mutant) {
				t.Error(p)
			}
		})
	}
	t.Logf("%d complete entries checked", complete)
}

func TestLocalFixtureGood(t *testing.T) {
	c, suite, body, mutant := loadFixture(t, filepath.Join("testdata", "local", "good"))
	if len(suite) != 6 {
		t.Fatalf("fixture has %d vectors, want 6", len(suite))
	}
	if p := checkBody(t, c, suite, body, mutant); len(p) != 0 {
		t.Fatalf("good fixture reported problems: %v", p)
	}
}

func TestLocalFixtureWrongVector(t *testing.T) {
	c, suite, body, mutant := loadFixture(t, filepath.Join("testdata", "local", "good"))
	suite[2].Expect.Output = []json.RawMessage{json.RawMessage("99")}
	p := checkBody(t, c, suite, body, mutant)
	if len(p) < 1 || !strings.HasPrefix(p[0], "body: vector "+strconv.Quote(suite[2].Name)) {
		t.Fatalf("want the wrong vector reported first, got %v", p)
	}
	for _, s := range p {
		if strings.Contains(s, strconv.Quote(suite[0].Name)) || strings.Contains(s, strconv.Quote(suite[1].Name)) {
			t.Fatalf("a correct vector was reported: %s", s)
		}
	}
	if !strings.Contains(p[0], "expected output [99]") {
		t.Fatalf("expected value missing from %q", p[0])
	}
}

func TestLocalFixtureSurvivingMutant(t *testing.T) {
	c, suite, body, mutant := loadFixture(t, filepath.Join("testdata", "local", "survivor"))
	p := checkBody(t, c, suite, body, mutant)
	if len(p) != 1 || !strings.HasPrefix(p[0], "mutant survives") {
		t.Fatalf("want exactly the mutant survival, got %v", p)
	}
}

// TestLocalFixtureNondeterministic asserts on the comparison logic with
// injected results: two runs are a weak sample, so a body that happens to
// agree twice is not caught, but a disagreement always is.
func TestLocalFixtureNondeterministic(t *testing.T) {
	if p := compareRuns("aaa", "aaa", nil); len(p) != 0 {
		t.Fatalf("equal runs reported: %v", p)
	}
	p := compareRuns("aaa", "bbb", nil)
	if len(p) != 1 || !strings.Contains(p[0], "hash differs") {
		t.Fatalf("differing hashes not reported: %v", p)
	}
	p = compareRuns("aaa", "aaa", []verify.VectorFailure{{Name: "v", Expected: "output [1]", Actual: "output [2]"}})
	if len(p) != 1 || !strings.Contains(p[0], "reversed run") {
		t.Fatalf("reversed-run failure not reported: %v", p)
	}
	// Map-order body: twelve distinct letters make an output matching the
	// sorted expectation a 1 in 12! chance, so the full check must report problems.
	c, suite, body, mutant := loadFixture(t, filepath.Join("testdata", "local", "maporder"))
	if p := checkBody(t, c, suite, body, mutant); len(p) == 0 {
		t.Fatal("map-order body reported no problems")
	}
}

// TestLocalFixtureCallOrder runs a body whose output is the call index. It
// passes in forward order and only the reversed run exposes it. The lint bans
// writes to package-level variables by name, but a getter that returns a
// package-level pointer lets a local alias carry the state, so a body can be
// order dependent without a banned write: the reversed run is the only guard.
func TestLocalFixtureCallOrder(t *testing.T) {
	c, suite, body, mutant := loadFixture(t, filepath.Join("testdata", "local", "calldep"))
	if err := gocode.LintGenerated(body); err != nil {
		t.Fatalf("fixture must pass the lint: %v", err)
	}
	_, fails, err := verify.Evaluate(suite, runLocal(t, c, suite, body))
	if err != nil {
		t.Fatal(err)
	}
	if len(fails) != 0 {
		t.Fatalf("forward order must pass, got %v", describeFailures(fails))
	}
	p := checkBody(t, c, suite, body, mutant)
	if len(p) == 0 {
		t.Fatal("reversed run did not expose the order dependence")
	}
	found := false
	for _, s := range p {
		if strings.Contains(s, "reversed run") || strings.Contains(s, "hash differs") {
			found = true
		}
	}
	if !found {
		t.Fatalf("want a reversed-run or hash problem, got %v", p)
	}
}
