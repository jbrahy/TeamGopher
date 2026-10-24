package vector

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"strings"

	"github.com/TeamGopher/burrow/contract"
)

var maxSafeBig = big.NewInt(MaxSafeInteger)

// checkShape decodes raw and checks that it is a valid JSON value of type t.
// The error starts with "at <path>:" where the path is $ plus the field and
// index steps down to the offending value.
func checkShape(raw json.RawMessage, t contract.Type) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return fmt.Errorf("at $: decode value: %w", err)
	}
	if dec.More() {
		return errors.New("at $: trailing data after value")
	}
	if err := walkShape(v, t); err != nil {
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

func walkShape(v any, t contract.Type) error {
	if t.Kind == contract.KindOptional {
		if v == nil {
			return nil
		}
		return walkShape(v, *t.Elem)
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
		if _, ok := v.(json.Number); !ok {
			return shapeErr("want number, got %s", jsonKind(v))
		}
	case contract.KindInt64:
		n, ok := v.(json.Number)
		if !ok {
			return shapeErr("want integer, got %s", jsonKind(v))
		}
		return checkInt(n.String())
	case contract.KindBytes:
		s, ok := v.(string)
		if !ok {
			return shapeErr("want base64 string, got %s", jsonKind(v))
		}
		if _, err := base64.StdEncoding.DecodeString(s); err != nil {
			return shapeErr("bytes value is not padded standard base64")
		}
	case contract.KindList:
		arr, ok := v.([]any)
		if !ok {
			return shapeErr("want array, got %s", jsonKind(v))
		}
		for i, e := range arr {
			if err := walkShape(e, *t.Elem); err != nil {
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
			if err := walkShape(e, *t.Elem); err != nil {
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
			if err := walkShape(e, f.Type); err != nil {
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
