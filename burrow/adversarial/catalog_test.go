package adversarial

import (
	"context"
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/TeamGopher/burrow/contract"
	"github.com/TeamGopher/burrow/gate"
	"github.com/TeamGopher/burrow/internal/localrun"
	"github.com/TeamGopher/burrow/plugin/gocode"
	"github.com/TeamGopher/burrow/seed"
	"github.com/TeamGopher/burrow/vector"
	"github.com/TeamGopher/burrow/verify"
)

func needGo(t *testing.T) {
	t.Helper()
	if testing.Short() {
		t.Skip("short mode")
	}
	if _, skip := seed.LocalGo(); skip != "" {
		t.Skip(skip)
	}
}

func loadCatalog(t *testing.T) []Pair {
	t.Helper()
	pairs, err := Load(".")
	if err != nil {
		t.Fatal(err)
	}
	return pairs
}

func TestCatalogSize(t *testing.T) {
	if n := len(loadCatalog(t)); n < 12 {
		t.Fatalf("catalog has %d pairs, want at least 12", n)
	}
}

func hashOf(t *testing.T, c contract.Contract) string {
	t.Helper()
	k, err := c.Key()
	if err != nil {
		t.Fatal(err)
	}
	return k.Hash
}

// runInputs runs the twin's body, linted, on the inputs (in the twin's order).
func runInputs(t *testing.T, r *localrun.Runner, tw Twin, inputs [][]json.RawMessage) []gocode.Result {
	t.Helper()
	if err := gocode.LintGenerated(tw.Body); err != nil {
		t.Fatalf("lint: %v", err)
	}
	proj, err := gocode.Lang{}.Generate(tw.Contract, tw.Body)
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	res, err := verify.RunInputs(context.Background(), r, gocode.Lang{}, proj, inputs)
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	return res
}

// typeGate requires the type gate to pass for the requester want and the candidate.
func typeGate(t *testing.T, want, cand contract.Contract) gate.Mapping {
	t.Helper()
	status, m := gate.TypeGate(want, cand)
	if status != "pass" {
		t.Fatalf("type gate = %s, want pass", status)
	}
	return m
}

// failures judges the candidate with requester vectors the way the gate does:
// prepare against the requester's contract, map to the candidate's order, run.
func failures(t *testing.T, r *localrun.Runner, want contract.Contract, cand Twin, suite vector.Suite) []verify.VectorFailure {
	t.Helper()
	raw, err := json.Marshal(suite)
	if err != nil {
		t.Fatal(err)
	}
	prepared, err := gate.PrepareVectors(want, raw)
	if err != nil {
		t.Fatalf("prepare vectors: %v", err)
	}
	mapped := gate.MapSuite(prepared, typeGate(t, want, cand.Contract))
	inputs := make([][]json.RawMessage, len(mapped))
	for i, v := range mapped {
		inputs[i] = v.Input
	}
	_, fails, err := verify.Evaluate(mapped, runInputs(t, r, cand, inputs))
	if err != nil {
		t.Fatal(err)
	}
	return fails
}

// crossDiffers reports how many of the generated rows for the requester's
// types and seed make the two twins answer differently.
func crossDiffers(t *testing.T, r *localrun.Runner, want contract.Contract, x, y Twin, seedHash string) int {
	t.Helper()
	types := make([]contract.Type, len(want.Inputs))
	for i, in := range want.Inputs {
		ty, err := contract.ParseType(in.Type)
		if err != nil {
			t.Fatal(err)
		}
		types[i] = ty
	}
	rows, err := gate.Generate(types, gate.Seed(seedHash), gate.CrossCheckInputs)
	if err != nil {
		t.Fatal(err)
	}
	answers := func(tw Twin) []string {
		m := typeGate(t, want, tw.Contract)
		in := make([][]json.RawMessage, len(rows))
		for i, row := range rows {
			in[i] = make([]json.RawMessage, len(m.Input))
			for k, j := range m.Input {
				in[i][k] = row[j]
			}
		}
		res := runInputs(t, r, tw, in)
		out := make([]string, len(res))
		for i, rs := range res {
			d, err := verify.Describe(rs)
			if err != nil {
				t.Fatal(err)
			}
			out[i] = d
		}
		return out
	}
	ax, ay := answers(x), answers(y)
	n := 0
	for i := range ax {
		if ax[i] != ay[i] {
			n++
		}
	}
	return n
}

