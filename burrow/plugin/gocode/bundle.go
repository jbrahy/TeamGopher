package gocode

import (
	"bytes"
	"errors"
	"fmt"
	"go/format"
	"go/parser"
	"go/token"

	"github.com/TeamGopher/burrow/contract"
	"github.com/TeamGopher/burrow/plugin"
)

// HelperPackage is the package name every helper is compiled under.
const HelperPackage = "helper"

// HelperSource is one function of a bundle closure as the layout needs it. Body is the stored body (package main).
type HelperSource struct {
	Hash     string
	Contract contract.Contract
	Body     []byte
}

// GenerateBundle returns Generate's four files for root plus, for each helper, h/<hash>/body.go (Body with its
// package clause renamed to HelperPackage) and h/<hash>/types.go (types.go.tmpl for the helper's contract with
// package helper). It checks every body with checkBody as package main before the rename, refuses a helper contract
// with effects, and requires every helper import of the root and of each helper to name a hash in helpers. With no
// helpers the result equals Generate(root, body) byte for byte. It does not detect helper cycles or unused
// helpers; CheckClosure does. Errors match plugin.ErrInput.
func GenerateBundle(root contract.Contract, body []byte, helpers []HelperSource) (Project, error) {
	known := map[string]bool{}
	for _, h := range helpers {
		if !isHash(h.Hash) {
			return Project{}, plugin.InputError(fmt.Errorf("helper hash %q is malformed", h.Hash), false)
		}
		if known[h.Hash] {
			return Project{}, plugin.InputError(fmt.Errorf("helper %s is given twice", short(h.Hash)), false)
		}
		known[h.Hash] = true
	}
	p, err := generate(root, body, true)
	if err != nil {
		return Project{}, err
	}
	if err := resolveImports(body, known); err != nil {
		return Project{}, err
	}
	for _, h := range helpers {
		if len(h.Contract.Effects) > 0 {
			return Project{}, plugin.InputError(errors.New("effects not supported"), true)
		}
		data, err := buildData(h.Contract)
		if err != nil {
			return Project{}, plugin.InputError(err, true)
		}
		if err := checkBodyWith(h.Body, true); err != nil {
			return Project{}, plugin.InputError(err, false)
		}
		if err := resolveImports(h.Body, known); err != nil {
			return Project{}, err
		}
		renamed, err := RenamePackage(h.Body, HelperPackage)
		if err != nil {
			return Project{}, plugin.InputError(err, false)
		}
		data.Package = HelperPackage
		var buf bytes.Buffer
		if err := templates.ExecuteTemplate(&buf, "types.go.tmpl", data); err != nil {
			return Project{}, fmt.Errorf("render helper types.go: %w", err)
		}
		glue, err := format.Source(buf.Bytes())
		if err != nil {
			return Project{}, fmt.Errorf("format helper types.go: %w", err)
		}
		p.Files["h/"+h.Hash+"/body.go"] = renamed
		p.Files["h/"+h.Hash+"/types.go"] = glue
	}
	return p, nil
}

// resolveImports requires every helper import of body to name a hash in known.
func resolveImports(body []byte, known map[string]bool) error {
	imports, err := HelperImports(body)
	if err != nil {
		return err
	}
	for _, imp := range imports {
		if !known[imp.Hash] {
			return plugin.InputError(fmt.Errorf("body imports helper %s that is not part of the bundle", short(imp.Hash)), false)
		}
	}
	return nil
}

// RenamePackage returns body, whose package clause must be main, with the identifier of that clause replaced by
// name, found by go/parser at file.Name's offset; no other byte changes. UnrenamePackage reverses it and checks the
// old name.
func RenamePackage(body []byte, name string) ([]byte, error) {
	if name == "_" || !token.IsIdentifier(name) {
		return nil, fmt.Errorf("package name %q is not an identifier", name)
	}
	return setPackage(body, "main", name)
}

// UnrenamePackage returns body with its package clause, which must be name, changed back to main.
func UnrenamePackage(body []byte, name string) ([]byte, error) {
	return setPackage(body, name, "main")
}

// setPackage replaces the package clause identifier with to; from is the name it must have.
func setPackage(body []byte, from, to string) ([]byte, error) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "body.go", body, parser.PackageClauseOnly)
	if err != nil {
		return nil, fmt.Errorf("parse body: %w", err)
	}
	if file.Name.Name != from {
		return nil, fmt.Errorf("body is in package %s, want %s", file.Name.Name, from)
	}
	start := fset.Position(file.Name.Pos()).Offset
	end := fset.Position(file.Name.End()).Offset
	out := append([]byte(nil), body[:start]...)
	out = append(out, to...)
	return append(out, body[end:]...), nil
}
