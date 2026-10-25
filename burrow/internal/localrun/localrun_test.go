package localrun

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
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
