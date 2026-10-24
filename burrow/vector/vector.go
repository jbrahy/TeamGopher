package vector

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"slices"
	"strings"

	"github.com/TeamGopher/burrow/contract"
)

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
			if err := checkNumbers(raw); err != nil {
				return fmt.Errorf("vectors[%d] input[%d]: %w", i, j, err)
			}
		}
		for j, raw := range v.Expect.Output {
			if err := checkNumbers(raw); err != nil {
				return fmt.Errorf("vectors[%d] output[%d]: %w", i, j, err)
			}
		}
	}
	if len(c.Failures) > 0 && !hasFailure {
		return fmt.Errorf("suite needs at least one failure vector because the contract lists failures")
	}
	return nil
}

// maxSafeInt is 2^53, the largest integer magnitude a float64 holds exactly.
var maxSafeInt = big.NewInt(1 << 53)

// checkNumbers walks a JSON value and rejects any integer literal whose
// magnitude exceeds 2^53. Strings and non-integer numbers are not checked.
func checkNumbers(raw json.RawMessage) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return fmt.Errorf("decode value: %w", err)
	}
	return walk(v)
}

func walk(v any) error {
	switch x := v.(type) {
	case json.Number:
		lit := x.String()
		if strings.ContainsAny(lit, ".eE") {
			return nil
		}
		n, ok := new(big.Int).SetString(lit, 10)
		if ok && n.CmpAbs(maxSafeInt) > 0 {
			return fmt.Errorf("integer %s exceeds 2^53", lit)
		}
	case []any:
		for _, e := range x {
			if err := walk(e); err != nil {
				return err
			}
		}
	case map[string]any:
		for _, e := range x {
			if err := walk(e); err != nil {
				return err
			}
		}
	}
	return nil
}
