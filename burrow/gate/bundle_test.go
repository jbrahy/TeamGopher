package gate

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/TeamGopher/burrow/contract"
	"github.com/TeamGopher/burrow/internal/localrun"
	"github.com/TeamGopher/burrow/plugin"
	"github.com/TeamGopher/burrow/plugin/gocode"
	"github.com/TeamGopher/burrow/seed"
	"github.com/TeamGopher/burrow/vector"
	"github.com/TeamGopher/burrow/verify"
)

func TestBundleVersionGolden(t *testing.T) {
	h := strings.Repeat("ab", 32)
	got, err := BundleVersion(h)
	if err != nil {
		t.Fatal(err)
	}
	const want = "bv1-3c8de94f1fba4328fe9cd306f1a7009962ec983bd6c0c2fab48d8c54fb2edd08"
	if got != want {
		t.Fatalf("version %s, want %s", got, want)
	}
	sum := sha256.Sum256([]byte("burrow-bundle/v1\nroot go " + h + "\n"))
	if got != "bv1-"+hex.EncodeToString(sum[:]) {
		t.Fatalf("version does not follow the formula: %s", got)
	}
	for _, bad := range []string{"", "AB" + h[2:], h[:63], h + "0", strings.Repeat("g", 64), h + "\n"} {
		if _, err := BundleVersion(bad); err == nil {
			t.Errorf("BundleVersion(%q) accepted", bad)
		}
	}
}

func TestBundleIDFormat(t *testing.T) {
	c := testContract()
	k, err := c.Key()
	if err != nil {
		t.Fatal(err)
	}
	id := BundleID(k)
	if id != "number/range/clamp@"+k.Hash || len(k.Hash) != 64 {
		t.Fatalf("id %q", id)
	}
	if _, err := ParsePin(id, "bv1-"+strings.Repeat("0", 64)); err != nil {
		t.Fatalf("BundleID output rejected by ParsePin: %v", err)
	}
}

