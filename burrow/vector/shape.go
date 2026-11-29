package vector

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/big"
	"strconv"
	"strings"

	"github.com/TeamGopher/burrow/contract"
)

var maxSafeBig = big.NewInt(MaxSafeInteger)

// checkShape decodes raw and checks that it is a valid JSON value of type t.
// The error starts with "at <path>:" where the path is $ plus the field and
// index steps down to the offending value.
func checkShape(raw json.RawMessage, t contract.Type) error {
	return checkValue(raw, t, false)
}

// checkExpected is checkShape for an expected output value, which must also be
// something a correct body can produce: a float64 within range, an int64 that
// is not -0 and bytes in canonical base64.
func checkExpected(raw json.RawMessage, t contract.Type) error {
	return checkValue(raw, t, true)
}

func checkValue(raw json.RawMessage, t contract.Type, expected bool) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return fmt.Errorf("at $: decode value: %w", err)
	}
	if dec.More() {
		return errors.New("at $: trailing data after value")
	}
	if err := walkShape(v, t, expected, 0); err != nil {
		var pe *pathError
		if errors.As(err, &pe) {
			return fmt.Errorf("at $%s: %s", pe.path, pe.msg)
		}
		return err
	}
	return nil
}

type pathError struct {
	path string
	msg  string
}

func (e *pathError) Error() string { return e.path + ": " + e.msg }

func shapeErr(format string, args ...any) error {
	return &pathError{msg: fmt.Sprintf(format, args...)}
}

func prefixPath(step string, err error) error {
	var pe *pathError
	if errors.As(err, &pe) {
		return &pathError{path: step + pe.path, msg: pe.msg}
	}
	return err
}

func jsonKind(v any) string {
	switch v.(type) {
	case nil:
		return "null"
	case string:
		return "string"
	case bool:
		return "boolean"
	case json.Number:
		return "number"
	case []any:
		return "array"
	}
	return "object"
}

// maxValueDepth bounds how deep walkShape follows a value.
const maxValueDepth = 64

func walkShape(v any, t contract.Type, expected bool, depth int) error {
	if depth > maxValueDepth {
		return shapeErr("value nesting deeper than %d", maxValueDepth)
	}
	depth++
	if t.Kind == contract.KindOptional {
		if v == nil {
			return nil
		}
		return walkShape(v, *t.Elem, expected, depth)
	}
	if v == nil {
		return shapeErr("null for non-optional %s", t)
	}
	switch t.Kind {
	case contract.KindString:
		if _, ok := v.(string); !ok {
			return shapeErr("want string, got %s", jsonKind(v))
		}
	case contract.KindBool:
		if _, ok := v.(bool); !ok {
			return shapeErr("want boolean, got %s", jsonKind(v))
		}
	case contract.KindFloat64:
		n, ok := v.(json.Number)
		if !ok {
			return shapeErr("want number, got %s", jsonKind(v))
		}
		if expected {
			if err := checkExactIntegerLiteral(n.String()); err != nil {
				return err
			}
			if f, _ := strconv.ParseFloat(n.String(), 64); math.IsInf(f, 0) {
				return shapeErr("float64 value %s overflows float64", n)
			}
		}
	case contract.KindInt64:
		n, ok := v.(json.Number)
		if !ok {
			return shapeErr("want integer, got %s", jsonKind(v))
		}
		if err := checkInt(n.String()); err != nil {
			return err
		}
		if expected && n.String() == "-0" {
			return shapeErr("int64 value -0 is negative zero, which no body produces")
		}
	case contract.KindBytes:
		s, ok := v.(string)
		if !ok {
			return shapeErr("want base64 string, got %s", jsonKind(v))
		}
		dec, err := base64.StdEncoding.DecodeString(s)
		if err != nil {
			return shapeErr("bytes value is not padded standard base64")
		}
		if expected && base64.StdEncoding.EncodeToString(dec) != s {
			return shapeErr("bytes value is not canonical base64, re-encoding it gives %q", base64.StdEncoding.EncodeToString(dec))
		}
	case contract.KindList:
		arr, ok := v.([]any)
		if !ok {
			return shapeErr("want array, got %s", jsonKind(v))
		}
		for i, e := range arr {
			if err := walkShape(e, *t.Elem, expected, depth); err != nil {
				return prefixPath(fmt.Sprintf("[%d]", i), err)
			}
		}
	case contract.KindMap:
		if t.Key == nil || t.Key.Kind != contract.KindString {
			return shapeErr("map key type %s is unsupported, only string keys", t.Key)
		}
		obj, ok := v.(map[string]any)
		if !ok {
			return shapeErr("want object, got %s", jsonKind(v))
		}
		for k, e := range obj {
			if err := walkShape(e, *t.Elem, expected, depth); err != nil {
				return prefixPath("."+k, err)
			}
		}
	case contract.KindRecord:
		obj, ok := v.(map[string]any)
		if !ok {
			return shapeErr("want object, got %s", jsonKind(v))
		}
		for _, f := range t.Fields {
			e, present := obj[f.Name]
			if !present {
				return shapeErr("missing field %q", f.Name)
			}
			if err := walkShape(e, f.Type, expected, depth); err != nil {
				return prefixPath("."+f.Name, err)
			}
		}
		for k := range obj {
			if !hasField(t.Fields, k) {
				return shapeErr("unexpected field %q", k)
			}
		}
	}
	return nil
}

func hasField(fields []contract.Field, name string) bool {
	for _, f := range fields {
		if f.Name == name {
			return true
		}
	}
	return false
}

// checkInt requires a plain integer literal within int64 and 2^53.
func checkInt(lit string) error {
	if strings.ContainsAny(lit, ".eE") {
		return shapeErr("want integer without fraction or exponent, got %s", lit)
	}
	n, ok := new(big.Int).SetString(lit, 10)
	if !ok {
		return shapeErr("want integer, got %s", lit)
	}
	if n.CmpAbs(maxSafeBig) > 0 {
		return shapeErr("integer %s exceeds 2^53", lit)
	}
	return nil
}

// maxIntegerDigits bounds the integer literals parsed for exactness.
const maxIntegerDigits = 400

// checkExactIntegerLiteral rejects a bare integer literal that float64 cannot
// hold exactly, since a body's float output could never equal it.
func checkExactIntegerLiteral(lit string) error {
	if strings.ContainsAny(lit, ".eE") {
		return nil
	}
	if len(lit) > maxIntegerDigits {
		return shapeErr("integer literal longer than %d characters", maxIntegerDigits)
	}
	n, ok := new(big.Int).SetString(lit, 10)
	if !ok {
		return nil
	}
	f, _ := new(big.Float).SetInt(n).Float64()
	if math.IsInf(f, 0) {
		return nil
	}
	back, _ := new(big.Float).SetFloat64(f).Int(nil)
	if back.Cmp(n) != 0 {
		return shapeErr("integer literal not exactly representable as float64: %s", lit)
	}
	return nil
}
