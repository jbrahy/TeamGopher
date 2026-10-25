package server

import (
	"fmt"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/TeamGopher/burrow/client"
)

// wireField is one JSON field of a struct.
type wireField struct {
	omitempty bool
	typ       reflect.Type
}

func wireFields(typ reflect.Type) (map[string]wireField, error) {
	out := map[string]wireField{}
	for i := 0; i < typ.NumField(); i++ {
		f := typ.Field(i)
		tag, ok := f.Tag.Lookup("json")
		if !ok || tag == "-" {
			return nil, fmt.Errorf("%s.%s has no json tag", typ, f.Name)
		}
		name, opts, _ := strings.Cut(tag, ",")
		out[name] = wireField{omitempty: strings.Contains(opts, "omitempty"), typ: f.Type}
	}
	return out, nil
}

// allowedTimeAsString lists the one allowed kind difference: the server writes an RFC 3339 string where the client
// parses a time.Time.
var allowedTimeAsString = map[string]bool{
	"renderingJSON.verified_at":       true,
	"buildStatusResponse.created_at":  true,
	"buildStatusResponse.finished_at": true,
}

var timeType = reflect.TypeOf(time.Time{})

// diffTypes compares two Go types as the JSON they produce: kind, pointer-ness, element type, recursively. Struct
// types of different packages are equal when their fields are.
func diffTypes(path, owner string, s, c reflect.Type) []string {
	if s.Kind() != c.Kind() {
		if s.Kind() == reflect.String && c == timeType && allowedTimeAsString[owner] {
			return nil
		}
		return []string{fmt.Sprintf("%s: server %s, client %s", path, s, c)}
	}
	switch s.Kind() {
	case reflect.Pointer, reflect.Slice:
		return diffTypes(path+"[]", owner, s.Elem(), c.Elem())
	case reflect.Struct:
		if s == c {
			return nil
		}
		return diffStructs(path, s, c)
	}
	if s != c {
		return []string{fmt.Sprintf("%s: server %s, client %s", path, s, c)}
	}
	return nil
}

