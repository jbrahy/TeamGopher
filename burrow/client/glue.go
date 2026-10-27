package client

import (
	"bytes"
	"errors"
	"fmt"
	"go/format"
	"sort"
	"strconv"
	"strings"
	"text/template"

	"github.com/TeamGopher/burrow/contract"
)

// The glue files of a bundle (the root types.go and each h/<hash>/types.go) are generated, not stored, so the bundle
// version does not cover them. The client therefore rebuilds each one from the contract it already validates and
// requires the served file, normalized by go/format, to equal it; a mismatch is a protocol error. Normalizing the
// served file keeps a gofmt change between Go versions from rejecting a valid hit; only formatting is tolerated.
//
// This duplicates plugin/gocode (templates/types.go.tmpl, GoType, Pascal, FailConst) because the client must not
// import server-side packages. TestGlueParityWithGocode (client/glue_test.go) compares the two for every
// library and example contract, so they cannot drift; change them together.

const glueTemplate = `package {{.Package}}

// In holds the positional inputs of Run.
type In struct {
{{- range .Inputs}}
	{{.Field}} {{.Type}} {{.Tag}}
{{- end}}
}

// Out holds the positional outputs of Run. Output lists are never null: the
// harness encodes nil slices as [], nil maps as {} and nil bytes as an empty
// string at any depth; optional (pointer) outputs stay null when nil.
type Out struct {
{{- range $i, $o := .Outputs}}
	R{{$i}} {{$o}}
{{- end}}
}

// Failure kinds declared by the contract.
const (
{{- range .Failures}}
	{{.Const}} = {{.Value}}
{{- end}}
)

type failure struct{ kind string }

func (f *failure) Error() string { return f.kind }

// Fail returns an error that the harness reports as a contract failure of the given kind.
func Fail(kind string) error { return &failure{kind: kind} }
`

var glueTmpl = template.Must(template.New("types.go").Parse(glueTemplate))

type glueField struct{ Field, Type, Tag string }

type glueConst struct{ Const, Value string }

type glueData struct {
	Package  string
	Inputs   []glueField
	Outputs  []string
	Failures []glueConst
}

// renderGlue returns the glue file for contract c in the given package, as the server generates it.
func renderGlue(c contract.Contract, pkg string) (string, error) {
	if len(c.Effects) > 0 {
		return "", errors.New("effects not supported")
	}
	d := glueData{Package: pkg}
	seen := map[string]bool{}
	for i, in := range c.Inputs {
		t, err := contract.ParseType(in.Type)
		if err != nil {
			return "", fmt.Errorf("input %d type: %w", i, err)
		}
		gt, err := glueGoType(t)
		if err != nil {
			return "", fmt.Errorf("input %d type: %w", i, err)
		}
		field := gluePascal(in.Name)
		if seen[field] {
			return "", errors.New("duplicate input name")
		}
		seen[field] = true
		d.Inputs = append(d.Inputs, glueField{Field: field, Type: gt, Tag: strconv.Quote("json:" + strconv.Quote(in.Name))})
	}
	for i, o := range c.Outputs {
		t, err := contract.ParseType(o)
		if err != nil {
			return "", fmt.Errorf("output %d: %w", i, err)
		}
		gt, err := glueGoType(t)
		if err != nil {
			return "", fmt.Errorf("output %d: %w", i, err)
		}
		d.Outputs = append(d.Outputs, gt)
	}
	seen = map[string]bool{}
	for _, f := range c.Failures {
		name := "Fail" + gluePascal(f)
		if seen[name] {
			return "", errors.New("duplicate failure constant")
		}
		seen[name] = true
		d.Failures = append(d.Failures, glueConst{Const: name, Value: strconv.Quote(f)})
	}
	var buf bytes.Buffer
	if err := glueTmpl.Execute(&buf, d); err != nil {
		return "", err
	}
	src, err := format.Source(buf.Bytes())
	if err != nil {
		return "", err
	}
	return string(src), nil
}

