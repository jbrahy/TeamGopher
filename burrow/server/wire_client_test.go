package server

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/TeamGopher/burrow/client"
	"github.com/TeamGopher/burrow/gate"
)

// wireField is one JSON field of a struct.
type wireField struct {
	omitempty bool
	typ       reflect.Type
}

// wireFields lists the JSON fields of typ. The fields of an embedded struct without a json tag are promoted, as
// encoding/json does (client.GateResult embeds client.LookupResult); a field of the outer struct wins over a promoted
// one of the same name.
func wireFields(typ reflect.Type) (map[string]wireField, error) {
	out := map[string]wireField{}
	var promoted []reflect.Type
	for i := 0; i < typ.NumField(); i++ {
		f := typ.Field(i)
		tag, ok := f.Tag.Lookup("json")
		if !ok && f.Anonymous && f.Type.Kind() == reflect.Struct {
			promoted = append(promoted, f.Type)
			continue
		}
		if !ok || tag == "-" {
			return nil, fmt.Errorf("%s.%s has no json tag", typ, f.Name)
		}
		name, opts, _ := strings.Cut(tag, ",")
		out[name] = wireField{omitempty: strings.Contains(opts, "omitempty"), typ: f.Type}
	}
	for _, e := range promoted {
		inner, err := wireFields(e)
		if err != nil {
			return nil, err
		}
		for name, f := range inner {
			if _, ok := out[name]; !ok {
				out[name] = f
			}
		}
	}
	return out, nil
}

