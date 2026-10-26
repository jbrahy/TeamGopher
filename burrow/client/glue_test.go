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
