package client

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"reflect"
	"strings"
	"time"

	"github.com/TeamGopher/burrow/vector"
)

const maxResponseBytes = 8 << 20

var (
	timeType   = reflect.TypeOf(time.Time{})
	vectorType = reflect.TypeOf(vector.Vector{})
	rawType    = reflect.TypeOf(json.RawMessage{})
)

// readBody reads at most maxResponseBytes from a response after checking that the media type is application/json.
// The returned string is a ProtocolError reason, empty on success.
func readBody(resp *http.Response) ([]byte, string) {
	defer resp.Body.Close()
	mt, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if err != nil || mt != "application/json" {
		return nil, "content type is not application/json"
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return nil, "body could not be read"
	}
	if len(b) > maxResponseBytes {
		return nil, fmt.Sprintf("body is larger than %d bytes", maxResponseBytes)
	}
	return b, ""
}

func protocol(resp *http.Response, op, reason string) *ProtocolError {
	return &ProtocolError{Op: op, StatusCode: resp.StatusCode, RequestID: requestID(resp), Reason: reason}
}

// requestID returns the X-Request-Id of resp when it has the server's format (16 lowercase hex characters) and ""
// otherwise, so a hostile header cannot reach an error message.
func requestID(resp *http.Response) string {
	if id := resp.Header.Get("X-Request-Id"); reqIDRe.MatchString(id) {
		return id
	}
	return ""
}

// decodeStrict reads at most maxResponseBytes+1 bytes, rejects more, checks the media type is application/json,
// checks presence of every non-omitempty field recursively against v's type (via a first decode into any with
// UseNumber), then decodes into v with DisallowUnknownFields, requires io.EOF after the value, then calls validate.
// Every failure is a *ProtocolError whose reason names a JSON path and never repeats response bytes.
//
// Known limits: a duplicated object key is accepted and the last one wins (encoding/json behavior), and invalid
// UTF-8 inside a string is accepted and replaced by U+FFFD. Neither lets a field escape the checks above.
// One tolerance: "input":null in a vector decodes as an empty input list, because a zero-input vector was once
// stored and served that way; the server now serves [].
func decodeStrict(resp *http.Response, op string, v validator) error {
	b, reason := readBody(resp)
	if reason != "" {
		return protocol(resp, op, reason)
	}
	if reason := decodeBytes(b, v); reason != "" {
		return protocol(resp, op, reason)
	}
	if n, ok := v.(interface{ normalize() }); ok {
		n.normalize()
	}
	if err := v.validate(); err != nil {
		return protocol(resp, op, "validation: "+err.Error())
	}
	return nil
}

// sinceField is a response type with a top-level field that a server older than the client's API never sends.
// since returns the field and what such a server predates; its absence is reported as that, so a caller talking to an
// old server is told to upgrade it instead of reading a bare "missing".
type sinceField interface{ since() (field, what string) }

const (
	sinceGate       = "the lookup gate (needs a Burrow server with the gate, Phase 4g)"
	sinceProvenance = "provenance (needs a Burrow server with provenance, Phase 4g)"
)

func (*legacyLookup) since() (string, string)   { return "gate", sinceGate }
func (*gateReply) since() (string, string)      { return "gate", sinceGate }
func (*StoreResult) since() (string, string)    { return "provenance", sinceProvenance }
func (*FunctionResult) since() (string, string) { return "provenance", sinceProvenance }
func (*GenerateStart) since() (string, string)  { return "provenance", sinceProvenance }
func (*BuildStatus) since() (string, string)    { return "provenance", sinceProvenance }