// allowedTimeAsString lists the one allowed kind difference: the server writes an RFC 3339 string where the client
// parses a time.Time.
var allowedTimeAsString = map[string]bool{
	"renderingJSON.verified_at":        true,
	"buildStatusResponse.created_at":   true,
	"buildStatusResponse.finished_at":  true,
	"provenanceRecordJSON.recorded_at": true,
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

// pendingClient lists server fields the Go client does not have yet. Each entry must still be a difference: remove it
// when the client gains the field. Phase 4g Task 11 emptied it (gate, result, reason, bundle, trail on lookup;
// provenance on store, generate, build status and get).
//
// Phase 4h Task 8 added the helper fields to the server; Task 11 teaches the client and empties the map again.
var pendingClient = map[string]bool{
	"getResponse.rendering[]: field \"bundle_version\" is on the server only":                  true,
	"getResponse.rendering[]: field \"helpers\" is on the server only":                         true,
	"renderingJSON: field \"bundle_version\" is on the server only":                            true,
	"renderingJSON: field \"helpers\" is on the server only":                                   true,
	"lookupResponse.rendering[]: field \"bundle_version\" is on the server only":               true,
	"lookupResponse.rendering[]: field \"helpers\" is on the server only":                      true,
	"storeResponse: field \"bundle_version\" is on the server only":                            true,
	"storeResponse: field \"helpers\" is on the server only":                                   true,
	"buildResponse.rendering[]: field \"bundle_version\" is on the server only":                true,
	"buildResponse.rendering[]: field \"helpers\" is on the server only":                       true,
	"generateResponse.rendering[]: field \"bundle_version\" is on the server only":             true,
	"generateResponse.rendering[]: field \"helpers\" is on the server only":                    true,
	"buildStatusResponse.rendering[]: field \"bundle_version\" is on the server only":          true,
	"buildStatusResponse.rendering[]: field \"helpers\" is on the server only":                 true,
	"lookupResponse.bundle[].helpers[]: server server.bundleHelperJSON, client jsontext.Value": true,
}

// pendingGateClient is pendingClient for TestWireParityGate: the differences Phase 4h Task 8 added, until Task 11.
var pendingGateClient = map[string]bool{
	"lookupResponse.bundle[].helpers[]: server server.bundleHelperJSON, client jsontext.Value": true,
	"lookupResponse.rendering[]: field \"bundle_version\" is on the server only":               true,
	"lookupResponse.rendering[]: field \"helpers\" is on the server only":                      true,
	"bundleJSON.helpers[]: server server.bundleHelperJSON, client jsontext.Value":              true,
}

func TestServerWireMatchesClient(t *testing.T) {
	pairs := []struct {
		name string
		s, c any
	}{
		{"getResponse", getResponse{}, client.FunctionResult{}},
		{"renderingJSON", renderingJSON{}, client.Rendering{}},
		{"lookupResponse", lookupResponse{}, client.GateResult{}},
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
	// An embedded struct's fields are promoted; an outer field hides a promoted one of the same name.
	if d := diffStructs("base", reflect.TypeOf(wireBase{}), reflect.TypeOf(struct {
		wireBase
		A string `json:"a"`
	}{})); len(d) != 0 {
		t.Fatalf("embedded fields not promoted: %v", d)
	}
	if d := diffStructs("base", reflect.TypeOf(wireBase{}), reflect.TypeOf(struct {
		wireInner
		B *int `json:"b"`
	}{})); len(d) != 4 {
		t.Fatalf("embedded struct with other fields: %v", d)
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

// TestWireParityGate compares the Phase 4g response types with the client's, field by field in both directions, and
// decodes every gate wire example into the client type with unknown fields refused, then re-encodes it: the JSON
// must come back unchanged.
func TestWireParityGate(t *testing.T) {
	pairs := []struct {
		name string
		s, c any
	}{
		{"lookupResponse", lookupResponse{}, client.GateResult{}},
		{"bundleJSON", bundleJSON{}, client.Bundle{}},
		{"bundleRootJSON", bundleRootJSON{}, client.BundleRoot{}},
		{"bundleFileJSON", bundleFileJSON{}, client.BundleFile{}},
		{"gate.Trail", gate.Trail{}, client.Trail{}},
		{"gate.TrailPin", gate.TrailPin{}, client.TrailPin{}},
		{"gate.TrailCandidate", gate.TrailCandidate{}, client.TrailCandidate{}},
		{"gate.VectorGate", gate.VectorGate{}, client.VectorGate{}},
		{"gate.CrossCheck", gate.CrossCheck{}, client.CrossCheck{}},
		{"gate.Verdict", gate.Verdict{}, client.Verdict{}},
		{"provenanceJSON", provenanceJSON{}, client.Provenance{}},
		{"provenanceRecordJSON", provenanceRecordJSON{}, client.ProvenanceRecord{}},
	}
	gateSeen := map[string]bool{}
	for _, p := range pairs {
		t.Run(p.name, func(t *testing.T) {
			for _, d := range diffStructs(p.name, reflect.TypeOf(p.s), reflect.TypeOf(p.c)) {
				if pendingGateClient[d] {
					gateSeen[d] = true
					continue
				}
				t.Error(d)
			}
		})
	}
	for d := range pendingGateClient {
		if !gateSeen[d] {
			t.Errorf("pending client field is no longer a difference, remove it from pendingGateClient: %s", d)
		}
	}
	examples := []struct {
		file string
		into func() any
	}{
		{"lookup_hit.json", func() any { return new(client.GateResult) }},
		{"lookup_miss.json", func() any { return new(client.GateResult) }},
		{"lookup_legacy.json", func() any { return new(client.GateResult) }},
		{"trail.json", func() any { return new(client.Trail) }},
		{"trail_cross_check.json", func() any { return new(client.Trail) }},
		{"trail_pinned.json", func() any { return new(client.Trail) }},
		{"provenance.json", func() any { return new(client.Provenance) }},
	}
	for _, ex := range examples {
		t.Run(ex.file, func(t *testing.T) {
			b, err := os.ReadFile(filepath.Join("testdata", "gate_wire", ex.file))
			if err != nil {
				t.Fatal(err)
			}
			v := ex.into()
			dec := json.NewDecoder(bytes.NewReader(b))
			dec.DisallowUnknownFields()
			if err := dec.Decode(v); err != nil {
				t.Fatalf("client decode: %v", err)
			}
			again, err := json.Marshal(v)
			if err != nil {
				t.Fatal(err)
			}
			var want, got any
			if err := json.Unmarshal(b, &want); err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal(again, &got); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(want, got) {
				t.Fatalf("round trip differs:\n got %s\nwant %s", again, b)
			}
		})
	}
}
