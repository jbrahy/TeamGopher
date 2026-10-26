package client

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/TeamGopher/burrow/contract"
	"github.com/TeamGopher/burrow/gate"
	"github.com/TeamGopher/burrow/seed"
	"github.com/TeamGopher/burrow/vector"
)

// bundleWant is the requester contract of the bundle wire example: the root's own, so the maps are the identity.
var bundleWant = contract.Contract{Verb: "Convert", Object: "String.BundleRoot", Inputs: []contract.Param{{Name: "text", Type: "string"}},
	Outputs: []string{"string"}, Effects: []string{}, Traits: []string{}, Failures: []string{}}

func bundleDoc(t *testing.T, fn func(m map[string]any)) string {
	t.Helper()
	return mutateDoc(t, wireExample("hit_bundle.json"), fn)
}

func bundleOf(m map[string]any) map[string]any { return m["bundle"].(map[string]any) }

func helpersOf(m map[string]any) []any { return bundleOf(m)["helpers"].([]any) }

func filesOf(m map[string]any) []any { return bundleOf(m)["files"].([]any) }

func TestDecodeBundleHelpers(t *testing.T) {
	g, err := decodeGate(wireExample("hit_bundle.json"), bundleWant)
	if err != nil {
		t.Fatal(err)
	}
	b := g.Bundle
	if len(b.Helpers) != 2 || len(b.Files) != 6 {
		t.Fatalf("%d helpers %d files", len(b.Helpers), len(b.Files))
	}
	direct := 0
	for _, h := range b.Helpers {
		if h.Direct {
			direct++
		}
		if h.Contract == nil || h.Lang != "go" || h.ImportPath != "burrowfn/h/"+hashOfID(h.ID) {
			t.Fatalf("helper %+v", h)
		}
	}
	if direct != 1 {
		t.Fatalf("%d direct helpers", direct)
	}
	r := g.Rendering
	if len(r.Helpers) != 1 || r.BundleVersion != b.Version {
		t.Fatalf("rendering %+v", r)
	}
}

