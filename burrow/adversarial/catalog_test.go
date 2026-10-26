package adversarial

import (
	"context"
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/TeamGopher/burrow/contract"
	"github.com/TeamGopher/burrow/gate"
	"github.com/TeamGopher/burrow/internal/localrun"
	"github.com/TeamGopher/burrow/plugin"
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
	var proj plugin.Project
	var err error
	if len(tw.Helpers) == 0 {
		if err := gocode.LintGenerated(tw.Body); err != nil {
			t.Fatalf("lint: %v", err)
		}
		proj, err = gocode.Lang{}.Generate(tw.Contract, tw.Body)
	} else {
		if err := lintBundleRoot(tw.Body); err != nil {
			t.Fatalf("lint: %v", err)
		}
		// A bundle root imports its helpers, which the single-file lint refuses: its imports must be exactly the
		// declared helpers, and the bundle is built the way the gate builds it.
		hs, cerr := Closure(loadCatalog(t), tw)
		if cerr != nil {
			t.Fatalf("closure: %v", cerr)
		}
		var declared []string
		srcs := make([]gocode.HelperSource, len(hs))
		for i, h := range hs {
			srcs[i] = gocode.HelperSource{Hash: h.Key.Hash, Contract: h.Contract, Body: []byte(h.Body)}
			if h.Direct {
				declared = append(declared, h.Key.Hash)
			}
		}
		if _, cerr := gocode.CheckHelperImports(tw.Body, declared); cerr != nil {
			t.Fatalf("imports: %v", cerr)
		}
		proj, err = gocode.GenerateBundle(tw.Contract, tw.Body, srcs)
	}
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	res, err := verify.RunInputs(context.Background(), r, gocode.Lang{}, proj, inputs)
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	return res
}

