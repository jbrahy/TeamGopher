// Package adversarial holds the near-twin catalog: pairs of functions that
// share a signature, verb and object and differ in one trait, with the vectors
// that tell them apart. The data is read strictly and every file is validated
// against its contract.
package adversarial

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"

	"github.com/TeamGopher/burrow/contract"
	"github.com/TeamGopher/burrow/vector"
)

// Twin is one half of a pair: its contract, body and vectors.
type Twin struct {
	Contract contract.Contract
	// Body is the Go function body file (body.go.txt) as written.
	Body []byte
	// Suite is the twin's stored suite; the twin passes it.
	Suite vector.Suite
	// Request holds requester vectors, in this twin's contract order, that only this twin passes.
	Request vector.Suite
	// Helpers are the twins this twin's body imports (helpers.json), as the catalog names them.
	Helpers []HelperRef
}

// HelperRef names another twin of the catalog: pair directory and "a" or "b".
type HelperRef struct {
	Pair string `json:"pair"`
	Twin string `json:"twin"`
}

// Pair is two near twins, the vectors both pass and a neutral contract.
type Pair struct {
	Name string
	A, B Twin
	// Common holds requester vectors, in A's contract order, that both twins pass.
	Common vector.Suite
	// Neutral has the twins' signature, verb and object and a trait neither twin has.
	Neutral contract.Contract
}

var twinFiles = []string{"contract.json", "body.go.txt", "suite.json", "request.json"}

// helpersFile is the optional file naming the twins a twin's body imports.
const helpersFile = "helpers.json"

// Load reads every pair directory under dir, in name order. Unknown JSON
// fields, missing or extra files, an invalid contract and a vector file that
// does not fit its contract are errors naming the pair and file.
func Load(dir string) ([]Pair, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("read catalog: %w", err)
	}
	var pairs []Pair
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		p, err := loadPair(filepath.Join(dir, e.Name()), e.Name())
		if err != nil {
			return nil, err
		}
		pairs = append(pairs, p)
	}
	sort.Slice(pairs, func(i, j int) bool { return pairs[i].Name < pairs[j].Name })
	if err := checkHelpers(pairs); err != nil {
		return nil, err
	}
	return pairs, nil
}

func loadPair(dir, name string) (Pair, error) {
	p := Pair{Name: name}
	if err := onlyEntries(dir, name, []string{"a", "b", "common.json", "neutral.json"}); err != nil {
		return p, err
	}
	var err error
	if p.A, err = loadTwin(filepath.Join(dir, "a"), name+"/a"); err != nil {
		return p, err
	}
	if p.B, err = loadTwin(filepath.Join(dir, "b"), name+"/b"); err != nil {
		return p, err
	}
	if p.Common, err = loadSuite(filepath.Join(dir, "common.json"), name+"/common.json", p.A.Contract); err != nil {
		return p, err
	}
	if p.Neutral, err = loadContract(filepath.Join(dir, "neutral.json"), name+"/neutral.json"); err != nil {
		return p, err
	}
	return p, nil
}

func loadTwin(dir, name string) (Twin, error) {
	var t Twin
	if err := onlyEntries(dir, name, twinFiles, helpersFile); err != nil {
		return t, err
	}
	var err error
	if t.Contract, err = loadContract(filepath.Join(dir, "contract.json"), name+"/contract.json"); err != nil {
		return t, err
	}
	if t.Body, err = os.ReadFile(filepath.Join(dir, "body.go.txt")); err != nil {
		return t, fmt.Errorf("%s/body.go.txt: %w", name, err)
	}
	if t.Suite, err = loadSuite(filepath.Join(dir, "suite.json"), name+"/suite.json", t.Contract); err != nil {
		return t, err
	}
	if t.Request, err = loadSuite(filepath.Join(dir, "request.json"), name+"/request.json", t.Contract); err != nil {
		return t, err
	}
	if t.Helpers, err = loadHelperRefs(filepath.Join(dir, helpersFile), name+"/"+helpersFile); err != nil {
		return t, err
	}
	return t, nil
}