func TestDecodeBundleProtocolErrors(t *testing.T) {
	helperBody := func(m map[string]any) map[string]any {
		for _, f := range filesOf(m) {
			if f.(map[string]any)["role"] == "helper" {
				return f.(map[string]any)
			}
		}
		t.Fatal("no helper file")
		return nil
	}
	cases := []struct {
		name string
		edit func(m map[string]any)
		want string
	}{
		{"unknown role", func(m map[string]any) { helperBody(m)["role"] = "weird" }, "role"},
		{"nested path of another shape", func(m map[string]any) { helperBody(m)["path"] = "h/x/body.go" }, "path"},
		{"dot dot", func(m map[string]any) { helperBody(m)["path"] = "h/../body.go" }, "path"},
		{"leading dot dot", func(m map[string]any) { helperBody(m)["path"] = "../body.go" }, "path"},
		{"extra file in a helper directory", func(m map[string]any) {
			h := helperBody(m)
			m["bundle"].(map[string]any)["files"] = append(filesOf(m), map[string]any{
				"path": strings.Replace(h["path"].(string), "body.go", "extra.go", 1), "role": "helper", "content": "package helper\n"})
		}, "path"},
		{"missing helper_glue", func(m map[string]any) {
			var keep []any
			for _, f := range filesOf(m) {
				if f.(map[string]any)["role"] != "helper_glue" {
					keep = append(keep, f)
				}
			}
			bundleOf(m)["files"] = keep[:len(keep)-1+1]
		}, "helper_glue"},
		{"helper version", func(m map[string]any) { helpersOf(m)[0].(map[string]any)["version"] = "bv1-" + strings.Repeat("0", 64) }, "version"},
		{"root version", func(m map[string]any) { bundleOf(m)["version"] = "bv1-" + strings.Repeat("0", 64) }, "version"},
		{"content hash", func(m map[string]any) { helpersOf(m)[0].(map[string]any)["content_hash"] = strings.Repeat("0", 64) }, "content_hash"},
		{"helper body changed", func(m map[string]any) { helperBody(m)["content"] = helperBody(m)["content"].(string) + "// x\n" }, "content_hash"},
		{"helper body package", func(m map[string]any) {
			c := helperBody(m)["content"].(string)
			helperBody(m)["content"] = strings.Replace(c, "package helper", "package main", 1)
		}, "package"},
		{"dangling requires", func(m map[string]any) {
			helpersOf(m)[0].(map[string]any)["requires"] = []any{"text/nothing/there@" + strings.Repeat("a", 64)}
		}, "requires"},
		{"self requires", func(m map[string]any) {
			e := helpersOf(m)[0].(map[string]any)
			e["requires"] = []any{e["id"]}
		}, "cycle"},
		{"cycle", func(m map[string]any) {
			a, b := helpersOf(m)[0].(map[string]any), helpersOf(m)[1].(map[string]any)
			a["requires"], b["requires"] = []any{b["id"]}, []any{a["id"]}
		}, "cycle"},
		{"unsorted ids", func(m map[string]any) {
			h := helpersOf(m)
			h[0], h[1] = h[1], h[0]
		}, "sorted"},
		{"repeated id", func(m map[string]any) {
			h := helpersOf(m)
			h[1] = h[0]
		}, "sorted"},
		{"import path", func(m map[string]any) {
			helpersOf(m)[0].(map[string]any)["import_path"] = "burrowfn/h/" + strings.Repeat("a", 64)
		}, "import_path"},
		{"lang", func(m map[string]any) { helpersOf(m)[0].(map[string]any)["lang"] = "python" }, "lang"},
		{"no direct helper", func(m map[string]any) {
			for _, h := range helpersOf(m) {
				h.(map[string]any)["direct"] = false
			}
		}, "direct"},
		{"id and key differ", func(m map[string]any) { helpersOf(m)[0].(map[string]any)["key"] = "other/path@123456789abc" }, "key"},
		{"rendering helpers", func(m map[string]any) {
			obj(m, "rendering")["helpers"].([]any)[0].(map[string]any)["pin"] = "bv1-" + strings.Repeat("0", 64)
		}, "rendering.helpers"},
		{"rendering bundle_version", func(m map[string]any) { obj(m, "rendering")["bundle_version"] = "bv1-" + strings.Repeat("0", 64) }, "bundle_version"},
		{"rendering without helpers", func(m map[string]any) {
			delete(obj(m, "rendering"), "helpers")
			delete(obj(m, "rendering"), "bundle_version")
		}, "rendering"},
		{"17 helpers", func(m map[string]any) {
			var hs []any
			for i := 0; i < 17; i++ {
				e := map[string]any{}
				for k, v := range helpersOf(m)[0].(map[string]any) {
					e[k] = v
				}
				e["id"] = fmt.Sprintf("string/helper/convert@%064x", i)
				hs = append(hs, e)
			}
			bundleOf(m)["helpers"] = hs
		}, "more than 16"},
	}
	for _, c := range cases {
		_, err := decodeGate(bundleDoc(t, c.edit), bundleWant)
		if err == nil {
			t.Errorf("%s: accepted", c.name)
			continue
		}
		var pe *ProtocolError
		if !errors.As(err, &pe) || !strings.Contains(pe.Reason, c.want) {
			t.Errorf("%s: %v, want a protocol error mentioning %q", c.name, err, c.want)
		}
	}
	// a hit with no helpers must not carry helper files
	zero := mutateDoc(t, wireExample("lookup_hit.json"), func(m map[string]any) {
		b := bundleOf(m)
		b["files"] = append(b["files"].([]any), map[string]any{"path": "h/" + strings.Repeat("a", 64) + "/body.go", "role": "helper", "content": "package helper\n"})
	})
	if _, err := decodeGate(zero, wordsContract); err == nil {
		t.Error("a helper file without helpers was accepted")
	}
}

