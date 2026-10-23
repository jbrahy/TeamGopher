package contract

import (
	"fmt"
	"sort"
	"strings"
)

// Canonical validates the contract and returns its normalized text form,
// independent of wording, parameter names, and list ordering.
func (c Contract) Canonical() (string, error) {
	if err := c.Validate(); err != nil {
		return "", err
	}
	verb := canonicalVerb(c.Verb)
	inputs := make([]string, 0, len(c.Inputs))
	for _, in := range c.Inputs {
		s, err := canonicalType(in.Type)
		if err != nil {
			return "", err
		}
		inputs = append(inputs, s)
	}
	outputs := make([]string, 0, len(c.Outputs))
	for _, o := range c.Outputs {
		s, err := canonicalType(o)
		if err != nil {
			return "", err
		}
		outputs = append(outputs, s)
	}
	sort.Strings(inputs)
	sort.Strings(outputs)
	lines := []string{
		"burrow-contract/v1",
		"verb:" + verb,
		"object:" + strings.ToLower(c.Object),
		"inputs:" + strings.Join(inputs, ","),
		"outputs:" + strings.Join(outputs, ","),
		"effects:" + joinSet(c.Effects, strings.ToLower),
		"traits:" + joinSet(c.Traits, normalizeTrait),
		"failures:" + joinSet(c.Failures, func(s string) string { return strings.ToLower(strings.TrimSpace(s)) }),
	}
	return strings.Join(lines, "\n"), nil
}

func canonicalVerb(s string) string {
	v := strings.ToLower(strings.TrimSpace(s))
	if canon, ok := verbSynonyms[v]; ok {
		return canon
	}
	return v
}

func canonicalType(s string) (string, error) {
	t, err := ParseType(s)
	if err != nil {
		return "", fmt.Errorf("canonical type: %w", err)
	}
	return t.String(), nil
}

func normalizeTrait(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	var b strings.Builder
	sep := false
	for _, r := range s {
		if r == ' ' || r == '_' || r == '-' {
			sep = true
			continue
		}
		if sep {
			b.WriteByte('-')
			sep = false
		}
		b.WriteRune(r)
	}
	if sep {
		b.WriteByte('-')
	}
	return b.String()
}

func joinSet(items []string, norm func(string) string) string {
	seen := map[string]bool{}
	out := make([]string, 0, len(items))
	for _, it := range items {
		n := norm(it)
		if !seen[n] {
			seen[n] = true
			out = append(out, n)
		}
	}
	sort.Strings(out)
	return strings.Join(out, ",")
}
