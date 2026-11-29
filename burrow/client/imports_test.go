package client

import (
	"go/parser"
	gotoken "go/token"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestClientImportsOnlyStdlibContractVector(t *testing.T) {
	allowed := map[string]bool{
		"github.com/TeamGopher/burrow/contract": true,
		"github.com/TeamGopher/burrow/vector":   true,
	}
	for _, dir := range []string{".", "../contract", "../vector"} {
		files, err := filepath.Glob(filepath.Join(dir, "*.go"))
		if err != nil || len(files) == 0 {
			t.Fatalf("%s: no files (%v)", dir, err)
		}
		for _, f := range files {
			if strings.HasSuffix(f, "_test.go") {
				continue
			}
			af, err := parser.ParseFile(gotoken.NewFileSet(), f, nil, parser.ImportsOnly)
			if err != nil {
				t.Fatal(err)
			}
			for _, imp := range af.Imports {
				p, _ := strconv.Unquote(imp.Path.Value)
				first, _, _ := strings.Cut(p, "/")
				if strings.Contains(first, ".") && !allowed[p] {
					t.Errorf("%s imports %s", f, p)
				}
				if p == "os/exec" {
					t.Errorf("%s imports os/exec", f)
				}
			}
		}
	}
	if _, err := os.Stat("types.go"); err != nil {
		t.Fatal(err)
	}
}