// Every Phase 4g answer decodes as it did: the server's own 4g hit, written before Phase 4h.
func TestDecodeZeroHelperUnchanged(t *testing.T) {
	b, err := os.ReadFile("../server/testdata/golden_4g/lookup_hit.json")
	if err != nil {
		t.Fatal(err)
	}
	f, err := os.Open("../examples/hmac/contract.json")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	want, err := contract.Load(f)
	if err != nil {
		t.Fatal(err)
	}
	g, err := decodeGate(string(b), want)
	if err != nil {
		t.Fatal(err)
	}
	if len(g.Bundle.Helpers) != 0 || g.Rendering.Helpers != nil || g.Rendering.BundleVersion != "" {
		t.Fatalf("helpers appeared: %+v", g.Bundle.Helpers)
	}
	// a rendering that carries only one of the two conditional fields is refused
	for name, edit := range map[string]func(m map[string]any){
		"helpers alone":        func(m map[string]any) { obj(m, "rendering")["helpers"] = []any{} },
		"bundle_version alone": func(m map[string]any) { obj(m, "rendering")["bundle_version"] = "bv1-" + strings.Repeat("0", 64) },
	} {
		if _, err := decodeGate(mutateDoc(t, wireExample("lookup_hit.json"), edit), wordsContract); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestBundleVersionOfMatchesServer(t *testing.T) {
	h := strings.Repeat("ab", 32)
	d1 := versionDep{strings.Repeat("1", 64), "bv1-" + strings.Repeat("11", 32)}
	d2 := versionDep{strings.Repeat("2", 64), "bv1-" + strings.Repeat("22", 32)}
	for _, deps := range [][]versionDep{nil, {d1}, {d1, d2}, {d2, d1}} {
		got, err := bundleVersionOf(h, deps)
		if err != nil {
			t.Fatal(err)
		}
		var gd []gate.BundleDep
		for _, d := range deps {
			gd = append(gd, gate.BundleDep{Hash: d.hash, Version: d.version})
		}
		want, err := gate.BundleVersionOf(h, gd)
		if err != nil || got != want {
			t.Fatalf("deps %v: client %s server %s (%v)", deps, got, want, err)
		}
	}
	if _, err := bundleVersionOf(h, []versionDep{d1, d1}); err == nil {
		t.Error("a repeated hash was accepted")
	}
	if plain, _ := bundleVersionOf(h, nil); plain != bundleVersion(h) {
		t.Error("no helpers differs from the 4g version")
	}
}

// ---- Relocate ----

func TestRelocateRewritesOnlyThePackageAndImports(t *testing.T) {
	h1, h2 := strings.Repeat("a", 64), strings.Repeat("b", 64)
	root := "// Package main stays a comment: package main\npackage main\n\nimport (\n\t\"strings\"\n\n\tone \"burrowfn/h/" + h1 +
		"\"\n)\n\nconst s = \"package main burrowfn/h/" + h2 + "\"\n\nfunc Run() string { return strings.ToUpper(one.Run()) }\n"
	helper := "package helper\n\nimport two \"burrowfn/h/" + h2 + "\"\n\nfunc Run() string { return two.Run() }\n"
	b := &Bundle{Files: []BundleFile{
		{Path: "body.go", Role: "root", Content: root},
		{Path: "types.go", Role: "glue", Content: "package main\n\ntype In struct{}\n"},
		{Path: "h/" + h1 + "/body.go", Role: "helper", Content: helper},
		{Path: "h/" + h1 + "/types.go", Role: "helper_glue", Content: "package helper\n"},
	}}
	out, err := b.Relocate("example.com/app/leaves/x", "x")
	if err != nil {
		t.Fatal(err)
	}
	wantRoot := strings.Replace(strings.Replace(root, "\npackage main\n", "\npackage x\n", 1),
		`one "burrowfn/h/`+h1+`"`, `one "example.com/app/leaves/x/h/`+h1+`"`, 1)
	if out[0].Content != wantRoot {
		t.Fatalf("root:\n%s\nwant:\n%s", out[0].Content, wantRoot)
	}
	if out[1].Content != "package x\n\ntype In struct{}\n" {
		t.Fatalf("glue %q", out[1].Content)
	}
	wantHelper := strings.Replace(helper, `"burrowfn/h/`+h2+`"`, `"example.com/app/leaves/x/h/`+h2+`"`, 1)
	if out[2].Content != wantHelper || out[3].Content != "package helper\n" {
		t.Fatalf("helper files %q %q", out[2].Content, out[3].Content)
	}
	for i := range out {
		if out[i].Path != b.Files[i].Path || out[i].Role != b.Files[i].Role {
			t.Fatalf("file %d changed path or role", i)
		}
	}
	if b.Files[0].Content != root {
		t.Fatal("Relocate changed the bundle")
	}
	for name, args := range map[string][2]string{
		"empty prefix": {"", "x"}, "quote in prefix": {`a"b`, "x"}, "space in prefix": {"a b", "x"}, "trailing slash": {"a/", "x"},
		"leading slash": {"/a", "x"}, "dot dot": {"a/../b", "x"}, "newline": {"a\nb", "x"}, "empty package": {"a", ""},
		"blank package": {"a", "_"}, "keyword package": {"a", "func"}, "package with a dash": {"a", "x-y"},
	} {
		if _, err := b.Relocate(args[0], args[1]); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	bad := &Bundle{Files: []BundleFile{{Path: "../body.go", Role: "root", Content: "package main\n"}}}
	if _, err := bad.Relocate("a", "x"); err == nil {
		t.Error("an unsafe path was accepted")
	}
	bad = &Bundle{Files: []BundleFile{{Path: "body.go", Role: "root", Content: "package main\nimport \"burrowfn/x\"\n"}}}
	if _, err := bad.Relocate("a", "x"); err == nil {
		t.Error("an import under burrowfn that is not a helper was accepted")
	}
	bad = &Bundle{Files: []BundleFile{{Path: "body.go", Role: "root", Content: "not go"}}}
	if _, err := bad.Relocate("a", "x"); err == nil {
		t.Error("an unparseable file was accepted")
	}
}

func sha(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// The screaming bundle (the root over the library snakecase helper), relocated under a caller's module, compiles and
// runs there.
func TestRelocate(t *testing.T) {
	goBin, skip := seed.LocalGo()
	if testing.Short() || skip != "" {
		t.Skip("needs the local Go toolchain")
	}
	read := func(parts ...string) string {
		b, err := os.ReadFile(filepath.Join(parts...))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	load := func(path string) contract.Contract {
		c, err := contract.Load(strings.NewReader(read(path)))
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	lib := filepath.Join("..", "library", "string", "snakecase", "convert")
	hc, hbody := load(filepath.Join(lib, "contract.json")), read(lib, "body.go.txt")
	hk, err := hc.Key()
	if err != nil {
		t.Fatal(err)
	}
	pin, err := gate.BundleVersion(sha(hbody))
	if err != nil {
		t.Fatal(err)
	}
	h := gate.Helper{Key: hk, Contract: hc, Version: 1, Body: hbody, ContentHash: sha(hbody), BehaviorHash: sha(hbody), Pin: pin, Direct: true}
	ex := filepath.Join("..", "examples", "bundle", "screaming")
	files, err := gate.BundleFiles(load(filepath.Join(ex, "contract.json")), []byte(read(ex, "body.go.txt")), []gate.Helper{h})
	if err != nil {
		t.Fatal(err)
	}
	b := &Bundle{}
	for _, f := range files {
		b.Files = append(b.Files, BundleFile{Path: f.Path, Role: f.Role, Content: string(f.Content)})
	}
	out, err := b.Relocate("example.com/app/leaves/x", "x")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	write := func(rel, content string) {
		p := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("go.mod", "module example.com/app\n\ngo 1.21\n")
	for _, f := range out {
		write(filepath.Join("leaves", "x", f.Path), f.Content)
	}
	write("main.go", "package main\n\nimport (\n\t\"fmt\"\n\n\t\"example.com/app/leaves/x\"\n)\n\nfunc main() {\n\to, err := x.Run(x.In{Text: \"HTTPServer\"})\n\tfmt.Print(o.R0, \" \", err)\n}\n")
	cmd := exec.Command(goBin, "run", ".")
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GOFLAGS=-mod=mod", "GOPROXY=off", "CGO_ENABLED=0", "GOTOOLCHAIN=local", "GOCACHE="+filepath.Join(dir, ".cache"))
	got, err := cmd.CombinedOutput()
	if err != nil || string(got) != "HTTP_SERVER <nil>" {
		t.Fatalf("go run: %v\n%s", err, got)
	}
}

// ---- Store ----

func TestStoreHelpersSent(t *testing.T) {
	ctx := context.Background()
	suite := vector.Suite{{Name: "n", Category: "happy", Input: raw(`1`), Expect: vector.Expect{Output: raw(`2`)}}}
	suiteJSON := `[{"name":"n","category":"happy","input":[1],"expect":{"output":[2]}}]`
	id1 := "string/a/convert@" + strings.Repeat("a", 64)
	id2 := "string/b/convert@" + strings.Repeat("b", 64)
	p1, p2 := "bv1-"+strings.Repeat("1", 64), "bv1-"+strings.Repeat("2", 64)
	bv := "bv1-" + strings.Repeat("c", 64)
	echo := strings.Replace(fixtureDoc("StoreResult"), `"provenance":null`,
		`"provenance":null,"helpers":[{"burrow":"`+id1+`","pin":"`+p1+`"},{"burrow":"`+id2+`","pin":"`+p2+`"}],"bundle_version":"`+bv+`"`, 1)
	c, got := capture(t, echo)
	res, err := c.Store(ctx, StoreRequest{Contract: testContract, Vectors: suite, Body: "b", Helpers: []HelperRef{{id2, p2}, {id1, p1}}})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Helpers) != 2 || res.BundleVersion != bv {
		t.Fatalf("echo %+v", res)
	}
	wantBody(t, got()[0], `{"contract":`+testContractJSON+`,"vectors":`+suiteJSON+`,"body":"b","helpers":[{"burrow":"`+id2+`","pin":"`+p2+`"},{"burrow":"`+id1+`","pin":"`+p1+`"}]}`)
	// no helpers: the request is the Phase 4g one
	c, got = capture(t, fixtureDoc("StoreResult"))
	if _, err := c.Store(ctx, StoreRequest{Contract: testContract, Vectors: suite, Body: "b"}); err != nil {
		t.Fatal(err)
	}
	wantBody(t, got()[0], `{"contract":`+testContractJSON+`,"vectors":`+suiteJSON+`,"body":"b"}`)
	// a result with only one of the two conditional fields, or unsorted pins, is refused
	for name, bad := range map[string]string{
		"helpers without a version": strings.Replace(echo, `,"bundle_version":"`+bv+`"`, "", 1),
		"version without helpers":   strings.Replace(fixtureDoc("StoreResult"), `"provenance":null`, `"provenance":null,"bundle_version":"`+bv+`"`, 1),
		"unsorted pins":             strings.Replace(strings.Replace(echo, id1, "TMP", 1), id2, id1, 1),
		"malformed pin":             strings.Replace(echo, p1, "bv2-x", 1),
	} {
		c, _ := capture(t, bad)
		if _, err := c.Store(ctx, StoreRequest{Contract: testContract, Body: "b"}); !errors.Is(err, ErrProtocol) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestStoreHelpersValidatedLocally(t *testing.T) {
	id := func(n int) string { return fmt.Sprintf("string/a/convert@%064x", n) }
	pin := "bv1-" + strings.Repeat("1", 64)
	var nine []HelperRef
	for i := 0; i < 9; i++ {
		nine = append(nine, HelperRef{id(i), pin})
	}
	for name, hs := range map[string][]HelperRef{
		"nine helpers":      nine,
		"malformed id":      {{"nope", pin}},
		"short hash id":     {{"string/a/convert@" + strings.Repeat("a", 12), pin}},
		"malformed pin":     {{id(1), "bv2-" + strings.Repeat("1", 64)}},
		"empty pin":         {{id(1), ""}},
		"repeated id":       {{id(1), pin}, {id(1), "bv1-" + strings.Repeat("2", 64)}},
		"uppercase pin hex": {{id(1), "bv1-" + strings.Repeat("A", 64)}},
	} {
		c, got := capture(t, fixtureDoc("StoreResult"))
		_, err := c.Store(context.Background(), StoreRequest{Contract: testContract, Body: "b", Helpers: hs})
		var ae *ArgumentError
		if !errors.As(err, &ae) || ae.Name != "helpers" || len(got()) != 0 {
			t.Errorf("%s: err %v, requests %d", name, err, len(got()))
		}
	}
	// eight valid ones are sent (the fixture's answer carries no helpers, which is the server's affair, not this check's)
	c, got := capture(t, fixtureDoc("StoreResult"))
	var eight []HelperRef
	for i := 0; i < 8; i++ {
		eight = append(eight, HelperRef{id(i), pin})
	}
	c.Store(context.Background(), StoreRequest{Contract: testContract, Body: "b", Helpers: eight})
	if len(got()) != 1 {
		t.Fatalf("requests %d, want the one request with eight helpers", len(got()))
	}
}

// The stale-pin and changed-helper answers are 409 conflicts with the server's text.
func TestStoreConflictMessages(t *testing.T) {
	for _, msg := range []string{
		"helper " + strings.Repeat("a", 12) + " is not the served version; look it up again",
		"a helper changed during verification; retry",
	} {
		c, _, _ := newTest(t, func(w http.ResponseWriter, r *http.Request) {
			writeJSON(w, 409, `{"error":{"code":"conflict","message":"`+msg+`"}}`)
		})
		_, err := c.Store(context.Background(), StoreRequest{Contract: testContract, Body: "b"})
		var e *Error
		if !errors.Is(err, ErrConflict) || !errors.As(err, &e) || e.StatusCode != 409 || e.Message != msg {
			t.Errorf("%q: %v", msg, err)
		}
	}
}

// ---- Task 11 review fixes ----

func TestDecodeBundleTamperedRoot(t *testing.T) {
	for name, doc := range map[string]string{
		"with helpers": bundleDoc(t, func(m map[string]any) {
			body := filesOf(m)[0].(map[string]any)["content"].(string) + "// tampered\n"
			filesOf(m)[0].(map[string]any)["content"] = body
			obj(m, "rendering")["body"] = body // the rendering and the root file agree; the content_hash does not
		}),
		"without helpers": mutateDoc(t, wireExample("lookup_hit.json"), func(m map[string]any) {
			body := filesOf(m)[0].(map[string]any)["content"].(string) + "// tampered\n"
			filesOf(m)[0].(map[string]any)["content"] = body
			obj(m, "rendering")["body"] = body
		}),
	} {
		want := bundleWant
		if name == "without helpers" {
			want = wordsContract
		}
		_, err := decodeGate(doc, want)
		var pe *ProtocolError
		if !errors.As(err, &pe) || !strings.Contains(pe.Reason, "content_hash") {
			t.Errorf("%s: %v, want a protocol error naming content_hash", name, err)
		}
	}
}

// The plain files are exactly what the server emits: the root as body.go and the glue as types.go.
func TestDecodeBundleFileSet(t *testing.T) {
	extra := func(role string) func(m map[string]any) {
		return func(m map[string]any) {
			b := bundleOf(m)
			b["files"] = append(b["files"].([]any), map[string]any{"path": "zz_extra.go", "role": role, "content": "package main\n"})
		}
	}
	cases := []struct {
		name string
		edit func(m map[string]any)
	}{
		{"extra glue file", extra("glue")},
		{"extra root file", extra("root")},
		{"root not body.go", func(m map[string]any) { filesOf(m)[0].(map[string]any)["path"] = "main.go" }},
		{"glue not types.go", func(m map[string]any) { filesOf(m)[1].(map[string]any)["path"] = "glue.go" }},
		{"no glue", func(m map[string]any) {
			b := bundleOf(m)
			b["files"] = append([]any{filesOf(m)[0]}, filesOf(m)[2:]...)
		}},
	}
	for _, c := range cases {
		for name, base := range map[string]struct {
			doc  func(func(m map[string]any)) string
			want contract.Contract
		}{
			"bundle": {func(f func(m map[string]any)) string { return bundleDoc(t, f) }, bundleWant},
			"4g hit": {func(f func(m map[string]any)) string { return mutateDoc(t, wireExample("lookup_hit.json"), f) }, wordsContract},
		} {
			if _, err := decodeGate(base.doc(c.edit), base.want); err == nil {
				t.Errorf("%s (%s): accepted", c.name, name)
			}
		}
	}
}

func TestDecodeBundleHelperIdentity(t *testing.T) {
	cases := []struct {
		name string
		edit func(m map[string]any)
		want string
	}{
		{"helper contract is not the id's", func(m map[string]any) {
			c := helpersOf(m)[0].(map[string]any)["contract"].(map[string]any)
			c["failures"] = []any{"extra"}
		}, "contract"},
		{"same hash under two paths", func(m map[string]any) {
			a := helpersOf(m)[0].(map[string]any)
			b := map[string]any{}
			for k, v := range a {
				b[k] = v
			}
			b["id"] = "string/zzz/convert@" + hashOfID(a["id"].(string))
			b["key"] = "string/zzz/convert@" + hashOfID(a["id"].(string))[:12]
			bundleOf(m)["helpers"] = append(helpersOf(m), b)
		}, "two ids"},
		{"the root as its own helper", func(m map[string]any) {
			a := helpersOf(m)[0].(map[string]any)
			a["id"] = bundleOf(m)["id"]
			a["key"] = obj(m, "bundle", "root")["key"]
			a["import_path"] = "burrowfn/h/" + hashOfID(bundleOf(m)["id"].(string))
		}, "root"},
	}
	for _, c := range cases {
		_, err := decodeGate(bundleDoc(t, c.edit), bundleWant)
		var pe *ProtocolError
		if !errors.As(err, &pe) || !strings.Contains(pe.Reason, c.want) {
			t.Errorf("%s: %v, want a protocol error mentioning %q", c.name, err, c.want)
		}
	}
}

func TestRelocateImportPrefixes(t *testing.T) {
	b := &Bundle{Files: []BundleFile{{Path: "body.go", Role: "root", Content: "package main\n"}}}
	for _, ok := range []string{"example.com/app/leaves/x", "a", "a-b/c_d/e.f", "a1/b2", "gopkg.in/yaml.v3"} {
		if _, err := b.Relocate(ok, "x"); err != nil {
			t.Errorf("%q refused: %v", ok, err)
		}
	}
	for _, bad := range []string{"a//b", "a/./b", "a/../b", "a/.../b", "a/-b", "-a", ".git/x", "a/.git", "a/.hidden/b", "~x", "a/~b", "a/b.", "a/b..c",
		"a/b/", "/a", "a b", "a\"b", "a/é", "a:b"} {
		if _, err := b.Relocate(bad, "x"); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestStoreHelpersRefusedLocally(t *testing.T) {
	pin := "bv1-" + strings.Repeat("1", 64)
	h1 := "string/a/convert@" + strings.Repeat("a", 64)
	h1again := "string/zzz/convert@" + strings.Repeat("a", 64) // the same function under another path
	self, err := testContract.Key()
	if err != nil {
		t.Fatal(err)
	}
	selfID := "string/a/convert@" + self.Hash
	for name, req := range map[string]StoreRequest{
		"same hash under two paths":      {Contract: testContract, Body: "b", Helpers: []HelperRef{{h1, pin}, {h1again, pin}}},
		"lang python":                    {Contract: testContract, Body: "b", Lang: "python", Helpers: []HelperRef{{h1, pin}}},
		"the function as its own helper": {Contract: testContract, Body: "b", Helpers: []HelperRef{{selfID, pin}}},
	} {
		c, got := capture(t, fixtureDoc("StoreResult"))
		_, err := c.Store(context.Background(), req)
		var ae *ArgumentError
		if !errors.As(err, &ae) || len(got()) != 0 {
			t.Errorf("%s: err %v, requests %d", name, err, len(got()))
		}
	}
	// lang go is fine with helpers
	c, got := capture(t, fixtureDoc("StoreResult"))
	c.Store(context.Background(), StoreRequest{Contract: testContract, Body: "b", Lang: "go", Helpers: []HelperRef{{h1, pin}}})
	if len(got()) != 1 {
		t.Fatalf("lang go with helpers: %d requests", len(got()))
	}
}
