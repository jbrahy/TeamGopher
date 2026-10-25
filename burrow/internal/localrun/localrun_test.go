package localrun

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/TeamGopher/burrow/contract"
	"github.com/TeamGopher/burrow/plugin"
	"github.com/TeamGopher/burrow/plugin/gocode"
	"github.com/TeamGopher/burrow/sandbox"
	"github.com/TeamGopher/burrow/seed"
	"github.com/TeamGopher/burrow/vector"
	"github.com/TeamGopher/burrow/verify"
)

func needGo(t *testing.T) {
	t.Helper()
	if testing.Short() {
		t.Skip("short mode")
	}
	if _, skip := seed.LocalGo(); skip != "" {
		t.Skip(skip)
	}
}

func simpleProject(main string) plugin.Project {
	return plugin.Project{Files: map[string][]byte{
		"go.mod":  []byte("module localruntest\n\ngo 1.21\n"),
		"main.go": []byte(main),
	}}
}

func TestLocalRunHMAC(t *testing.T) {
	needGo(t)
	ex := filepath.Join("..", "..", "examples", "hmac")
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
	proj, err := gocode.Lang{}.Generate(c, body)
	if err != nil {
		t.Fatal(err)
	}
	r := &Runner{}
	defer r.Close()
	inputs := make([][]json.RawMessage, len(suite))
	for i, v := range suite {
		inputs[i] = v.Input
	}
	res, err := verify.RunInputs(context.Background(), r, gocode.Lang{}, proj, inputs)
	if err != nil {
		t.Fatal(err)
	}
	_, fails, err := verify.Evaluate(suite, res)
	if err != nil {
		t.Fatal(err)
	}
	if len(fails) != 0 {
		t.Fatalf("failing vectors: %+v", fails)
	}
}

func TestLocalRunCachesBuild(t *testing.T) {
	needGo(t)
	r := &Runner{}
	defer r.Close()
	p := simpleProject("package main\n\nimport \"fmt\"\n\nfunc main() { fmt.Print(\"ok\") }\n")
	for i := 0; i < 2; i++ {
		out, err := r.RunSpec(context.Background(), plugin.RunSpec{}, p, nil)
		if err != nil || string(out) != "ok" {
			t.Fatalf("run %d: %q, %v", i, out, err)
		}
	}
	if r.builds != 1 {
		t.Fatalf("builds = %d, want 1", r.builds)
	}
	p2 := simpleProject("package main\n\nfunc main() { print(\"\") }\n")
	if _, err := r.RunSpec(context.Background(), plugin.RunSpec{}, p2, nil); err != nil {
		t.Fatal(err)
	}
	if r.builds != 2 {
		t.Fatalf("builds = %d after a different project, want 2", r.builds)
	}
}

func TestLocalRunTimeout(t *testing.T) {
	needGo(t)
	r := &Runner{Timeout: 2 * time.Second}
	defer r.Close()
	p := simpleProject("package main\n\nfunc main() {\n\tfor {\n\t}\n}\n")
	start := time.Now()
	_, err := r.RunSpec(context.Background(), plugin.RunSpec{Timeout: time.Hour}, p, nil)
	if !errors.Is(err, sandbox.ErrTimeout) {
		t.Fatalf("err = %v, want ErrTimeout", err)
	}
	if time.Since(start) > 60*time.Second {
		t.Fatal("timeout not applied to the run")
	}
}

func TestLocalRunStdoutCap(t *testing.T) {
	needGo(t)
	r := &Runner{}
	defer r.Close()
	p := simpleProject("package main\n\nimport \"os\"\n\nfunc main() {\n\tb := make([]byte, 1<<20+1)\n\tos.Stdout.Write(b)\n}\n")
	_, err := r.RunSpec(context.Background(), plugin.RunSpec{Timeout: time.Minute}, p, nil)
	if !errors.Is(err, sandbox.ErrOutputTooLarge) {
		t.Fatalf("err = %v, want ErrOutputTooLarge", err)
	}
}

func TestLocalRunCloseRemovesBinaries(t *testing.T) {
	needGo(t)
	r := &Runner{}
	p := simpleProject("package main\n\nfunc main() {}\n")
	if _, err := r.RunSpec(context.Background(), plugin.RunSpec{}, p, nil); err != nil {
		t.Fatal(err)
	}
	dir := r.dir
	if _, err := os.Stat(dir); err != nil {
		t.Fatal(err)
	}
	r.Close()
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("dir %s still there: %v", dir, err)
	}
}