// decodeBytes checks and decodes b into v (a pointer to a struct) and returns a failure reason, or "".
func decodeBytes(b []byte, v any) string {
	rt := reflect.TypeOf(v)
	if rt == nil || rt.Kind() != reflect.Pointer || rt.Elem().Kind() != reflect.Struct {
		return errNotPointer.Error()
	}
	var doc any
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	if err := dec.Decode(&doc); err != nil {
		return "body is not valid json"
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return "body is not exactly one json value"
	}
	if s, ok := v.(sinceField); ok {
		field, what := s.since()
		if obj, isObj := doc.(map[string]any); isObj {
			if _, present := obj[field]; !present {
				return "$." + field + " missing: the server predates " + what
			}
		}
	}
	if reason := walk("$", doc, rt.Elem()); reason != "" {
		return reason
	}
	dec = json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return "body does not decode: " + describeDecodeError(err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return "body is not exactly one json value"
	}
	return ""
}

// describeDecodeError names the JSON path and Go type of a decode failure and drops everything else, since the
// stock messages can quote the response.
func describeDecodeError(err error) string {
	var ute *json.UnmarshalTypeError
	if errors.As(err, &ute) {
		return fmt.Sprintf("%s has the wrong json type", pathOf(ute.Field))
	}
	if strings.HasPrefix(err.Error(), "json: unknown field") {
		return "unknown field"
	}
	return "invalid value"
}

func pathOf(field string) string {
	if field == "" {
		return "$"
	}
	return "$." + field
}

// walk checks the presence rules of t against the decoded value val and returns a failure reason, or "".
// Shape mismatches it does not understand are left to the typed decode that follows.
func walk(path string, val any, t reflect.Type) string {
	if t.Kind() == reflect.Pointer {
		if val == nil {
			return ""
		}
		return walk(path, val, t.Elem())
	}
	if t == rawType {
		return ""
	}
	if val == nil {
		return path + " is null"
	}
	if t == timeType {
		if _, ok := val.(string); !ok {
			return path + " is not a string"
		}
		return ""
	}
	switch t.Kind() {
	case reflect.Struct:
		obj, ok := val.(map[string]any)
		if !ok {
			return path + " is not an object"
		}
		known := map[string]bool{}
		for _, f := range jsonFields(t) {
			name := f.name
			known[name] = true
			child, present := obj[name]
			if t == vectorType && name == "input" && present && child == nil {
				continue // a zero-input vector may carry null; normalize makes it empty
			}
			if !present {
				if !f.omitempty {
					return path + "." + name + " missing"
				}
				continue
			}
			if reason := walk(path+"."+name, child, f.typ); reason != "" {
				return reason
			}
		}
		for k := range obj {
			if !known[k] {
				return path + " has an unknown field"
			}
		}
	case reflect.Slice:
		arr, ok := val.([]any)
		if !ok {
			return path + " is not an array"
		}
		for i, el := range arr {
			if reason := walk(fmt.Sprintf("%s[%d]", path, i), el, t.Elem()); reason != "" {
				return reason
			}
		}
	}
	return ""
}

// jsonField is one JSON field of a struct type.
type jsonField struct {
	name      string
	omitempty bool
	typ       reflect.Type
}

// jsonFields lists the JSON fields of struct type t the way encoding/json sees them: the fields of an embedded
// struct without a json tag are promoted, and a field of a shallower level hides one of the same name below it.
func jsonFields(t reflect.Type) []jsonField {
	var out []jsonField
	seen := map[string]bool{}
	for level := []reflect.Type{t}; len(level) > 0; {
		var next []reflect.Type
		for _, st := range level {
			for i := 0; i < st.NumField(); i++ {
				f := st.Field(i)
				name, opts, _ := strings.Cut(f.Tag.Get("json"), ",")
				if name == "-" {
					continue
				}
				if f.Anonymous && name == "" && f.Type.Kind() == reflect.Struct {
					next = append(next, f.Type)
					continue
				}
				if !f.IsExported() {
					continue
				}
				if name == "" {
					name = f.Name
				}
				if seen[name] {
					continue
				}
				seen[name] = true
				out = append(out, jsonField{name, strings.Contains(opts, "omitempty"), f.Type})
			}
		}
		level = next
	}
	return out
}
