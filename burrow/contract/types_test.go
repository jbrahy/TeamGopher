package contract

import (
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestParseTypeCanonical(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{"string", "string", "string"},
		{"int64", "int64", "int64"},
		{"float64", "float64", "float64"},
		{"bool", "bool", "bool"},
		{"bytes", "bytes", "bytes"},
		{"list", "list<string>", "list<string>"},
		{"map", "map<string,int64>", "map<string,int64>"},
		{"optional", "optional<bool>", "optional<bool>"},
		{"nested", "list<map<string,optional<int64>>>", "list<map<string,optional<int64>>>"},
		{"record sorted", "record{ b:int64, a:list< string > }", "record{a:list<string>,b:int64}"},
		{"record nested", "record{z:record{y:bool,x:bytes},a:string}", "record{a:string,z:record{x:bytes,y:bool}}"},
		{"case insensitive", "LIST<INT64>", "list<int64>"},
		{"case mixed", "String", "string"},
		{"case record", "Record{a:Optional<Float64>}", "record{a:optional<float64>}"},
		{"whitespace", " \n map < string ,\t list < bool > > \n", "map<string,list<bool>>"},
		{"whitespace around colon", "record{ a : string }", "record{a:string}"},
		{"empty record", "record{}", "record{}"},
		{"empty record with spaces", "record{ }", "record{}"},
		{"empty record with tabs and newlines", "record{\t\n \r}", "record{}"},
		{"empty record upper case", "RECORD{}", "record{}"},
		{"empty record padded", "  record  {  }  ", "record{}"},
		{"list of empty records", "list<record{}>", "list<record{}>"},
		{"optional empty record", "optional< record{ } >", "optional<record{}>"},
		{"map to empty records", "map<string,record{}>", "map<string,record{}>"},
		{"empty record field", "record{b:record{},a:record{ }}", "record{a:record{},b:record{}}"},
		{"empty record nested in nothing else", "list<optional<record{}>>", "list<optional<record{}>>"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ParseType(tt.in)
			if err != nil {
				t.Fatalf("ParseType(%q) error: %v", tt.in, err)
			}
			if s := got.String(); s != tt.want {
				t.Errorf("String() = %q, want %q", s, tt.want)
			}
			again, err := ParseType(got.String())
			if err != nil {
				t.Fatalf("round trip parse error: %v", err)
			}
			if !reflect.DeepEqual(again, got) {
				t.Errorf("round trip mismatch: %#v vs %#v", again, got)
			}
		})
	}
}

func TestParseTypeStructure(t *testing.T) {
	got, err := ParseType("map<string,optional<int64>>")
	if err != nil {
		t.Fatal(err)
	}
	if got.Kind != KindMap || got.Key == nil || got.Key.Kind != KindString {
		t.Fatalf("bad map key: %#v", got)
	}
	if got.Elem == nil || got.Elem.Kind != KindOptional || got.Elem.Elem.Kind != KindInt64 {
		t.Fatalf("bad map elem: %#v", got)
	}
	rec, err := ParseType("record{b:int64,a:string}")
	if err != nil {
		t.Fatal(err)
	}
	if rec.Kind != KindRecord || len(rec.Fields) != 2 || rec.Fields[0].Name != "a" || rec.Fields[1].Name != "b" {
		t.Fatalf("bad record: %#v", rec)
	}
}

func TestParseTypeRejects(t *testing.T) {
	tests := []struct {
		name string
		in   string
	}{
		{"empty", ""},
		{"blank", "   "},
		{"unknown scalar", "int32"},
		{"trailing garbage", "string x"},
		{"trailing punct", "list<string>>"},
		{"duplicate fields", "record{a:string,a:int64}"},
		{"list map key", "map<list<string>,int64>"},
		{"record map key", "map<record{a:string},int64>"},
		{"optional map key", "map<optional<string>,int64>"},
		{"uppercase field", "record{A:string}"},
		{"digit field", "record{1a:string}"},
		{"dash field", "record{a-b:string}"},
		{"missing colon", "record{a string}"},
		{"unclosed list", "list<string"},
		{"unclosed record", "record{a:string"},
		{"trailing comma record", "record{a:string,}"},
		{"only a comma", "record{,}"},
		{"leading comma record", "record{,a:string}"},
		{"two commas", "record{a:string,,b:bool}"},
		{"empty record then garbage", "record{} x"},
		{"empty record unclosed", "record{"},
		{"empty record with a colon", "record{:}"},
		{"empty record map key", "map<record{},int64>"},
		{"map one arg", "map<string>"},
		{"bare list", "list"},
		{"bare record", "record"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got, err := ParseType(tt.in); err == nil {
				t.Errorf("ParseType(%q) = %v, want error", tt.in, got)
			}
		})
	}
}

func nested(wrap func(string) string, n int) string {
	s := "string"
	for i := 0; i < n; i++ {
		s = wrap(s)
	}
	return s
}