func TestCatalogData(t *testing.T) {
	needGo(t)
	r := &localrun.Runner{}
	t.Cleanup(r.Close)
	for _, p := range loadCatalog(t) {
		t.Run(p.Name, func(t *testing.T) {
			a, b := p.A.Contract, p.B.Contract
			for _, c := range []contract.Contract{a, b, p.Neutral} {
				if len(c.Effects) != 0 {
					t.Fatalf("effects %v, want none", c.Effects)
				}
				if c.Verb != a.Verb || c.Object != a.Object {
					t.Fatalf("verb and object %s %s differ from A's", c.Verb, c.Object)
				}
			}
			ha, hb, hn := hashOf(t, a), hashOf(t, b), hashOf(t, p.Neutral)
			if ha == hb || ha == hn || hb == hn {
				t.Fatalf("keys must all differ: a=%.12s b=%.12s neutral=%.12s", ha, hb, hn)
			}
			typeGate(t, a, b)
			typeGate(t, b, a)
			typeGate(t, a, p.Neutral)

			if f := failures(t, r, a, p.A, p.A.Suite); len(f) > 0 {
				t.Errorf("A fails its suite: %+v", f)
			}
			if f := failures(t, r, a, p.A, p.A.Request); len(f) > 0 {
				t.Errorf("A fails a/request.json: %+v", f)
			}
			if f := failures(t, r, b, p.B, p.B.Suite); len(f) > 0 {
				t.Errorf("B fails its suite: %+v", f)
			}
			if f := failures(t, r, b, p.B, p.B.Request); len(f) > 0 {
				t.Errorf("B fails b/request.json: %+v", f)
			}
			// request.json needs only one telling vector: failure and neutral vectors may pass both twins.
			if f := failures(t, r, a, p.B, p.A.Request); len(f) == 0 {
				t.Errorf("B passes every vector of a/request.json")
			}
			if f := failures(t, r, b, p.A, p.B.Request); len(f) == 0 {
				t.Errorf("A passes every vector of b/request.json")
			}
			if f := failures(t, r, a, p.A, p.Common); len(f) > 0 {
				t.Errorf("A fails common.json: %+v", f)
			}
			if f := failures(t, r, a, p.B, p.Common); len(f) > 0 {
				t.Errorf("B fails common.json: %+v", f)
			}

			for _, s := range []struct {
				who  string
				want contract.Contract
				hash string
			}{{"A", a, ha}, {"B", b, hb}, {"neutral", p.Neutral, hn}} {
				if n := crossDiffers(t, r, s.want, p.A, p.B, s.hash); n == 0 {
					t.Errorf("%s: cross-check blind with the seed of %s: A and B agree on all %d generated inputs", p.Name, s.who, gate.CrossCheckInputs)
				}
			}
		})
	}
}

// copyPair copies one catalog pair into a new catalog directory.
func copyPair(t *testing.T, name string) string {
	t.Helper()
	dst := t.TempDir()
	src := filepath.Join(".", name)
	err := filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(".", path)
		if d.IsDir() {
			return os.MkdirAll(filepath.Join(dst, rel), 0o755)
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(dst, rel), b, 0o644)
	})
	if err != nil {
		t.Fatal(err)
	}
	return dst
}

func editFile(t *testing.T, path string, edit func(string) string) {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	s := string(b)
	out := edit(s)
	if out == s {
		t.Fatalf("edit of %s changed nothing", path)
	}
	if err := os.WriteFile(path, []byte(out), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestLoadAcceptsACopy(t *testing.T) {
	dir := copyPair(t, "ceil-vs-floor")
	pairs, err := Load(dir)
	if err != nil || len(pairs) != 1 || pairs[0].Name != "ceil-vs-floor" {
		t.Fatalf("Load = %v, %v", pairs, err)
	}
}

func TestLoadRejectsUnknownField(t *testing.T) {
	dir := copyPair(t, "ceil-vs-floor")
	editFile(t, filepath.Join(dir, "ceil-vs-floor", "a", "contract.json"), func(s string) string {
		return strings.Replace(s, `"effects"`, `"extra": 1, "effects"`, 1)
	})
	if _, err := Load(dir); err == nil || !strings.Contains(err.Error(), "ceil-vs-floor/a/contract.json") {
		t.Fatalf("err = %v, want the unknown field rejected naming the file", err)
	}
	dir = copyPair(t, "ceil-vs-floor")
	editFile(t, filepath.Join(dir, "ceil-vs-floor", "common.json"), func(s string) string {
		return strings.Replace(s, `"category"`, `"color": "red", "category"`, 1)
	})
	if _, err := Load(dir); err == nil || !strings.Contains(err.Error(), "common.json") {
		t.Fatalf("err = %v, want the unknown vector field rejected", err)
	}
}

func TestLoadRejectsMissingFile(t *testing.T) {
	dir := copyPair(t, "ceil-vs-floor")
	if err := os.Remove(filepath.Join(dir, "ceil-vs-floor", "b", "body.go.txt")); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(dir); err == nil || !strings.Contains(err.Error(), "missing body.go.txt") {
		t.Fatalf("err = %v, want a missing file error", err)
	}
}

func TestLoadRejectsExtraFile(t *testing.T) {
	dir := copyPair(t, "ceil-vs-floor")
	if err := os.WriteFile(filepath.Join(dir, "ceil-vs-floor", "a", "notes.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(dir); err == nil || !strings.Contains(err.Error(), "unexpected entry notes.txt") {
		t.Fatalf("err = %v, want an unexpected entry error", err)
	}
}

func TestLoadRejectsVectorNotMatchingContract(t *testing.T) {
	dir := copyPair(t, "ceil-vs-floor")
	editFile(t, filepath.Join(dir, "ceil-vs-floor", "a", "suite.json"), func(s string) string {
		return strings.Replace(s, `"input": [1.5]`, `"input": ["1.5"]`, 1)
	})
	if _, err := Load(dir); err == nil || !strings.Contains(err.Error(), "ceil-vs-floor/a/suite.json") {
		t.Fatalf("err = %v, want the vector rejected against its contract", err)
	}
	dir = copyPair(t, "quo-vs-floordiv")
	editFile(t, filepath.Join(dir, "quo-vs-floordiv", "b", "request.json"), func(s string) string {
		return strings.Replace(s, `"invalid_input"`, `"overflow"`, 1)
	})
	if _, err := Load(dir); err == nil || !strings.Contains(err.Error(), "b/request.json") {
		t.Fatalf("err = %v, want the unknown failure rejected", err)
	}
}
