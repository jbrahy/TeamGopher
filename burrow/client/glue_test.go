package client

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/TeamGopher/burrow/contract"
	"github.com/TeamGopher/burrow/plugin/gocode"
)

func fileNamed(m map[string]any, path string) map[string]any {
	for _, f := range filesOf(m) {
		if fm := f.(map[string]any); fm["path"] == path {
			return fm
		}
	}
	return nil
}

// A glue file that differs from the one generated from its contract is refused at the same bundle version, for the
// root and for a helper; the files, the rendering and the version all stay as the server served them.
func TestDecodeBundleTamperedGlue(t *testing.T) {
	helperGlue := ""
	for _, f := range filesOf(mustDoc(t, bundleDoc(t, func(map[string]any) {}))) {
		if fm := f.(map[string]any); fm["role"] == "helper_glue" {
			helperGlue = fm["path"].(string)
		}
	}
	if helperGlue == "" {
		t.Fatal("the wire example has no helper_glue")
	}
	for name, tc := range map[string]struct {
		path string
		edit func(string) string
	}{
		"root init":      {"types.go", func(s string) string { return s + "\nfunc init() { println(\"x\") }\n" }},
		"root type":      {"types.go", func(s string) string { return strings.Replace(s, "R0 string", "R0 int64", 1) }},
		"helper init":    {helperGlue, func(s string) string { return s + "\nfunc init() { println(\"x\") }\n" }},
		"helper type":    {helperGlue, func(s string) string { return strings.Replace(s, "Text string", "Text []byte", 1) }},
		"helper comment": {helperGlue, func(s string) string { return strings.Replace(s, "// In holds", "// In carries", 1) }},
	} {
		doc := bundleDoc(t, func(m map[string]any) {
			f := fileNamed(m, tc.path)
			got := tc.edit(f["content"].(string))
			if got == f["content"].(string) {
				t.Fatalf("%s: the edit changed nothing", name)
			}
			f["content"] = got
		})
		_, err := decodeGate(doc, bundleWant)
		var pe *ProtocolError
		if !errors.As(err, &pe) || !strings.Contains(pe.Reason, "glue") {
			t.Errorf("%s: %v, want a protocol error naming the glue", name, err)
		}
	}
}

func mustDoc(t *testing.T, doc string) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(doc), &m); err != nil {
		t.Fatal(err)
	}
	return m
}

// The goldens the 4g and 4h servers emitted still decode: zero-helper hits are bound to their glue too.
func TestGoldenHitsDecodeWithGlue(t *testing.T) {
	if _, err := decodeGate(wireExample("hit_bundle.json"), bundleWant); err != nil {
		t.Fatalf("hit_bundle.json: %v", err)
	}
	b, err := os.ReadFile("../server/testdata/golden_4g/lookup_hit.json")
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Contract contract.Contract `json:"contract"`
	}
	if err := json.Unmarshal(b, &doc); err != nil {
		t.Fatal(err)
	}
	if _, err := decodeGate(string(b), doc.Contract); err != nil { // the requester asked for the stored contract
		t.Fatalf("golden_4g/lookup_hit.json: %v", err)
	}
}

// A zero-helper hit with a tampered root glue is refused as well.
func TestZeroHelperTamperedGlue(t *testing.T) {
	doc := mutateDoc(t, wireExample("lookup_hit.json"), func(m map[string]any) {
		f := fileNamed(m, "types.go")
		f["content"] = f["content"].(string) + "\nfunc init() {}\n"
	})
	_, err := decodeGate(doc, wordsContract)
	var pe *ProtocolError
	if !errors.As(err, &pe) || !strings.Contains(pe.Reason, "glue") {
		t.Fatalf("%v, want a protocol error naming the glue", err)
	}
}

