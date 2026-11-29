package gocode

import (
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"regexp"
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

// universeNames are the Go predeclared identifiers: a package-level declaration
// of one would silently replace the builtin for every use in the package,
// including the harness (func append, func recover, const true).
var universeNames = map[string]bool{}

func init() {
	for _, n := range strings.Fields(`any bool byte comparable complex64 complex128 error float32 float64 int int8
		int16 int32 int64 rune string uint uint8 uint16 uint32 uint64 uintptr true false iota nil append cap clear
		close complex copy delete imag len make max min new panic print println real recover`) {
		universeNames[n] = true
	}
}

// formatPointer matches a printf pointer verb (%p with flags or an argument index), after %% is removed.
var formatPointer = regexp.MustCompile(`%[^a-zA-Z%]*p`)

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
	declared := map[string]bool{}
	for _, decl := range file.Decls {
		if d, ok := decl.(*ast.GenDecl); ok {
			for _, spec := range d.Specs {
				if ts, ok := spec.(*ast.TypeSpec); ok {
					declared[ts.Name.Name] = true
				}
			}
		}
	}
	globals := map[*ast.Object]bool{}
	for _, obj := range file.Scope.Objects {
		if obj.Kind == ast.Var {
			globals[obj] = true
		}
	}
	for _, decl := range file.Decls {
		switch d := decl.(type) {
		case *ast.FuncDecl:
			if d.Recv != nil && len(d.Recv.List) == 1 {
				id := receiverBase(d.Recv.List[0].Type)
				if id == nil {
					return errors.New("method receiver must be a type declared by the body")
				}
				if !declared[id.Name] {
					return fmt.Errorf("method receiver %s must be a type declared by the body", id.Name)
				}
			}
		case *ast.GenDecl:
			if d.Tok != token.VAR {
				continue
			}
			var lit error
			ast.Inspect(d, func(n ast.Node) bool {
				if _, ok := n.(*ast.FuncLit); ok {
					lit = errors.New("function literal not allowed in a package-level var for generated bodies")
				}
				return lit == nil
			})
			if lit != nil {
				return lit
			}
		}
	}
	isGlobal := func(e ast.Expr) bool {
		for {
			switch x := e.(type) {
			case *ast.ParenExpr:
				e = x.X
			case *ast.IndexExpr:
				e = x.X
			case *ast.SelectorExpr:
				e = x.X
			case *ast.StarExpr:
				e = x.X
			case *ast.SliceExpr:
				e = x.X
			case *ast.Ident:
				return x.Obj != nil && globals[x.Obj]
			default:
				return false
			}
		}
	}
	errGlobal := errors.New("write to a package-level variable not allowed for generated bodies")
	var bad error
	for _, decl := range file.Decls {
		ast.Inspect(decl, func(n ast.Node) bool {
			if bad != nil {
				return false
			}
			switch x := n.(type) {
			case *ast.Ident:
				if x.Name == "main" || x.Name == "failure" || strings.HasPrefix(x.Name, "harness") {
					bad = fmt.Errorf("generated bodies must not reference %s", x.Name)
				}
			case *ast.ChanType, *ast.SelectStmt, *ast.SendStmt:
				bad = errors.New("channel operations (chan, select, send) not allowed for generated bodies")
			case *ast.BasicLit:
				if x.Kind == token.STRING {
					if v, err := strconv.Unquote(x.Value); err == nil && formatPointer.MatchString(strings.ReplaceAll(v, "%%", "")) {
						bad = errors.New("%p not allowed for generated bodies (addresses are not deterministic)")
					}
				}
			case *ast.AssignStmt:
				for _, l := range x.Lhs {
					if isGlobal(l) {
						bad = errGlobal
					}
				}
			case *ast.IncDecStmt:
				if isGlobal(x.X) {
					bad = errGlobal
				}
			case *ast.RangeStmt:
				if x.Tok == token.ASSIGN && (x.Key != nil && isGlobal(x.Key) || x.Value != nil && isGlobal(x.Value)) {
					bad = errGlobal
				}
			case *ast.UnaryExpr:
				switch {
				case x.Op == token.ARROW:
					bad = errors.New("channel operations (receive) not allowed for generated bodies")
				case x.Op == token.AND && isGlobal(x.X):
					bad = errors.New("address of a package-level variable not allowed for generated bodies")
				}

			case *ast.GoStmt:
				bad = errors.New("go statement not allowed for generated bodies")
			case *ast.SelectorExpr:
				if id, ok := x.X.(*ast.Ident); ok && fmtNames[id.Name] && bannedFmt[x.Sel.Name] {
					bad = fmt.Errorf("call not allowed for generated bodies: fmt.%s", x.Sel.Name)
				}
			case *ast.CallExpr:
				if id, ok := x.Fun.(*ast.Ident); ok {
					switch id.Name {
					case "print", "println", "close":
						bad = fmt.Errorf("call not allowed for generated bodies: %s", id.Name)
					case "delete", "clear", "copy":
						if len(x.Args) > 0 && isGlobal(x.Args[0]) {
							bad = errGlobal
						}
					}
				}
			}
			return bad == nil
		})
	}
	return bad
}

func receiverBase(e ast.Expr) *ast.Ident {
	for {
		switch x := e.(type) {
		case *ast.ParenExpr:
			e = x.X
		case *ast.StarExpr:
			e = x.X
		case *ast.IndexExpr:
			e = x.X
		case *ast.IndexListExpr:
			e = x.X
		case *ast.Ident:
			return x
		default:
			return nil
		}
	}
}

func lintName(name string) error {
	if universeNames[name] {
		return fmt.Errorf("generated bodies must not declare the predeclared name %s", name)
	}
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
No channels, select or %p. Do not declare Go predeclared names (such as max, min, len, append, error, any) at package level, do not refer to names starting with harness, and declare methods only on types you declare.
Package-level var initializers may not contain function literals and functions may not assign to package-level variables.
The function must be deterministic: the same input always gives the same output.
`, nil
}
