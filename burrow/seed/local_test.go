package seed

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/TeamGopher/burrow/contract"
	"github.com/TeamGopher/burrow/plugin"
	"github.com/TeamGopher/burrow/plugin/gocode"
	"github.com/TeamGopher/burrow/vector"
	"github.com/TeamGopher/burrow/verify"
)

// localGo returns the local go binary or skips (short mode, no go, or a go
// older than go.mod's directive).
func localGo(t *testing.T) string {
	t.Helper()
	if testing.Short() {
		t.Skip("short mode")
	}
	bin, skip := LocalGo()
	if skip != "" {
		t.Skip(skip)
	}
	return bin
}

// runLocal runs body against suite with the local toolchain (see RunLocal).
func runLocal(t *testing.T, c contract.Contract, suite vector.Suite, body []byte) []plugin.Result {
	t.Helper()
	localGo(t)
	res, err := RunLocal(c, suite, body)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

// checkBody runs the three local checks (see CheckLocal).
func checkBody(t *testing.T, c contract.Contract, suite vector.Suite, body, mutant []byte) []string {
	t.Helper()
	localGo(t)
	problems, err := CheckLocal(c, suite, body, mutant)
	if err != nil {
		t.Fatal(err)
	}
	return problems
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

func TestModuleGoIsGenerated(t *testing.T) {
	if v := gocode.ModuleGo(); v == "" {
		t.Fatal("ModuleGo empty")
	}
}
