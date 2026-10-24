package vector

import (
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/TeamGopher/burrow/contract"
)

// MaxSafeInteger is 2^53, the largest integer magnitude a float64 holds exactly.
// Integer values in vectors and results must not exceed it in magnitude.
const MaxSafeInteger = 1 << 53

// Vector is one test case for a contract.
type Vector struct {
	Name     string            `json:"name"`
	Category string            `json:"category"`
	Input    []json.RawMessage `json:"input"`
	Expect   Expect            `json:"expect"`
}

// Expect is the expected result of a vector: outputs or a named failure.
type Expect struct {
	Output  []json.RawMessage `json:"output,omitempty"`
	Failure string            `json:"failure,omitempty"`
}

// Suite is an ordered set of vectors.
type Suite []Vector

// Load decodes a suite from JSON, rejecting unknown fields and trailing data.
// It does not validate against a contract; call Validate for that.
func Load(r io.Reader) (Suite, error) {
	dec := json.NewDecoder(r)
	dec.DisallowUnknownFields()
	var s Suite
	if err := dec.Decode(&s); err != nil {
		return nil, fmt.Errorf("decode vectors: %w", err)
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, fmt.Errorf("decode vectors: unexpected data after json array")
	}
	return s, nil
}

// Validate returns the first rule violation found against the contract.
func (s Suite) Validate(c contract.Contract) error {
	if len(s) == 0 {
		return fmt.Errorf("suite must have at least one vector")
	}
	inTypes := make([]contract.Type, len(c.Inputs))
	for i, in := range c.Inputs {
		t, err := contract.ParseType(in.Type)
		if err != nil {
			return fmt.Errorf("contract input %d type: %w", i, err)
		}
		inTypes[i] = t
	}
	outTypes := make([]contract.Type, len(c.Outputs))
	for i, o := range c.Outputs {
		t, err := contract.ParseType(o)
		if err != nil {
			return fmt.Errorf("contract output %d type: %w", i, err)
		}
		outTypes[i] = t
	}
	seen := map[string]bool{}
	hasFailure := false
	for i, v := range s {
		if strings.TrimSpace(v.Name) == "" {
			return fmt.Errorf("vectors[%d] name must not be empty", i)
		}
		if seen[v.Name] {
			return fmt.Errorf("vectors[%d] name %q is duplicated", i, v.Name)
		}
		seen[v.Name] = true
		switch v.Category {
		case "happy", "edge":
		case "failure":
			hasFailure = true
		default:
			return fmt.Errorf("vectors[%d] category %q must be happy, edge or failure", i, v.Category)
		}
		if len(v.Input) != len(c.Inputs) {
			return fmt.Errorf("vectors[%d] input count %d does not match contract inputs %d", i, len(v.Input), len(c.Inputs))
		}
		hasOutput := len(v.Expect.Output) > 0
		hasFail := v.Expect.Failure != ""
		if hasOutput == hasFail {
			return fmt.Errorf("vectors[%d] expect must set exactly one of output or failure", i)
		}
		if hasOutput && len(v.Expect.Output) != len(c.Outputs) {
			return fmt.Errorf("vectors[%d] output count %d does not match contract outputs %d", i, len(v.Expect.Output), len(c.Outputs))
		}
		if hasFail && !slices.Contains(c.Failures, v.Expect.Failure) {
			return fmt.Errorf("vectors[%d] failure %q is not one of the contract failures", i, v.Expect.Failure)
		}
		for j, raw := range v.Input {
			if err := checkShape(raw, inTypes[j]); err != nil {
				return fmt.Errorf("vectors[%d] %q input[%d] %w", i, v.Name, j, err)
			}
		}
		for j, raw := range v.Expect.Output {
			if err := checkExpected(raw, outTypes[j]); err != nil {
				return fmt.Errorf("vectors[%d] %q output[%d] %w", i, v.Name, j, err)
			}
		}
	}
	if len(c.Failures) > 0 && !hasFailure {
		return fmt.Errorf("suite needs at least one failure vector because the contract lists failures")
	}
	return nil
}
