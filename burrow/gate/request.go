package gate

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"regexp"
	"strconv"
	"strings"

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
// against c with vector.Suite.Validate. A miss's trail stores c and the prepared vectors as jsonb, so everything the
// database would refuse is refused here first: c fails CheckContract; a string or key of the vectors with a NUL
// (U+0000), an unpaired UTF-16 surrogate escape or invalid UTF-8; a number too long in plain notation; and prepared
// vectors over MaxStoredVectorsBytes as stored. Every error wraps ErrInvalid.
func PrepareVectors(c contract.Contract, raw json.RawMessage) (vector.Suite, error) {
	if len(raw) > MaxVectorsBytes {
		return nil, invalid("vectors are %d bytes, the limit is %d bytes", len(raw), MaxVectorsBytes)
	}
	if err := CheckContract(c); err != nil {
		return nil, err
	}
	if hasNUL(raw) {
		return nil, invalid("vectors must not contain a NUL character (\\u0000)")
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
		if _, err := StoredSize(item); err != nil {
			return nil, invalid("vectors[%d]: %v", i, err)
		}
		if err := checkKeys(item); err != nil {
			return nil, invalid("vectors[%d]: %v", i, err)
		}
		d := json.NewDecoder(bytes.NewReader(item))
		d.DisallowUnknownFields()
		if err := d.Decode(&suite[i]); err != nil {
			return nil, invalid("vectors[%d]: %v", i, err)
		}
	}
	given := map[string]bool{}
	for _, v := range suite {
		if v.Name != "" {
			given[v.Name] = true
		}
	}
	next := 0
	for i := range suite {
		v := &suite[i]
		if v.Name == "" {
			// v<i> unless an explicit name already took it; then the next free v<n>.
			n := max(i, next)
			for given[fmt.Sprintf("v%d", n)] {
				n++
			}
			v.Name = fmt.Sprintf("v%d", n)
			given[v.Name] = true
			next = n + 1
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
	if err := checkInputs(c, suite); err != nil {
		return nil, invalid("%v", err)
	}
	b, err := json.Marshal(suite)
	if err != nil {
		return nil, invalid("vectors: %v", err)
	}
	if err := checkStoredVectors(b); err != nil {
		return nil, err
	}
	return suite, nil
}

// checkInputs applies to the requester's input values the strictness vector.Suite.Validate applies only to expected
// outputs: float64 values must not overflow, int64 must not be -0 and bytes must be canonical standard base64. The
// shape (types, arity, integer syntax) has already been validated. A float64 integer literal above 2^53 that float64
// cannot hold exactly is accepted: float64 may carry the nearest value.
func checkInputs(c contract.Contract, s vector.Suite) error {
	types := make([]contract.Type, len(c.Inputs))
	for j, in := range c.Inputs {
		t, err := contract.ParseType(in.Type)
		if err != nil {
			return fmt.Errorf("contract input %d type: %w", j, err)
		}
		types[j] = t
	}
	for i, v := range s {
		for j, raw := range v.Input {
			dec := json.NewDecoder(bytes.NewReader(raw))
			dec.UseNumber()
			var val any
			if err := dec.Decode(&val); err != nil {
				return fmt.Errorf("vectors[%d] %q input[%d] at $: decode value: %v", i, v.Name, j, err)
			}
			if msg := walkInput(val, types[j], ""); msg != "" {
				return fmt.Errorf("vectors[%d] %q input[%d] %s", i, v.Name, j, msg)
			}
		}
	}
	return nil
}

func walkInput(v any, t contract.Type, path string) string {
	if t.Kind == contract.KindOptional {
		if v == nil {
			return ""
		}
		return walkInput(v, *t.Elem, path)
	}
	switch t.Kind {
	case contract.KindFloat64:
		if n, ok := v.(json.Number); ok {
			if f, err := strconv.ParseFloat(n.String(), 64); err != nil || math.IsInf(f, 0) || math.IsNaN(f) {
				return fmt.Sprintf("at $%s: float64 value %s overflows float64", path, n)
			}
		}
	case contract.KindInt64:
		if n, ok := v.(json.Number); ok && n.String() == "-0" {
			return fmt.Sprintf("at $%s: int64 value -0 is negative zero", path)
		}
	case contract.KindBytes:
		if str, ok := v.(string); ok {
			raw, err := base64.StdEncoding.DecodeString(str)
			if err != nil || base64.StdEncoding.EncodeToString(raw) != str {
				return fmt.Sprintf("at $%s: bytes value is not canonical padded standard base64", path)
			}
		}
	case contract.KindList:
		if arr, ok := v.([]any); ok {
			for i, e := range arr {
				if msg := walkInput(e, *t.Elem, fmt.Sprintf("%s[%d]", path, i)); msg != "" {
					return msg
				}
			}
		}
	case contract.KindMap:
		if obj, ok := v.(map[string]any); ok {
			for k, e := range obj {
				if msg := walkInput(e, *t.Elem, path+"."+k); msg != "" {
					return msg
				}
			}
		}
	case contract.KindRecord:
		if obj, ok := v.(map[string]any); ok {
			for _, f := range t.Fields {
				if e, present := obj[f.Name]; present {
					if msg := walkInput(e, f.Type, path+"."+f.Name); msg != "" {
						return msg
					}
				}
			}
		}
	}
	return ""
}

// checkKeys rejects duplicate object keys anywhere in one vector, and field names of the vector and its expect
// object that differ in case from the documented ones (encoding/json would match them case-insensitively).
func checkKeys(item json.RawMessage) error {
	dec := json.NewDecoder(bytes.NewReader(item))
	if err := scanValue(dec, vectorKeys); err != nil {
		return err
	}
	return nil
}

var (
	vectorKeys = map[string]map[string]bool{"name": nil, "category": nil, "input": nil, "expect": {"output": true, "failure": true}}
)

// scanValue consumes one JSON value. exact, when non-nil, lists the only field names an object here may use, each
// with the field set of its own value (nil for free-form); lookups are exact-case.
func scanValue(dec *json.Decoder, exact map[string]map[string]bool) error {
	tok, err := dec.Token()
	if err != nil {
		return err
	}
	d, ok := tok.(json.Delim)
	if !ok {
		return nil
	}
	if d == '[' {
		for dec.More() {
			if err := scanValue(dec, nil); err != nil {
				return err
			}
		}
		_, err := dec.Token()
		return err
	}
	seen := map[string]bool{}
	for dec.More() {
		kt, err := dec.Token()
		if err != nil {
			return err
		}
		key := kt.(string)
		if seen[key] {
			return fmt.Errorf("duplicate key %q", key)
		}
		seen[key] = true
		var sub map[string]map[string]bool
		if exact != nil {
			children, known := exact[key]
			if !known {
				return fmt.Errorf("unknown field %q (field names are lowercase and exact)", key)
			}
			if children != nil {
				sub = leafKeys(children)
			}
		}
		if err := scanValue(dec, sub); err != nil {
			return err
		}
	}
	_, err = dec.Token()
	return err
}

func leafKeys(set map[string]bool) map[string]map[string]bool {
	m := make(map[string]map[string]bool, len(set))
	for k := range set {
		m[k] = nil
	}
	return m
}

// hasNUL reports whether a string or object key in the JSON value raw contains U+0000. It returns false for JSON it
// cannot tokenize; the decoders that follow report that.
func hasNUL(raw []byte) bool {
	dec := json.NewDecoder(bytes.NewReader(raw))
	for {
		tok, err := dec.Token()
		if err != nil {
			return false
		}
		if s, ok := tok.(string); ok && strings.IndexByte(s, 0) >= 0 {
			return true
		}
	}
}

func invalid(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalid, fmt.Sprintf(format, args...))
}

// ParsePin validates a bundle id (`<path>@<64 hex>`, path as in IntentKey.Path and at most MaxIntentPathBytes) and
// version (`bv1-<64 hex>`).
func ParsePin(id, version string) (*Pin, error) {
	if !pinID.MatchString(id) {
		return nil, invalid("pin id must be <path>@<64 lowercase hex>")
	}
	if n := strings.LastIndexByte(id, '@'); n > MaxIntentPathBytes {
		return nil, invalid("pin id path is %d bytes, the limit is %d bytes", n, MaxIntentPathBytes)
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
