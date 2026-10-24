package gocode

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
)

// Result is one vector outcome reported by the harness: an output list, a
// contract failure kind, or an error text.
type Result struct {
	Output  []json.RawMessage `json:"output,omitempty"`
	Failure string            `json:"failure,omitempty"`
	Error   string            `json:"error,omitempty"`
}

// ParseResults checks harness stdout and returns its results. The output must
// be exactly one JSON document with no trailing data, carrying the given nonce
// and a results list. Anything else, such as text or a second document
// printed by the function under test, is an error.
func ParseResults(stdout []byte, nonce string) ([]Result, error) {
	if len(bytes.TrimSpace(stdout)) == 0 {
		return nil, errors.New("empty harness output")
	}
	dec := json.NewDecoder(bytes.NewReader(stdout))
	dec.DisallowUnknownFields()
	var doc struct {
		Nonce   string    `json:"nonce"`
		Results *[]Result `json:"results"`
	}
	if err := dec.Decode(&doc); err != nil {
		return nil, fmt.Errorf("decode harness output: %w", err)
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, errors.New("harness output has trailing data")
	}
	if nonce == "" || doc.Nonce != nonce {
		return nil, errors.New("harness output nonce mismatch")
	}
	if doc.Results == nil {
		return nil, errors.New("harness output has no results")
	}
	return *doc.Results, nil
}
