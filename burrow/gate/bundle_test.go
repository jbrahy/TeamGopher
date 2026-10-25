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
	files, err := BundleFiles(c, body)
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
	again, _ := BundleFiles(c, body)
	if !bytes.Equal(again[1].Content, files[1].Content) {
		t.Error("glue is not deterministic")
	}
	// the stored body never changes the glue
	other, _ := BundleFiles(c, []byte("package main\n\nfunc Run(in In) (Out, error) { return Out{}, nil }\n"))
	if !bytes.Equal(other[1].Content, files[1].Content) {
		t.Error("glue depends on the body")
	}
	eff := c
	eff.Effects = []string{"clock"}
	if _, err := BundleFiles(eff, body); err == nil {
		t.Error("contract with effects accepted")
	}
	if _, err := BundleFiles(c, []byte("not go")); err == nil {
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
			ex := filepath.Join("..", "examples", name)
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
			files, err := BundleFiles(c, body)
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