func glueGoType(t contract.Type) (string, error) {
	switch t.Kind {
	case contract.KindString:
		return "string", nil
	case contract.KindInt64:
		return "int64", nil
	case contract.KindFloat64:
		return "float64", nil
	case contract.KindBool:
		return "bool", nil
	case contract.KindBytes:
		return "[]byte", nil
	case contract.KindList:
		return glueWrap("[]", t.Elem)
	case contract.KindOptional:
		return glueWrap("*", t.Elem)
	case contract.KindMap:
		if t.Key == nil || t.Key.Kind != contract.KindString {
			return "", errors.New("unsupported map key")
		}
		return glueWrap("map[string]", t.Elem)
	case contract.KindRecord:
		if len(t.Fields) == 0 {
			return "struct{}", nil // the empty record: the value {}
		}
		fields := append([]contract.Field(nil), t.Fields...)
		sort.Slice(fields, func(i, j int) bool { return fields[i].Name < fields[j].Name })
		seen := map[string]bool{}
		parts := make([]string, 0, len(fields))
		for _, f := range fields {
			name := gluePascal(f.Name)
			if seen[name] {
				return "", fmt.Errorf("duplicate field %q", name)
			}
			seen[name] = true
			ft, err := glueGoType(f.Type)
			if err != nil {
				return "", err
			}
			parts = append(parts, fmt.Sprintf("%s %s `json:%q`", name, ft, f.Name))
		}
		return "struct{ " + strings.Join(parts, "; ") + " }", nil
	}
	return "", fmt.Errorf("unsupported type kind %d", t.Kind)
}

func glueWrap(prefix string, elem *contract.Type) (string, error) {
	if elem == nil {
		return "", errors.New("unsupported type: missing element")
	}
	s, err := glueGoType(*elem)
	if err != nil {
		return "", err
	}
	return prefix + s, nil
}

// gluePascal converts a name to an exported Go identifier: ASCII letters and digits are kept, anything else
// separates words, and a leading digit or an empty result gets an X prefix.
func gluePascal(name string) string {
	var b strings.Builder
	upper := true
	for i := 0; i < len(name); i++ {
		c := name[i]
		switch {
		case c >= 'a' && c <= 'z':
			if upper {
				c -= 'a' - 'A'
			}
			b.WriteByte(c)
			upper = false
		case (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9'):
			b.WriteByte(c)
			upper = false
		default:
			upper = true
		}
	}
	s := b.String()
	if s == "" || (s[0] >= '0' && s[0] <= '9') {
		return "X" + s
	}
	return s
}

// sameGlue reports whether the served file equals the rebuilt glue after go/format, so only formatting may differ.
func sameGlue(served, rebuilt string) bool {
	norm, err := format.Source([]byte(served))
	return err == nil && string(norm) == rebuilt
}

// checkGlue requires every glue file of the bundle to equal the glue rebuilt from its contract, and the root
// contract to be the one the bundle id and key name, so the glue is bound to the contract as far as the key is.
func (b *Bundle) checkGlue() error {
	if k, err := b.Root.Contract.Key(); err != nil || k.Hash != hashOfID(b.ID) || k.Path != idPathOf(b.ID) ||
		!strings.HasPrefix(k.Hash, b.Root.Key[strings.LastIndexByte(b.Root.Key, '@')+1:]) {
		return bad("bundle.root.contract is not the contract of its id and key")
	}
	rootGlue, err := renderGlue(*b.Root.Contract, "main")
	if err != nil {
		return bad("bundle.root.contract does not render a glue file: %v", err)
	}
	byHash := make(map[string]*BundleHelper, len(b.Helpers))
	for i := range b.Helpers {
		byHash[hashOfID(b.Helpers[i].ID)] = &b.Helpers[i]
	}
	for _, f := range b.Files {
		switch {
		case f.Path == "types.go" && f.Role == "glue":
			if !sameGlue(f.Content, rootGlue) {
				return bad("bundle.files types.go is not the glue generated from bundle.root.contract")
			}
		case f.Role == "helper_glue":
			m := helperFileRe.FindStringSubmatch(f.Path)
			h := byHash[m[1]] // checkHelperFile already matched the path to an entry
			want, err := renderGlue(*h.Contract, helperPackage)
			if err != nil {
				return bad("bundle.helpers contract does not render a glue file: %v", err)
			}
			if !sameGlue(f.Content, want) {
				return bad("bundle.files helper_glue is not the glue generated from the helper's contract")
			}
		}
	}
	return nil
}