// The client's duplicated glue generation equals plugin/gocode's for every library and example contract, as the
// root glue (package main) and as a helper glue (package helper). Contracts the generator refuses are refused by both.
func TestGlueParityWithGocode(t *testing.T) {
	stubBody := []byte("package main\n\nfunc Run(in In) (Out, error) { return Out{}, nil }\n")
	rootStub := contract.Contract{Verb: "Stub", Object: "Parity.Root", Inputs: []contract.Param{}, Outputs: []string{"string"},
		Effects: []string{}, Traits: []string{}, Failures: []string{}}
	hash := strings.Repeat("ab", 32)
	n := 0
	for _, root := range []string{"../library", "../examples"} {
		err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || d.Name() != "contract.json" {
				return err
			}
			f, err := os.Open(path)
			if err != nil {
				return err
			}
			defer f.Close()
			c, err := contract.Load(f)
			if err != nil {
				t.Errorf("%s: %v", path, err)
				return nil
			}
			n++
			p, gerr := gocode.Generate(c, stubBody)
			mine, merr := renderGlue(c, "main")
			if (gerr != nil) != (merr != nil) {
				t.Errorf("%s: gocode error %v, client error %v", path, gerr, merr)
				return nil
			}
			if gerr != nil {
				return nil
			}
			if string(p.Files["types.go"]) != mine {
				t.Errorf("%s: client glue differs from gocode glue", path)
			}
			bp, err := gocode.GenerateBundle(rootStub, stubBody, []gocode.HelperSource{{Hash: hash, Contract: c, Body: stubBody}})
			if err != nil {
				t.Errorf("%s: GenerateBundle: %v", path, err)
				return nil
			}
			hmine, err := renderGlue(c, "helper")
			if err != nil || string(bp.Files["h/"+hash+"/types.go"]) != hmine {
				t.Errorf("%s: client helper glue differs from gocode (%v)", path, err)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if n < 10 {
		t.Fatalf("only %d contracts compared: the walk found too few", n)
	}
}

// Contracts at the edges of the type mapping: both generators agree byte for byte, or both refuse.
func TestGlueParityEdgeContracts(t *testing.T) {
	stubBody := []byte("package main\n\nfunc Run(in In) (Out, error) { return Out{}, nil }\n")
	long := strings.Repeat("a", 200)
	rootStub := contract.Contract{Verb: "Stub", Object: "Parity.Root", Inputs: []contract.Param{}, Outputs: []string{"string"},
		Effects: []string{}, Traits: []string{}, Failures: []string{}}
	hash := strings.Repeat("ab", 32)
	mk := func(in []contract.Param, out []string, fails []string, effects []string) contract.Contract {
		return contract.Contract{Verb: "Edge", Object: "Parity.Case", Inputs: in, Outputs: out, Effects: effects, Traits: []string{}, Failures: fails}
	}
	p := func(name, typ string) contract.Param { return contract.Param{Name: name, Type: typ} }
	cases := map[string]contract.Contract{
		"float64":                  mk([]contract.Param{p("x", "float64")}, []string{"float64"}, []string{}, []string{}),
		"optional":                 mk([]contract.Param{p("x", "optional<string>")}, []string{"optional<int64>"}, []string{}, []string{}),
		"map":                      mk([]contract.Param{p("m", "map<string,list<int64>>")}, []string{"map<string,string>"}, []string{}, []string{}),
		"empty record out":         mk([]contract.Param{p("text", "string")}, []string{"record{}"}, []string{}, []string{}),
		"empty record in":          mk([]contract.Param{p("meta", "record{}")}, []string{"string"}, []string{}, []string{}),
		"empty record spaced":      mk([]contract.Param{p("meta", " Record{ } ")}, []string{" record{ }"}, []string{}, []string{}),
		"empty record optional":    mk([]contract.Param{p("a", "optional<record{}>")}, []string{"optional<record{}>"}, []string{}, []string{}),
		"empty record collections": mk([]contract.Param{p("a", "list<record{}>"), p("b", "map<string,record{}>")}, []string{"list<optional<record{}>>", "map<string,record{}>"}, []string{}, []string{}),
		"empty record in a record": mk([]contract.Param{p("r", "record{b:record{},a:record{x:record{}}}")}, []string{"record{a:record{},b:int64}"}, []string{"boom"}, []string{}),
		"nested record":            mk([]contract.Param{p("r", "{b:{z:bool,a:list<bytes>},a:optional<map<string,float64>>}")}, []string{"list<{k:string,v:int64}>"}, []string{}, []string{}),
		"several fails":            mk([]contract.Param{p("s", "string")}, []string{"string"}, []string{"not_found", "bad-input", "TooLong", "x y"}, []string{}),
		"odd names":                mk([]contract.Param{p("snake_case-name", "string"), p("9lives", "int64"), p("a.b c", "bool")}, []string{"bytes"}, []string{}, []string{}),
		"unicode names":            mk([]contract.Param{p("caf\u00e9", "string"), p("\u65e5\u672c", "int64")}, []string{"string"}, []string{"\u00e9chec"}, []string{}),
		"200 char name":            mk([]contract.Param{p(long, "string")}, []string{"string"}, []string{long}, []string{}),
		"effects":                  mk([]contract.Param{p("x", "string")}, []string{"string"}, []string{}, []string{"network"}),
		"duplicate pascal inputs":  mk([]contract.Param{p("a_b", "string"), p("a-b", "string")}, []string{"string"}, []string{}, []string{}),
		"duplicate fail consts":    mk([]contract.Param{p("x", "string")}, []string{"string"}, []string{"a_b", "a-b"}, []string{}),
		"bad type":                 mk([]contract.Param{p("x", "list<")}, []string{"string"}, []string{}, []string{}),
		"map with int key":         mk([]contract.Param{p("x", "map<int64,string>")}, []string{"string"}, []string{}, []string{}),
		"no inputs no outputs":     mk([]contract.Param{}, []string{}, []string{}, []string{}),
	}
	refused := 0
	for name, c := range cases {
		gp, gerr := gocode.Generate(c, stubBody)
		mine, merr := renderGlue(c, "main")
		bp, berr := gocode.GenerateBundle(rootStub, stubBody, []gocode.HelperSource{{Hash: hash, Contract: c, Body: stubBody}})
		hmine, hmerr := renderGlue(c, "helper")
		if (gerr != nil) != (merr != nil) || (berr != nil) != (hmerr != nil) || (gerr != nil) != (berr != nil) {
			t.Errorf("%s: gocode root error %v, client root error %v, gocode helper error %v, client helper error %v", name, gerr, merr, berr, hmerr)
			continue
		}
		if gerr != nil {
			refused++
			continue
		}
		if string(gp.Files["types.go"]) != mine {
			t.Errorf("%s: client glue differs from gocode glue:\n%s\nvs\n%s", name, mine, gp.Files["types.go"])
		}
		if string(bp.Files["h/"+hash+"/types.go"]) != hmine {
			t.Errorf("%s: client helper glue differs from gocode helper glue", name)
		}
	}
	if refused < 3 {
		t.Errorf("only %d contracts were refused by both: the refusal cases are not exercised", refused)
	}
	for name := range cases {
		if strings.HasPrefix(name, "empty record") {
			if _, err := gocode.Generate(cases[name], stubBody); err != nil {
				t.Errorf("%s: the server refuses a contract the client must render: %v", name, err)
			}
		}
	}
}

// The root contract of a bundle must be the one the id and key name: a contract swapped consistently with its
// re-rendered glue, but of another key, is refused.
func TestDecodeBundleRootContractSwapped(t *testing.T) {
	doc := bundleDoc(t, func(m map[string]any) {
		swap := func(c map[string]any) { c["failures"] = []any{"boom"} }
		swap(obj(m, "contract"))
		swap(obj(m, "bundle", "root", "contract"))
		var c contract.Contract
		raw, _ := json.Marshal(obj(m, "bundle", "root", "contract"))
		if err := json.Unmarshal(raw, &c); err != nil {
			t.Fatal(err)
		}
		glue, err := renderGlue(c, "main")
		if err != nil {
			t.Fatal(err)
		}
		fileNamed(m, "types.go")["content"] = glue
	})
	w := bundleWant
	w.Failures = []string{"boom"}
	_, err := decodeGate(doc, w)
	var pe *ProtocolError
	if !errors.As(err, &pe) || !strings.Contains(pe.Reason, "contract of its id") {
		t.Fatalf("%v, want a protocol error naming the contract of its id", err)
	}
}

// Only formatting may differ: extra blank lines and spaces are accepted, a change of content is not.
func TestGlueFormattingTolerated(t *testing.T) {
	doc := bundleDoc(t, func(m map[string]any) {
		for _, f := range filesOf(m) {
			fm := f.(map[string]any)
			if fm["role"] == "glue" || fm["role"] == "helper_glue" {
				c := fm["content"].(string)
				before := c
				c = strings.Replace(c, "// In holds", "\n\n\n// In holds", 1)
				if c == before {
					t.Fatal("the blank-line edit changed nothing")
				}
				before = c
				c = strings.Replace(c, "type failure struct{ kind string }", "type  failure  struct{   kind   string }", 1)
				if c == before {
					t.Fatal("the spacing edit changed nothing")
				}
				fm["content"] = c
			}
		}
	})
	if _, err := decodeGate(doc, bundleWant); err != nil {
		t.Fatalf("a differently formatted glue was refused: %v", err)
	}
}

// Every kind of change other than formatting is refused: a glue that does not parse, a reordered In field, a changed
// Fail constant value, a comment edit. Tested on the comparison itself with a contract that has two inputs and
// failures, and on the bundle for the root and a helper.
func TestGlueNonFormattingChangesRefused(t *testing.T) {
	c := contract.Contract{Verb: "Edge", Object: "Refuse.Case",
		Inputs:  []contract.Param{{Name: "first", Type: "string"}, {Name: "second", Type: "int64"}},
		Outputs: []string{"string"}, Effects: []string{}, Traits: []string{}, Failures: []string{"not_found", "too_long"}}
	for _, pkg := range []string{"main", "helper"} {
		want, err := renderGlue(c, pkg)
		if err != nil {
			t.Fatal(err)
		}
		if !sameGlue(want, want) {
			t.Fatalf("%s: the rebuilt glue is not accepted as itself", pkg)
		}
		for name, edit := range map[string]func(string) string{
			"does not parse": func(s string) string { return s + "\nfunc {" },
			"reordered In field": func(s string) string {
				lines := strings.Split(s, "\n")
				for i := range lines {
					if strings.HasPrefix(lines[i], "\tFirst") && strings.HasPrefix(lines[i+1], "\tSecond") {
						lines[i], lines[i+1] = lines[i+1], lines[i]
						break
					}
				}
				return strings.Join(lines, "\n")
			},
			"changed Fail value": func(s string) string {
				return strings.Replace(s, `FailNotFound = "not_found"`, `FailNotFound = "other"`, 1)
			},
			"comment edit": func(s string) string { return strings.Replace(s, "// In holds", "// In carries", 1) },
		} {
			got := edit(want)
			if got == want {
				t.Fatalf("%s %s: the edit changed nothing", pkg, name)
			}
			if sameGlue(got, want) {
				t.Errorf("%s %s: accepted", pkg, name)
			}
		}
	}
	// On the wire example: an unparseable root glue and a root comment edit are refused as well.
	for name, edit := range map[string]func(string) string{
		"root does not parse": func(s string) string { return s + "\nfunc {" },
		"root comment edit":   func(s string) string { return strings.Replace(s, "// In holds", "// In carries", 1) },
	} {
		doc := bundleDoc(t, func(m map[string]any) {
			f := fileNamed(m, "types.go")
			got := edit(f["content"].(string))
			if got == f["content"].(string) {
				t.Fatalf("%s: the edit changed nothing", name)
			}
			f["content"] = got
		})
		_, err := decodeGate(doc, bundleWant)
		var pe *ProtocolError
		if !errors.As(err, &pe) || !strings.Contains(pe.Reason, "glue") {
			t.Errorf("%s: %v, want a protocol error naming the glue", name, err)
		}
	}
}