// loadHelperRefs reads helpers.json: a non-empty array of {"pair":...,"twin":"a"|"b"} with no unknown field and no
// repeated entry. A missing file is no helpers.
func loadHelperRefs(path, label string) ([]HelperRef, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("%s: %w", label, err)
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	var refs []HelperRef
	if err := dec.Decode(&refs); err != nil {
		return nil, fmt.Errorf("%s: %w", label, err)
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, fmt.Errorf("%s: unexpected data after the array", label)
	}
	if len(refs) == 0 {
		return nil, fmt.Errorf("%s: no helpers listed (remove the file)", label)
	}
	seen := map[HelperRef]bool{}
	for _, r := range refs {
		if seen[r] {
			return nil, fmt.Errorf("%s: helper %s/%s is repeated", label, r.Pair, r.Twin)
		}
		seen[r] = true
	}
	return refs, nil
}

// twinName is the catalog name of a twin: "<pair>/a" or "<pair>/b".
func twinName(pair, twin string) string { return pair + "/" + twin }

// index maps every twin's catalog name to the twin.
func index(pairs []Pair) map[string]Twin {
	m := make(map[string]Twin, 2*len(pairs))
	for _, p := range pairs {
		m[twinName(p.Name, "a")], m[twinName(p.Name, "b")] = p.A, p.B
	}
	return m
}

// checkHelpers requires every helper reference to name a twin of the catalog and the references to have no cycle (a
// twin importing itself is one).
func checkHelpers(pairs []Pair) error {
	all := index(pairs)
	const (
		visiting = 1
		done     = 2
	)
	state := map[string]int{}
	var visit func(name string) error
	visit = func(name string) error {
		state[name] = visiting
		for _, r := range all[name].Helpers {
			dep := twinName(r.Pair, r.Twin)
			if _, ok := all[dep]; !ok || (r.Twin != "a" && r.Twin != "b") {
				return fmt.Errorf("%s/%s: helper %s is not a twin of this catalog (pair %q, twin %q)", name, helpersFile, dep, r.Pair, r.Twin)
			}
			switch state[dep] {
			case visiting:
				return fmt.Errorf("%s/%s: helper cycle through %s", name, helpersFile, dep)
			case 0:
				if err := visit(dep); err != nil {
					return err
				}
			}
		}
		state[name] = done
		return nil
	}
	for _, p := range pairs {
		for _, w := range []string{"a", "b"} {
			if n := twinName(p.Name, w); state[n] == 0 {
				if err := visit(n); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// onlyEntries requires dir to hold exactly the wanted names, and may hold the optional ones.
func onlyEntries(dir, label string, want []string, optional ...string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return fmt.Errorf("%s: %w", label, err)
	}
	have := map[string]bool{}
	for _, e := range entries {
		have[e.Name()] = true
	}
	for _, w := range want {
		if !have[w] {
			return fmt.Errorf("%s: missing %s", label, w)
		}
		delete(have, w)
	}
	for _, o := range optional {
		delete(have, o)
	}
	for n := range have {
		return fmt.Errorf("%s: unexpected entry %s", label, n)
	}
	return nil
}

func loadContract(path, label string) (contract.Contract, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return contract.Contract{}, fmt.Errorf("%s: %w", label, err)
	}
	c, err := contract.Load(bytes.NewReader(b))
	if err != nil {
		return contract.Contract{}, fmt.Errorf("%s: %w", label, err)
	}
	return c, nil
}

func loadSuite(path, label string, c contract.Contract) (vector.Suite, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", label, err)
	}
	s, err := vector.Load(bytes.NewReader(b))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", label, err)
	}
	if err := s.Validate(c); err != nil {
		return nil, fmt.Errorf("%s: %w", label, err)
	}
	return s, nil
}
