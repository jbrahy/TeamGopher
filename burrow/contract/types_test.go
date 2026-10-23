package contract

import (
	"reflect"
	"testing"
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
		{"empty record", "record{}"},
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