func loadContractFile(t *testing.T, path string) contract.Contract {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	c, err := contract.Load(f)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func readFile(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func intentHash(t *testing.T, c contract.Contract) string {
	t.Helper()
	k, err := c.Key()
	if err != nil {
		t.Fatal(err)
	}
	return k.Hash
}

func runBundle(t *testing.T, r *Runner, root contract.Contract, body []byte, helpers []gocode.HelperSource, suite vector.Suite) []verify.VectorFailure {
	t.Helper()
	proj, err := gocode.GenerateBundle(root, body, helpers)
	if err != nil {
		t.Fatal(err)
	}
	inputs := make([][]json.RawMessage, len(suite))
	for i, v := range suite {
		inputs[i] = v.Input
	}
	res, err := verify.RunInputs(context.Background(), r, gocode.Lang{}, proj, inputs)
	if err != nil {
		t.Fatal(err)
	}
	_, fails, err := verify.Evaluate(suite, res)
	if err != nil {
		t.Fatal(err)
	}
	return fails
}

func TestLocalRunBundle(t *testing.T) {
	needGo(t)
	ex := filepath.Join("..", "..", "examples", "bundle", "screaming")
	var dirs []string
	if err := json.Unmarshal(readFile(t, filepath.Join(ex, "helpers.json")), &dirs); err != nil || len(dirs) != 1 {
		t.Fatalf("helpers.json: %v %v", dirs, err)
	}
	hdir := filepath.Join("..", "..", dirs[0])
	hc := loadContractFile(t, filepath.Join(hdir, "contract.json"))
	hash := intentHash(t, hc)
	body := readFile(t, filepath.Join(ex, "body.go.txt"))
	if !strings.Contains(string(body), "burrowfn/h/"+hash+`"`) {
		t.Fatal("example body does not import the helper's intent hash")
	}
	suite, err := vector.Load(strings.NewReader(string(readFile(t, filepath.Join(ex, "vectors.json")))))
	if err != nil {
		t.Fatal(err)
	}
	if len(suite) < 8 {
		t.Fatalf("%d vectors, want at least 8", len(suite))
	}
	r := &Runner{}
	defer r.Close()
	helpers := []gocode.HelperSource{{Hash: hash, Contract: hc, Body: readFile(t, filepath.Join(hdir, "body.go.txt"))}}
	if fails := runBundle(t, r, loadContractFile(t, filepath.Join(ex, "contract.json")), body, helpers, suite); len(fails) != 0 {
		t.Fatalf("failing vectors: %+v", fails)
	}
}

func TestLocalRunBundleTwoLevels(t *testing.T) {
	needGo(t)
	textC := contract.Contract{Verb: "Convert", Object: "String.Level", Inputs: []contract.Param{{Name: "text", Type: "string"}},
		Outputs: []string{"string"}}
	cC, cB, cA := textC, textC, textC
	cC.Object, cB.Object, cA.Object = "String.LevelC", "String.LevelB", "String.LevelA"
	hC, hB := intentHash(t, cC), intentHash(t, cB)
	bodyC := []byte("package main\n\nfunc Run(in In) (Out, error) { return Out{R0: in.Text + \"c\"}, nil }\n")
	bodyB := []byte("package main\n\nimport c \"burrowfn/h/" + hC + "\"\n\nfunc Run(in In) (Out, error) {\n\to, err := c.Run(c.In{Text: in.Text + \"b\"})\n\treturn Out{R0: o.R0}, err\n}\n")
	bodyA := []byte("package main\n\nimport b \"burrowfn/h/" + hB + "\"\n\nfunc Run(in In) (Out, error) {\n\to, err := b.Run(b.In{Text: in.Text + \"a\"})\n\treturn Out{R0: o.R0}, err\n}\n")
	suite := vector.Suite{{Name: "chain", Category: "happy", Input: []json.RawMessage{json.RawMessage(`"x"`)},
		Expect: vector.Expect{Output: []json.RawMessage{json.RawMessage(`"xabc"`)}}}}
	r := &Runner{}
	defer r.Close()
	helpers := []gocode.HelperSource{{Hash: hB, Contract: cB, Body: bodyB}, {Hash: hC, Contract: cC, Body: bodyC}}
	if fails := runBundle(t, r, cA, bodyA, helpers, suite); len(fails) != 0 {
		t.Fatalf("failing vectors: %+v", fails)
	}
}

func TestLocalRunCacheKeyIncludesPaths(t *testing.T) {
	h64 := strings.Repeat("c", 64)
	a := plugin.Project{Files: map[string][]byte{"h/" + h64 + "/body.go": []byte("x"), "main.go": []byte("y")}}
	b := plugin.Project{Files: map[string][]byte{"h/" + h64 + "/types.go": []byte("x"), "main.go": []byte("y")}}
	c := plugin.Project{Files: map[string][]byte{"body.go": []byte("x"), "main.go": []byte("y")}}
	if key(a) == key(b) || key(a) == key(c) || key(b) == key(c) {
		t.Fatal("moving a file between directories did not change the key")
	}
}

func TestLocalRunRefusesBadNestedNames(t *testing.T) {
	h64 := strings.Repeat("a", 64)
	for _, n := range []string{"h/" + h64 + "/x/body.go", "h/../main.go", "h/" + h64[:63] + "/body.go", "H/" + h64 + "/body.go",
		"/abs.go", "h/" + h64 + "/body.txt", "a/b.go", "../x.go", "h/" + h64 + "/main.go", "h"} {
		r := &Runner{}
		_, err := r.RunSpec(context.Background(), plugin.RunSpec{}, plugin.Project{Files: map[string][]byte{n: []byte("x")}}, nil)
		if err == nil || !strings.Contains(err.Error(), "is not a valid project path") {
			t.Errorf("name %q: err %v", n, err)
		}
		if r.dir != "" {
			t.Errorf("name %q: work directory created before the check", n)
		}
		r.Close()
	}
}
