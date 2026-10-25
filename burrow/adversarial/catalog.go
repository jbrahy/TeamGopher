// Package adversarial holds the near-twin catalog: pairs of functions that
// share a signature, verb and object and differ in one trait, with the vectors
// that tell them apart. The data is read strictly and every file is validated
// against its contract.
package adversarial

import (
	"bytes"
	"fmt"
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
	if err := onlyEntries(dir, name, twinFiles); err != nil {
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
	return t, nil
}

// onlyEntries requires dir to hold exactly the wanted names.
func onlyEntries(dir, label string, want []string) error {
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
