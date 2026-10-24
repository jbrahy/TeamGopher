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

// Validate returns the first rule violation of one vector against the contract:
// name, category, input and output counts and types, and the failure kind. The
// messages are those of Suite.Validate without its "vectors[i] " prefix.
func (v Vector) Validate(c contract.Contract) error {
	inTypes, outTypes, err := paramTypes(c)
	if err != nil {
		return err
	}
	return v.validate(c, inTypes, outTypes)
}

func paramTypes(c contract.Contract) (in, out []contract.Type, err error) {
	in = make([]contract.Type, len(c.Inputs))
	for i, p := range c.Inputs {
		t, err := contract.ParseType(p.Type)
		if err != nil {
			return nil, nil, fmt.Errorf("contract input %d type: %w", i, err)
		}
		in[i] = t
	}
	out = make([]contract.Type, len(c.Outputs))
	for i, o := range c.Outputs {
		t, err := contract.ParseType(o)
		if err != nil {
			return nil, nil, fmt.Errorf("contract output %d type: %w", i, err)
		}
		out[i] = t
	}
	return in, out, nil
}

func (v Vector) validate(c contract.Contract, inTypes, outTypes []contract.Type) error {
	if strings.TrimSpace(v.Name) == "" {
		return fmt.Errorf("name must not be empty")
	}
	switch v.Category {
	case "happy", "edge", "failure":
	default:
		return fmt.Errorf("category %q must be happy, edge or failure", v.Category)
	}
	if len(v.Input) != len(c.Inputs) {
		return fmt.Errorf("input count %d does not match contract inputs %d", len(v.Input), len(c.Inputs))
	}
	hasOutput := len(v.Expect.Output) > 0
	hasFail := v.Expect.Failure != ""
	if hasOutput == hasFail {
		return fmt.Errorf("expect must set exactly one of output or failure")
	}
	if hasOutput && len(v.Expect.Output) != len(c.Outputs) {
		return fmt.Errorf("output count %d does not match contract outputs %d", len(v.Expect.Output), len(c.Outputs))
	}
	if hasFail && !slices.Contains(c.Failures, v.Expect.Failure) {
		return fmt.Errorf("failure %q is not one of the contract failures", v.Expect.Failure)
	}
	for j, raw := range v.Input {
		if err := checkShape(raw, inTypes[j]); err != nil {
			return fmt.Errorf("%q input[%d] %w", v.Name, j, err)
		}
	}
	for j, raw := range v.Expect.Output {
		if err := checkExpected(raw, outTypes[j]); err != nil {
			return fmt.Errorf("%q output[%d] %w", v.Name, j, err)
		}
	}
	return nil
}

// Validate returns the first rule violation found against the contract: the
// suite is non-empty, names are unique, every vector passes Vector.Validate and
// a failure vector exists when the contract lists failures.
func (s Suite) Validate(c contract.Contract) error {
	if len(s) == 0 {
		return fmt.Errorf("suite must have at least one vector")
	}
	inTypes, outTypes, err := paramTypes(c)
	if err != nil {
		return err
	}
	seen := map[string]bool{}
	hasFailure := false
	for i, v := range s {
		if strings.TrimSpace(v.Name) != "" {
			if seen[v.Name] {
				return fmt.Errorf("vectors[%d] name %q is duplicated", i, v.Name)
			}
			seen[v.Name] = true
		}
		if err := v.validate(c, inTypes, outTypes); err != nil {
			return fmt.Errorf("vectors[%d] %w", i, err)
		}
		if v.Category == "failure" && v.Expect.Failure != "" {
			hasFailure = true
		}
	}
	if len(c.Failures) > 0 && !hasFailure {
		return fmt.Errorf("suite needs at least one failure vector because the contract lists failures")
	}
	return nil
}
