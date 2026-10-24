package gocode

import (
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"strconv"
	"strings"

	"github.com/TeamGopher/burrow/contract"
	"github.com/TeamGopher/burrow/plugin"
)

// GeneratedImports is the import allowlist for bodies written by the model.
var GeneratedImports = []string{"bytes", "cmp", "container/heap", "container/list", "crypto/hmac", "crypto/md5",
	"crypto/sha1", "crypto/sha256", "crypto/sha512", "crypto/subtle", "encoding/base64", "encoding/binary",
	"encoding/hex", "encoding/json", "errors", "fmt", "hash/crc32", "hash/fnv", "maps", "math", "math/big",
	"math/bits", "regexp", "slices", "sort", "strconv", "strings", "unicode", "unicode/utf16", "unicode/utf8"}

// bannedFmt are the fmt functions that write to or read from the process's standard streams.
var bannedFmt = map[string]bool{
	"Print": true, "Printf": true, "Println": true, "Scan": true, "Scanf": true, "Scanln": true,
}

// reservedNames are the generated package-level names a body must not declare.
var reservedNames = map[string]bool{"In": true, "Out": true, "Fail": true, "failure": true}

// LintGenerated applies checkBody and then the stricter rules for bodies the
// model wrote: imports from GeneratedImports only, no goroutines, no printing
// or reading standard input, no redeclaration of generated names and no
// compiler directives. It is defense in depth; the sandbox container is the
// real boundary. Errors match plugin.ErrInput.
func LintGenerated(body []byte) error {
	if err := checkBody(body); err != nil {
		return plugin.InputError(err, false)
	}
	if err := lintGenerated(body); err != nil {
		return plugin.InputError(err, false)
	}
	return nil
}

func lintGenerated(body []byte) error {
	file, err := parser.ParseFile(token.NewFileSet(), "body.go", body, parser.ParseComments)
	if err != nil {
		return fmt.Errorf("parse body: %w", err)
	}
	allowed := map[string]bool{}
	for _, p := range GeneratedImports {
		allowed[p] = true
	}
	fmtNames := map[string]bool{}
	for _, imp := range file.Imports {
		path, err := strconv.Unquote(imp.Path.Value)
		if err != nil {
			return fmt.Errorf("parse body: bad import %s", imp.Path.Value)
		}
		if !allowed[path] {
			return fmt.Errorf("import not allowed for generated bodies: %s", path)
		}
		if imp.Name != nil {
			switch imp.Name.Name {
			case "_":
				return fmt.Errorf("blank import not allowed for generated bodies: %s", path)
			case ".":
				return fmt.Errorf("dot import not allowed for generated bodies: %s", path)
			}
		}
		if path == "fmt" {
			name := "fmt"
			if imp.Name != nil {
				name = imp.Name.Name
			}
			fmtNames[name] = true
		}
	}
	for _, cg := range file.Comments {
		for _, c := range cg.List {
			if err := lintComment(c.Text); err != nil {
				return err
			}
		}
	}
	for _, decl := range file.Decls {
		switch d := decl.(type) {
		case *ast.FuncDecl:
			if d.Recv == nil {
				if err := lintName(d.Name.Name); err != nil {
					return err
				}
			}
		case *ast.GenDecl:
			for _, spec := range d.Specs {
				switch s := spec.(type) {
				case *ast.TypeSpec:
					if err := lintName(s.Name.Name); err != nil {
						return err
					}
				case *ast.ValueSpec:
					for _, n := range s.Names {
						if err := lintName(n.Name); err != nil {
							return err
						}
					}
				}
			}
		}
	}
	var bad error
	ast.Inspect(file, func(n ast.Node) bool {
		if bad != nil {
			return false
		}
		switch x := n.(type) {
		case *ast.GoStmt:
			bad = errors.New("go statement not allowed for generated bodies")
		case *ast.SelectorExpr:
			if id, ok := x.X.(*ast.Ident); ok && fmtNames[id.Name] && bannedFmt[x.Sel.Name] {
				bad = fmt.Errorf("call not allowed for generated bodies: fmt.%s", x.Sel.Name)
			}
		case *ast.CallExpr:
			if id, ok := x.Fun.(*ast.Ident); ok && (id.Name == "print" || id.Name == "println") {
				bad = fmt.Errorf("call not allowed for generated bodies: %s", id.Name)
			}
		}
		return bad == nil
	})
	return bad
}

func lintName(name string) error {
	if reservedNames[name] || strings.HasPrefix(name, "Fail") || strings.HasPrefix(name, "harness") {
		return fmt.Errorf("generated bodies must not declare %s", name)
	}
	return nil
}

func lintComment(text string) error {
	switch {
	case strings.HasPrefix(text, "//go:"):
		return errors.New("compiler directive not allowed for generated bodies: //go:")
	case strings.HasPrefix(text, "//export"), strings.HasPrefix(text, "//line "), strings.HasPrefix(text, "/*line "):
		return fmt.Errorf("compiler directive not allowed for generated bodies: %s", strings.Fields(text)[0])
	}
	if t := strings.TrimSpace(strings.TrimPrefix(text, "//")); strings.HasPrefix(text, "//") && strings.HasPrefix(t, "+build") {
		return errors.New("build constraint not allowed for generated bodies: +build")
	}
	return nil
}

// GeneratedConventions is Lang.Conventions plus the rules a model-written body must follow.
func GeneratedConventions(c contract.Contract) (string, error) {
	base, err := Lang{}.Conventions(c)
	if err != nil {
		return "", err
	}
	return base + `
Write the complete file body.go: the line "package main", the imports, func Run and any helpers.
The types In and Out, the function Fail and the Fail constants already exist in the package: do not declare them,
and do not declare any name starting with Fail or harness, or the names failure, In or Out.
Allowed imports, and no others: ` + strings.Join(GeneratedImports, ", ") + `.
No goroutines, no printing, no package-level variables that change after initialization, no comments.
The function must be deterministic: the same input always gives the same output.
`, nil
}