func TestParseTypeDepthCap(t *testing.T) {
	wraps := map[string]func(string) string{
		"list":     func(s string) string { return "list<" + s + ">" },
		"optional": func(s string) string { return "optional<" + s + ">" },
		"map":      func(s string) string { return "map<string," + s + ">" },
		"record":   func(s string) string { return "record{a:" + s + "}" },
	}
	for name, w := range wraps {
		t.Run(name, func(t *testing.T) {
			if _, err := ParseType(nested(w, 32)); err != nil {
				t.Fatalf("32 levels: %v", err)
			}
			_, err := ParseType(nested(w, 33))
			if err == nil || !strings.Contains(err.Error(), "type nesting deeper than 32") {
				t.Fatalf("33 levels: err = %v", err)
			}
		})
	}
}

func TestParseTypeLengthCap(t *testing.T) {
	big := strings.Repeat("list<", 4<<20/5)
	var err error
	start := time.Now()
	allocs := testing.AllocsPerRun(3, func() { _, err = ParseType(big) })
	if err == nil || !strings.Contains(err.Error(), "type longer than 1024 bytes") {
		t.Fatalf("err = %v", err)
	}
	if d := time.Since(start); d > time.Second {
		t.Errorf("took %v", d)
	}
	if allocs > 10 {
		t.Errorf("allocs = %v", allocs)
	}
	if _, err := ParseType(strings.Repeat(" ", 1020) + "bool"); err != nil {
		t.Errorf("1024 bytes: %v", err)
	}
	if _, err := ParseType(strings.Repeat(" ", 1021) + "bool"); err == nil {
		t.Error("1025 bytes accepted")
	}
}

func TestEmptyRecordStructure(t *testing.T) {
	a, err := ParseType("record{}")
	if err != nil {
		t.Fatal(err)
	}
	b, err := ParseType("record{ }")
	if err != nil {
		t.Fatal(err)
	}
	if a.Kind != KindRecord || len(a.Fields) != 0 || !reflect.DeepEqual(a, b) {
		t.Fatalf("empty record: %#v vs %#v", a, b)
	}
	// An empty record is not a record with a field, and is not any other type.
	one, _ := ParseType("record{a:string}")
	if a.String() == one.String() || a.String() == "list<string>" || reflect.DeepEqual(a, one) {
		t.Errorf("empty record equals something else: %q %q", a.String(), one.String())
	}
	// Its canonical form is stable: the writer and the parser agree on it.
	if a.String() != "record{}" {
		t.Errorf("canonical %q", a.String())
	}
}

// The depth cap counts an empty record like any other record: 32 levels are accepted, 33 are not.
func TestEmptyRecordDepth(t *testing.T) {
	inner := "record{}"
	wrap := func(s string) string { return "list<" + s + ">" }
	deep := inner
	for i := 0; i < 31; i++ { // record{} itself is level 32
		deep = wrap(deep)
	}
	if _, err := ParseType(deep); err != nil {
		t.Fatalf("32 levels ending in record{}: %v", err)
	}
	_, err := ParseType(wrap(deep))
	if err == nil || !strings.Contains(err.Error(), "type nesting deeper than 32") {
		t.Fatalf("33 levels ending in record{}: %v", err)
	}
	// And inside a record field: record{a:record{a:...record{}}}.
	rec := inner
	for i := 0; i < 31; i++ {
		rec = "record{a:" + rec + "}"
	}
	if _, err := ParseType(rec); err != nil {
		t.Fatalf("32 nested records ending empty: %v", err)
	}
	if _, err := ParseType("record{a:" + rec + "}"); err == nil {
		t.Fatal("33 nested records ending empty were accepted")
	}
}

// A contract with record{} as an input and an output has a key, the key does not depend on how the type was
// spelled, and it differs from the key of the same contract with another type.
func TestEmptyRecordKey(t *testing.T) {
	mk := func(out string) Contract {
		return Contract{Verb: "Log", Object: "Log.Line", Inputs: []Param{{Name: "text", Type: "string"}}, Outputs: []string{out},
			Effects: []string{}, Traits: []string{}, Failures: []string{}}
	}
	k1, err := mk("record{}").Key()
	if err != nil {
		t.Fatal(err)
	}
	k2, err := mk(" Record{ } ").Key()
	if err != nil {
		t.Fatal(err)
	}
	k3, err := mk("string").Key()
	if err != nil {
		t.Fatal(err)
	}
	k4, err := mk("record{a:string}").Key()
	if err != nil {
		t.Fatal(err)
	}
	if k1 != k2 {
		t.Errorf("spelling changed the key: %v vs %v", k1, k2)
	}
	if k1.Hash == k3.Hash || k1.Hash == k4.Hash || k3.Hash == k4.Hash {
		t.Errorf("keys collide: %s %s %s", k1.Hash, k3.Hash, k4.Hash)
	}
	in := mk("string")
	in.Inputs = []Param{{Name: "payload", Type: "record{}"}}
	if _, err := in.Key(); err != nil {
		t.Errorf("record{} as an input: %v", err)
	}
	if err := mk("record{}").Validate(); err != nil {
		t.Errorf("Validate: %v", err)
	}
}