func diffStructs(path string, s, c reflect.Type) []string {
	sf, err := wireFields(s)
	if err != nil {
		return []string{path + ": " + err.Error()}
	}
	cf, err := wireFields(c)
	if err != nil {
		return []string{path + ": " + err.Error()}
	}
	var out []string
	names := make([]string, 0, len(sf))
	for name := range sf {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		f := sf[name]
		g, ok := cf[name]
		if !ok {
			out = append(out, fmt.Sprintf("%s: field %q is on the server only", path, name))
			continue
		}
		if f.omitempty != g.omitempty {
			out = append(out, fmt.Sprintf("%s.%s: omitempty server %v, client %v", path, name, f.omitempty, g.omitempty))
		}
		out = append(out, diffTypes(path+"."+name, s.Name()+"."+name, f.typ, g.typ)...)
	}
	names = names[:0]
	for name := range cf {
		if _, ok := sf[name]; !ok {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	for _, name := range names {
		out = append(out, fmt.Sprintf("%s: field %q is on the client only", path, name))
	}
	return out
}

// pendingClient lists the server fields Phase 4g Task 7 added that the Go client adds in Task 11 (client.LookupResult
// gains gate, and the gate-mode answer the rest; StoreResult, GenerateStart, BuildStatus and FunctionResult gain
// provenance). Each entry must still be a difference: remove it when the client has the field.
var pendingClient = map[string]bool{
	`lookupResponse: field "bundle" is on the server only`:          true,
	`lookupResponse: field "gate" is on the server only`:            true,
	`lookupResponse: field "reason" is on the server only`:          true,
	`lookupResponse: field "result" is on the server only`:          true,
	`lookupResponse: field "trail" is on the server only`:           true,
	`storeResponse: field "provenance" is on the server only`:       true,
	`generateResponse: field "provenance" is on the server only`:    true,
	`buildStatusResponse: field "provenance" is on the server only`: true,
	`getResponse: field "provenance" is on the server only`:         true,
}

func TestServerWireMatchesClient(t *testing.T) {
	pairs := []struct {
		name string
		s, c any
	}{
		{"getResponse", getResponse{}, client.FunctionResult{}},
		{"renderingJSON", renderingJSON{}, client.Rendering{}},
		{"lookupResponse", lookupResponse{}, client.LookupResult{}},
		{"storeResponse", storeResponse{}, client.StoreResult{}},
		{"failureJSON", failureJSON{}, client.Failure{}},
		{"buildResponse", buildResponse{}, client.BuildStart{}},
		{"generateResponse", generateResponse{}, client.GenerateStart{}},
		{"buildStatusResponse", buildStatusResponse{}, client.BuildStatus{}},
		{"buildError", buildError{}, client.BuildError{}},
		{"historyJSON", historyJSON{}, client.Attempt{}},
	}
	seen := map[string]bool{}
	for _, p := range pairs {
		t.Run(p.name, func(t *testing.T) {
			for _, d := range diffStructs(p.name, reflect.TypeOf(p.s), reflect.TypeOf(p.c)) {
				if pendingClient[d] {
					seen[d] = true
					continue
				}
				t.Error(d)
			}
		})
	}
	for d := range pendingClient {
		if !seen[d] {
			t.Errorf("pending client field is no longer a difference, remove it from pendingClient: %s", d)
		}
	}
}

type wireInner struct {
	X string `json:"x"`
}

type wireInnerInt struct {
	X int `json:"x"`
}

type wireBase struct {
	A string      `json:"a"`
	B *int        `json:"b"`
	C []int       `json:"c,omitempty"`
	D []wireInner `json:"d"`
}

// TestWireClientComparatorCatchesDifferences proves the comparator itself: every kind of difference is reported by name.
func TestWireClientComparatorCatchesDifferences(t *testing.T) {
	cases := []struct {
		name  string
		other any
		want  string
	}{
		{"client only", struct {
			A string      `json:"a"`
			B *int        `json:"b"`
			C []int       `json:"c,omitempty"`
			D []wireInner `json:"d"`
			E int         `json:"e"`
		}{}, `"e" is on the client only`},
		{"server only", struct {
			A string `json:"a"`
			B *int   `json:"b"`
			C []int  `json:"c,omitempty"`
		}{}, `"d" is on the server only`},
		{"kind", struct {
			A int         `json:"a"`
			B *int        `json:"b"`
			C []int       `json:"c,omitempty"`
			D []wireInner `json:"d"`
		}{}, "base.a:"},
		{"pointer", struct {
			A string      `json:"a"`
			B int         `json:"b"`
			C []int       `json:"c,omitempty"`
			D []wireInner `json:"d"`
		}{}, "base.b:"},
		{"omitempty", struct {
			A string      `json:"a"`
			B *int        `json:"b"`
			C []int       `json:"c"`
			D []wireInner `json:"d"`
		}{}, "base.c: omitempty"},
		{"element", struct {
			A string      `json:"a"`
			B *int        `json:"b"`
			C []string    `json:"c,omitempty"`
			D []wireInner `json:"d"`
		}{}, "base.c[]:"},
		{"nested", struct {
			A string         `json:"a"`
			B *int           `json:"b"`
			C []int          `json:"c,omitempty"`
			D []wireInnerInt `json:"d"`
		}{}, "base.d[].x:"},
	}
	if d := diffStructs("base", reflect.TypeOf(wireBase{}), reflect.TypeOf(wireBase{})); len(d) != 0 {
		t.Fatalf("identical types differ: %v", d)
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := diffStructs("base", reflect.TypeOf(wireBase{}), reflect.TypeOf(tc.other))
			if len(d) != 1 || !strings.Contains(d[0], tc.want) {
				t.Fatalf("differences = %v, want one containing %q", d, tc.want)
			}
		})
	}
}