func TestBundleFilesShape(t *testing.T) {
	c := testContract()
	body := []byte("package main\n\nfunc Run(in In) (Out, error) { return Out{R0: in.Value}, nil }\n")
	files, err := BundleFiles(c, body, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 2 || files[0].Path != "body.go" || files[0].Role != "root" || files[1].Path != "types.go" || files[1].Role != "glue" {
		t.Fatalf("files %+v", files)
	}
	if !bytes.Equal(files[0].Content, body) {
		t.Fatal("body not returned verbatim")
	}
	g := string(files[1].Content)
	for _, w := range []string{"type In struct", "type Out struct", "func Fail(", "FailInvalidInput", "Value int64", "R0 int64"} {
		if !strings.Contains(g, w) {
			t.Errorf("glue lacks %q", w)
		}
	}
	if strings.Contains(g, "func main") || strings.Contains(g, "func Run") {
		t.Error("glue carries harness or body code")
	}
	again, _ := BundleFiles(c, body, nil)
	if !bytes.Equal(again[1].Content, files[1].Content) {
		t.Error("glue is not deterministic")
	}
	// the stored body never changes the glue
	other, _ := BundleFiles(c, []byte("package main\n\nfunc Run(in In) (Out, error) { return Out{}, nil }\n"), nil)
	if !bytes.Equal(other[1].Content, files[1].Content) {
		t.Error("glue depends on the body")
	}
	eff := c
	eff.Effects = []string{"clock"}
	if _, err := BundleFiles(eff, body, nil); err == nil {
		t.Error("contract with effects accepted")
	}
	if _, err := BundleFiles(c, []byte("not go"), nil); err == nil {
		t.Error("unparseable body accepted")
	}
}

// tinyMain is what an adapter writes next to body.go and types.go: it decodes each input row into In by position,
// calls Run and prints one result per row.
const tinyMain = `package main

import (
	"encoding/json"
	"errors"
	"os"
	"reflect"
)

type result struct {
	Output  []any  ` + "`json:\"output,omitempty\"`" + `
	Failure string ` + "`json:\"failure,omitempty\"`" + `
	Error   string ` + "`json:\"error,omitempty\"`" + `
}

func main() {
	var rows [][]json.RawMessage
	if err := json.NewDecoder(os.Stdin).Decode(&rows); err != nil {
		panic(err)
	}
	var results []result
	for _, row := range rows {
		var in In
		v := reflect.ValueOf(&in).Elem()
		for i, raw := range row {
			if err := json.Unmarshal(raw, v.Field(i).Addr().Interface()); err != nil {
				panic(err)
			}
		}
		out, err := Run(in)
		var f *failure
		switch {
		case errors.As(err, &f):
			results = append(results, result{Failure: f.kind})
		case err != nil:
			results = append(results, result{Error: err.Error()})
		default:
			ov := reflect.ValueOf(out)
			vals := make([]any, ov.NumField())
			for i := range vals {
				vals[i] = ov.Field(i).Interface()
			}
			results = append(results, result{Output: vals})
		}
	}
	json.NewEncoder(os.Stdout).Encode(results)
}
`

// TestBundleFilesCompileAndRun proves an adapter can build the returned files: body.go plus types.go plus a tiny main
// compile with no other generated file, and the example vectors pass.
func TestBundleFilesCompileAndRun(t *testing.T) {
	if testing.Short() {
		t.Skip("short mode")
	}
	if _, skip := seed.LocalGo(); skip != "" {
		t.Skip(skip)
	}
	for _, name := range []string{"clamp", "hmac", "slugify", "trim"} {
		t.Run(name, func(t *testing.T) {
			ex := repoFile(t, "examples", name)
			rawC, err := os.ReadFile(filepath.Join(ex, "contract.json"))
			if err != nil {
				t.Fatal(err)
			}
			var c contract.Contract
			if err := json.Unmarshal(rawC, &c); err != nil {
				t.Fatal(err)
			}
			f, err := os.Open(filepath.Join(ex, "vectors.json"))
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			suite, err := vector.Load(f)
			if err != nil {
				t.Fatal(err)
			}
			body, err := os.ReadFile(filepath.Join(ex, "body.go.txt"))
			if err != nil {
				t.Fatal(err)
			}
			files, err := BundleFiles(c, body, nil)
			if err != nil {
				t.Fatal(err)
			}
			proj := plugin.Project{Files: map[string][]byte{
				"go.mod":  []byte("module bundletest\n\ngo 1.21\n"),
				"main.go": []byte(tinyMain),
			}}
			for _, bf := range files {
				proj.Files[bf.Path] = bf.Content
			}
			rows := make([][]json.RawMessage, len(suite))
			for i, v := range suite {
				rows[i] = v.Input
			}
			stdin, err := json.Marshal(rows)
			if err != nil {
				t.Fatal(err)
			}
			r := &localrun.Runner{}
			defer r.Close()
			stdout, err := r.RunSpec(context.Background(), plugin.RunSpec{}, proj, stdin)
			if err != nil {
				t.Fatal(err)
			}
			var results []gocode.Result
			if err := json.Unmarshal(stdout, &results); err != nil {
				t.Fatalf("decode results: %v", err)
			}
			_, fails, err := verify.Evaluate(suite, results)
			if err != nil {
				t.Fatal(err)
			}
			if len(fails) != 0 {
				t.Fatalf("%d vectors failed: %+v", len(fails), fails[0])
			}
		})
	}
}

func TestBundleVersionOfNoHelpersEqualsV1(t *testing.T) {
	h := strings.Repeat("ab", 32)
	want, err := BundleVersion(h)
	if err != nil {
		t.Fatal(err)
	}
	for _, direct := range [][]BundleDep{nil, {}} {
		got, err := BundleVersionOf(h, direct)
		if err != nil || got != want {
			t.Fatalf("BundleVersionOf(h, %v) = %q, %v; want %q", direct, got, err, want)
		}
	}
	if want != "bv1-3c8de94f1fba4328fe9cd306f1a7009962ec983bd6c0c2fab48d8c54fb2edd08" {
		t.Fatalf("4g golden moved: %s", want)
	}
}

func TestBundleVersionOfGolden(t *testing.T) {
	h := strings.Repeat("ab", 32)
	d1 := BundleDep{Hash: strings.Repeat("1", 64), Version: "bv1-" + strings.Repeat("11", 32)}
	d2 := BundleDep{Hash: strings.Repeat("2", 64), Version: "bv1-" + strings.Repeat("22", 32)}
	// computed with python3 hashlib over "burrow-bundle/v1\nroot go <h>\nhelper <hash> <version>\n" lines sorted by hash
	const want = "bv1-9f9ca3afc03ce1aaff78feef51d141bf674882a5c8a3cacbed733a8d3c959c25"
	for _, direct := range [][]BundleDep{{d1, d2}, {d2, d1}} {
		got, err := BundleVersionOf(h, direct)
		if err != nil || got != want {
			t.Fatalf("BundleVersionOf(h, %v) = %q, %v; want %q", direct, got, err, want)
		}
	}
	in := []BundleDep{d2, d1}
	if _, err := BundleVersionOf(h, in); err != nil || in[0] != d2 {
		t.Fatal("the input slice was reordered")
	}
}

// TestBundleVersionOfBindsIdentity: swapping which function carries which version changes the root's version.
func TestBundleVersionOfBindsIdentity(t *testing.T) {
	h := strings.Repeat("ab", 32)
	h1, h2 := strings.Repeat("1", 64), strings.Repeat("2", 64)
	v1, v2 := "bv1-"+strings.Repeat("11", 32), "bv1-"+strings.Repeat("22", 32)
	a, err := BundleVersionOf(h, []BundleDep{{h1, v1}, {h2, v2}})
	if err != nil {
		t.Fatal(err)
	}
	b, err := BundleVersionOf(h, []BundleDep{{h1, v2}, {h2, v1}})
	if err != nil {
		t.Fatal(err)
	}
	const wantB = "bv1-ac7065f4498bc7bb10d789a4ac0e5013d2cb874822da2acb5c1739224dec380b"
	if a == b || b != wantB {
		t.Fatalf("swapped identities: %s and %s", a, b)
	}
	// two different functions may carry the same version
	if _, err := BundleVersionOf(h, []BundleDep{{h1, v1}, {h2, v1}}); err != nil {
		t.Errorf("equal versions under different hashes refused: %v", err)
	}
}

func TestBundleVersionOfDuplicate(t *testing.T) {
	h := strings.Repeat("ab", 32)
	h1, h2 := strings.Repeat("1", 64), strings.Repeat("2", 64)
	v := "bv1-" + strings.Repeat("11", 32)
	if _, err := BundleVersionOf(h, []BundleDep{{h1, v}, {h1, "bv1-" + strings.Repeat("22", 32)}}); err == nil {
		t.Error("repeated hash accepted")
	}
	for _, bad := range []string{"", "bv1-" + strings.Repeat("1", 63), "bv1-" + strings.Repeat("A", 64), strings.Repeat("11", 32), v + "\n"} {
		if _, err := BundleVersionOf(h, []BundleDep{{h2, bad}}); err == nil {
			t.Errorf("malformed version %q accepted", bad)
		}
	}
	for _, bad := range []string{"", h1[:63], strings.Repeat("A", 64), h1 + "\n"} {
		if _, err := BundleVersionOf(h, []BundleDep{{bad, v}}); err == nil {
			t.Errorf("malformed hash %q accepted", bad)
		}
	}
	if _, err := BundleVersionOf("short", nil); err == nil {
		t.Error("malformed content hash accepted")
	}
}

func helperContract(object string) contract.Contract {
	return contract.Contract{Verb: "Convert", Object: object, Inputs: []contract.Param{{Name: "text", Type: "string"}},
		Outputs: []string{"string"}}
}

func TestBundleFilesWithHelpers(t *testing.T) {
	root := helperContract("String.Root")
	hcA, hcB := helperContract("String.HelperA"), helperContract("String.HelperB")
	kA, _ := hcA.Key()
	kB, _ := hcB.Key()
	hbody := "package main\n\nfunc Run(in In) (Out, error) { return Out{R0: in.Text}, nil }\n"
	rootBody := []byte("package main\n\nimport (\n\ta \"burrowfn/h/" + kA.Hash + "\"\n\tb \"burrowfn/h/" + kB.Hash +
		"\"\n)\n\nfunc Run(in In) (Out, error) {\n\to, err := a.Run(a.In{Text: in.Text})\n\tif err != nil {\n\t\treturn Out{}, err\n\t}\n" +
		"\tp, err := b.Run(b.In{Text: o.R0})\n\treturn Out{R0: p.R0}, err\n}\n")
	// given in reverse id order: the output is sorted by bundle id
	helpers := []Helper{{Key: kB, Contract: hcB, Body: hbody}, {Key: kA, Contract: hcA, Body: hbody}}
	files, err := BundleFiles(root, rootBody, helpers)
	if err != nil {
		t.Fatal(err)
	}
	plain, err := BundleFiles(root, []byte("package main\n\nfunc Run(in In) (Out, error) { return Out{}, nil }\n"), nil)
	if err != nil {
		t.Fatal(err)
	}
	first, second := kA, kB
	if BundleID(kB) < BundleID(kA) {
		first, second = kB, kA
	}
	wantPaths := []string{"body.go", "types.go", "h/" + first.Hash + "/body.go", "h/" + first.Hash + "/types.go",
		"h/" + second.Hash + "/body.go", "h/" + second.Hash + "/types.go"}
	wantRoles := []string{"root", "glue", "helper", "helper_glue", "helper", "helper_glue"}
	if len(files) != 6 {
		t.Fatalf("%d files", len(files))
	}
	for i, f := range files {
		if f.Path != wantPaths[i] || f.Role != wantRoles[i] {
			t.Errorf("file %d = %s %s, want %s %s", i, f.Path, f.Role, wantPaths[i], wantRoles[i])
		}
	}
	if !bytes.Equal(files[0].Content, rootBody) || !bytes.Equal(files[1].Content, plain[1].Content) {
		t.Error("root files differ from the 4g output")
	}
	if !bytes.HasPrefix(files[2].Content, []byte("package helper\n")) || !bytes.HasPrefix(files[3].Content, []byte("package helper\n")) {
		t.Errorf("helper files lack the renamed clause: %.30q %.30q", files[2].Content, files[3].Content)
	}
}

func TestBundleFilesNoHelpersUnchanged(t *testing.T) {
	c := testContract()
	body := []byte("package main\n\nfunc Run(in In) (Out, error) { return Out{R0: in.Value}, nil }\n")
	for _, helpers := range [][]Helper{nil, {}} {
		files, err := BundleFiles(c, body, helpers)
		if err != nil || len(files) != 2 || files[0].Path != "body.go" || files[1].Path != "types.go" {
			t.Fatalf("files %+v err %v", files, err)
		}
	}
}

// BundleFiles carries the empty record through the root glue and the helper glue.
func TestBundleFilesEmptyRecord(t *testing.T) {
	hc := contract.Contract{Verb: "Log", Object: "Log.Line", Inputs: []contract.Param{{Name: "text", Type: "string"}}, Outputs: []string{"record{}"}}
	rc := contract.Contract{Verb: "Log", Object: "Log.Twice", Inputs: []contract.Param{{Name: "meta", Type: "record{}"}}, Outputs: []string{"optional<record{}>"}}
	hk, err := hc.Key()
	if err != nil {
		t.Fatal(err)
	}
	helper := "package main\n\nfunc Run(in In) (Out, error) { return Out{}, nil }\n"
	root := "package main\n\nimport lh \"burrowfn/h/" + hk.Hash + "\"\n\nfunc Run(in In) (Out, error) {\n\t_, err := lh.Run(lh.In{Text: \"x\"})\n\treturn Out{}, err\n}\n"
	files, err := BundleFiles(rc, []byte(root), []Helper{{Key: hk, Contract: hc, Version: 1, Body: helper}})
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 4 {
		t.Fatalf("%d files", len(files))
	}
	for _, f := range files {
		switch f.Role {
		case "glue":
			if !strings.Contains(string(f.Content), "Meta struct{}") || !strings.Contains(string(f.Content), "R0 *struct{}") {
				t.Errorf("root glue:\n%s", f.Content)
			}
		case "helper_glue":
			if !strings.Contains(string(f.Content), "R0 struct{}") || !strings.HasPrefix(string(f.Content), "package helper") {
				t.Errorf("helper glue:\n%s", f.Content)
			}
		}
	}
}
