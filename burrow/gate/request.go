package gate

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"

	"github.com/TeamGopher/burrow/contract"
	"github.com/TeamGopher/burrow/vector"
)

// Request is one gate lookup.
type Request struct {
	Contract contract.Contract
	Vectors  vector.Suite // requester order; defaults applied by PrepareVectors
	Pin      *Pin
}

// Pin names an exact bundle.
type Pin struct{ ID, Version string }

// Caps on the requester's vectors.
const (
	MaxVectors      = 64
	MaxVectorBytes  = 16 << 10
	MaxVectorsBytes = 256 << 10
)

// ErrInvalid is wrapped by every error a bad gate request produces.
var ErrInvalid = errors.New("invalid gate request")

// PrepareVectors applies the name and category defaults, enforces the caps on the raw JSON and validates the suite
// against c with vector.Suite.Validate. Every error wraps ErrInvalid.
func PrepareVectors(c contract.Contract, raw json.RawMessage) (vector.Suite, error) {
	if len(raw) > MaxVectorsBytes {
		return nil, invalid("vectors are %d bytes, the limit is %d bytes", len(raw), MaxVectorsBytes)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	var items []json.RawMessage
	if err := dec.Decode(&items); err != nil {
		return nil, invalid("vectors must be a json array of vectors")
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, invalid("vectors: unexpected trailing data after the json array")
	}
	if len(items) == 0 {
		return nil, invalid("vectors must have at least one vector")
	}
	if len(items) > MaxVectors {
		return nil, invalid("vectors has %d vectors, the limit is %d", len(items), MaxVectors)
	}
	suite := make(vector.Suite, len(items))
	for i, item := range items {
		if len(item) > MaxVectorBytes {
			return nil, invalid("vectors[%d] is %d bytes, the limit is %d bytes", i, len(item), MaxVectorBytes)
		}
		d := json.NewDecoder(bytes.NewReader(item))
		d.DisallowUnknownFields()
		if err := d.Decode(&suite[i]); err != nil {
			return nil, invalid("vectors[%d]: %v", i, err)
		}
		v := &suite[i]
		if v.Name == "" {
			v.Name = fmt.Sprintf("v%d", i)
		}
		if v.Category == "" {
			v.Category = "happy"
			if v.Expect.Failure != "" {
				v.Category = "failure"
			}
		}
	}
	if err := suite.Validate(c); err != nil {
		return nil, invalid("%v", err)
	}
	return suite, nil
}

func invalid(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalid, fmt.Sprintf(format, args...))
}

// ParsePin validates a bundle id (`<path>@<64 hex>`, path as in IntentKey.Path) and version (`bv1-<64 hex>`).
func ParsePin(id, version string) (*Pin, error) {
	if !pinID.MatchString(id) {
		return nil, invalid("pin id must be <path>@<64 lowercase hex>")
	}
	if !pinVersion.MatchString(version) {
		return nil, invalid("pin version must be bv1-<64 lowercase hex>")
	}
	return &Pin{ID: id, Version: version}, nil
}

// Go's $ without (?m) matches only at the very end of the text, so a trailing newline is rejected.
var (
	pinID      = regexp.MustCompile(`^[a-z][a-z0-9_]*(/[a-z][a-z0-9_]*)+@[0-9a-f]{64}$`)
	pinVersion = regexp.MustCompile(`^bv1-[0-9a-f]{64}$`)
)