// lintBundleRoot applies the model-body lint to a bundle root with its helper imports taken out: they are the one thing
// the single-file lint refuses, and they are checked separately against helpers.json.
func lintBundleRoot(body []byte) error {
	var kept []string
	for _, line := range strings.Split(string(body), "\n") {
		if !strings.Contains(line, `"burrowfn/h/`) {
			kept = append(kept, line)
		}
	}
	return gocode.LintGenerated([]byte(strings.Join(kept, "\n")))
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

// copyPairs copies catalog pairs into one new catalog directory.
func copyPairs(t *testing.T, names ...string) string {
	t.Helper()
	dst := t.TempDir()
	for _, name := range names {
		err := filepath.WalkDir(name, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				return os.MkdirAll(filepath.Join(dst, path), 0o755)
			}
			b, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			return os.WriteFile(filepath.Join(dst, path), b, 0o644)
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	return dst
}

const (
	bundlePair = "bundle-trim-vs-trimleft"
	helperPair = "trim-vs-trimleft"
)

// TestCatalogDataBundles: the bundle pair's roots are byte-identical but for the helper import, each imports exactly
// the helper it declares, and the two bundles have different versions. The 4g data checks (TestCatalogData) run on
// the pair with the closures built.
func TestCatalogDataBundles(t *testing.T) {
	pairs := loadCatalog(t)
	p := pairNamed(t, bundlePair)
	ha, hb := hashOf(t, pairNamed(t, helperPair).A.Contract), hashOf(t, pairNamed(t, helperPair).B.Contract)
	if !reflect.DeepEqual(p.A.Helpers, []HelperRef{{Pair: helperPair, Twin: "a"}}) ||
		!reflect.DeepEqual(p.B.Helpers, []HelperRef{{Pair: helperPair, Twin: "b"}}) {
		t.Fatalf("helpers a %+v b %+v", p.A.Helpers, p.B.Helpers)
	}
	a, b := string(p.A.Body), string(p.B.Body)
	if !strings.Contains(a, "burrowfn/h/"+ha) || !strings.Contains(b, "burrowfn/h/"+hb) || ha == hb {
		t.Fatalf("bodies do not import their helpers")
	}
	if strings.ReplaceAll(a, ha, "HASH") != strings.ReplaceAll(b, hb, "HASH") {
		t.Fatalf("the two root bodies differ in more than the import hash:\n%s\n%s", a, b)
	}
	for _, tw := range []Twin{p.A, p.B} {
		hs, err := Closure(pairs, tw)
		if err != nil || len(hs) != 1 || !hs[0].Direct {
			t.Fatalf("closure %+v %v", hs, err)
		}
	}
	va, err := Version(pairs, p.A)
	if err != nil {
		t.Fatal(err)
	}
	vb, err := Version(pairs, p.B)
	if err != nil || va == vb {
		t.Fatalf("versions %s %s %v", va, vb, err)
	}
	if plain, _ := gate.BundleVersion(contentHash(p.A.Body)); va == plain {
		t.Fatal("the bundle version ignores the helper")
	}
}

func TestCatalogHelpersRefs(t *testing.T) {
	write := func(dir, pair, twin, refs string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, pair, twin, "helpers.json"), []byte(refs), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for name, c := range map[string]struct{ pair, twin, refs, want string }{
		"missing twin":   {bundlePair, "a", `[{"pair":"` + helperPair + `","twin":"c"}]`, "twin"},
		"missing pair":   {bundlePair, "a", `[{"pair":"no-such-pair","twin":"a"}]`, "no-such-pair"},
		"self reference": {bundlePair, "a", `[{"pair":"` + bundlePair + `","twin":"a"}]`, "cycle"},
		"cycle":          {helperPair, "a", `[{"pair":"` + bundlePair + `","twin":"a"}]`, "cycle"},
		"unknown field":  {bundlePair, "a", `[{"pair":"` + helperPair + `","twin":"a","extra":1}]`, "helpers.json"},
		"repeated":       {bundlePair, "a", `[{"pair":"` + helperPair + `","twin":"a"},{"pair":"` + helperPair + `","twin":"a"}]`, "repeated"},
		"empty":          {bundlePair, "a", `[]`, "helpers.json"},
		"not an array":   {bundlePair, "a", `{}`, "helpers.json"},
	} {
		dir := copyPairs(t, bundlePair, helperPair)
		if _, err := Load(dir); err != nil {
			t.Fatalf("%s: the copy does not load: %v", name, err)
		}
		write(dir, c.pair, c.twin, c.refs)
		if _, err := Load(dir); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want one mentioning %q", name, err, c.want)
		}
	}
	// a reference to a pair that is not in this catalog directory
	dir := copyPairs(t, bundlePair)
	if _, err := Load(dir); err == nil || !strings.Contains(err.Error(), helperPair) {
		t.Errorf("bundle pair alone: err = %v", err)
	}
}

// TestBundleRootLint: a bundle root is held to the model-body lint once its helper imports are taken out.
func TestBundleRootLint(t *testing.T) {
	p := pairNamed(t, bundlePair)
	for _, tw := range []Twin{p.A, p.B} {
		if err := lintBundleRoot(tw.Body); err != nil {
			t.Fatalf("catalog root fails the lint: %v", err)
		}
	}
	for name, edit := range map[string]func(string) string{
		"line directive":     func(b string) string { return strings.Replace(b, "func Run", "//line x.go:1\nfunc Run", 1) },
		"compiler directive": func(b string) string { return strings.Replace(b, "func Run", "//go:noinline\nfunc Run", 1) },
		"extra import":       func(b string) string { return strings.Replace(b, `"unicode/utf8"`, `"unicode/utf8"`+"\n\t\"os\"", 1) },
		"goroutine": func(b string) string {
			return strings.Replace(b, "if err != nil", "go func() {}()\n\tif err != nil", 1)
		},
	} {
		body := edit(string(p.A.Body))
		if body == string(p.A.Body) {
			t.Fatalf("%s: edit changed nothing", name)
		}
		if err := lintBundleRoot([]byte(body)); err == nil {
			t.Errorf("%s: a bundle root with it passes the lint", name)
		}
	}
}
