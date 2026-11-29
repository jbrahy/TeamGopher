package contract

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"
)

// Param is a named, typed function input.
type Param struct {
	Name string `json:"name"`
	Type string `json:"type"`
}

// Contract is a language-neutral description of a function's intent.
type Contract struct {
	Verb     string   `json:"verb"`
	Object   string   `json:"object"`
	Inputs   []Param  `json:"inputs"`
	Outputs  []string `json:"outputs"`
	Effects  []string `json:"effects"`
	Traits   []string `json:"traits"`
	Failures []string `json:"failures"`
}

var validEffects = map[string]bool{
	"network": true, "fs": true, "db": true, "clock": true,
	"random": true, "env": true, "process": true,
}

// Load decodes a contract from JSON, rejecting unknown fields, and validates it.
func Load(r io.Reader) (Contract, error) {
	dec := json.NewDecoder(r)
	dec.DisallowUnknownFields()
	var c Contract
	if err := dec.Decode(&c); err != nil {
		return Contract{}, fmt.Errorf("decode contract: %w", err)
	}
	if _, err := dec.Token(); err != io.EOF {
		return Contract{}, fmt.Errorf("decode contract: unexpected data after json object")
	}
	if err := c.Validate(); err != nil {
		return Contract{}, err
	}
	return c, nil
}

// Validate returns the first rule violation found, naming the offending field.
func (c Contract) Validate() error {
	if strings.TrimSpace(c.Verb) == "" {
		return fmt.Errorf("verb must not be empty")
	}
	if !identifier(strings.TrimSpace(c.Verb)) {
		return fmt.Errorf("verb %q is not a valid identifier", c.Verb)
	}
	if c.Object == "" {
		return fmt.Errorf("object must not be empty")
	}
	for _, seg := range strings.Split(c.Object, ".") {
		if !identifier(seg) {
			return fmt.Errorf("object %q has invalid segment %q", c.Object, seg)
		}
	}
	seen := map[string]bool{}
	for i, in := range c.Inputs {
		if strings.TrimSpace(in.Name) == "" {
			return fmt.Errorf("inputs[%d] name must not be empty", i)
		}
		key := strings.ToLower(in.Name)
		if seen[key] {
			return fmt.Errorf("inputs[%d] name %q is duplicated", i, in.Name)
		}
		seen[key] = true
		if _, err := ParseType(in.Type); err != nil {
			return fmt.Errorf("inputs[%d] type: %w", i, err)
		}
	}
	for i, o := range c.Outputs {
		if _, err := ParseType(o); err != nil {
			return fmt.Errorf("outputs[%d]: %w", i, err)
		}
	}
	for i, e := range c.Effects {
		if !validEffects[strings.ToLower(e)] {
			return fmt.Errorf("effects[%d] %q is not a known effect", i, e)
		}
	}
	for i, t := range c.Traits {
		if strings.TrimSpace(t) == "" {
			return fmt.Errorf("traits[%d] must not be empty", i)
		}
		if strings.Contains(t, ",") {
			return fmt.Errorf("traits[%d] %q must not contain a comma", i, t)
		}
		for _, r := range t {
			if r < 0x20 && r != '\t' {
				return fmt.Errorf("traits[%d] %q must not contain control characters", i, t)
			}
		}
		if normalizeTrait(t) == "" {
			return fmt.Errorf("traits[%d] %q must contain more than separators", i, t)
		}
	}
	for i, f := range c.Failures {
		if !identifier(strings.TrimSpace(f)) {
			return fmt.Errorf("failures[%d] %q is not a valid identifier", i, f)
		}
	}
	return nil
}

// identifier reports whether s matches [A-Za-z][A-Za-z0-9_]*.
func identifier(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		ch := s[i]
		letter := ch >= 'a' && ch <= 'z' || ch >= 'A' && ch <= 'Z'
		if letter || i > 0 && (ch == '_' || ch >= '0' && ch <= '9') {
			continue
		}
		return false
	}
	return true
}
