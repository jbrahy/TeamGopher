package gocode

import (
	"errors"
	"fmt"
	"go/parser"
	"go/token"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/TeamGopher/burrow/plugin"
)

// HelperImportPrefix is the import path prefix of a helper package; the rest is the helper's 64 hex intent hash.
const HelperImportPrefix = "burrowfn/h/"

// HelperImport is one helper import of a body.
type HelperImport struct{ Alias, Hash string }

// HelperImports parses body and returns its helper imports sorted by Hash. An import under "burrowfn" must be
// HelperImportPrefix plus 64 lowercase hex characters with an explicit alias that is a Go identifier, not "_" or
// ".", not a reserved or predeclared name (In, Out, Fail*, failure, harness*, main, helper, the universe names), and
// unique; a hash may be imported once. Other burrowfn imports are refused. Errors match plugin.ErrInput.
func HelperImports(body []byte) ([]HelperImport, error) {
	imports, err := helperImports(body)
	if err != nil {
		return nil, plugin.InputError(err, false)
	}
	return imports, nil
}

// CheckHelperImports returns HelperImports(body) when its hashes are exactly declared (any order), else an ErrInput
// error naming the first undeclared import or the first declared hash that is not imported (12 hex shown).
func CheckHelperImports(body []byte, declared []string) ([]HelperImport, error) {
	imports, err := HelperImports(body)
	if err != nil {
		return nil, err
	}
	want := map[string]bool{}
	for i, h := range declared {
		if want[h] {
			return nil, plugin.InputError(fmt.Errorf("helpers[%d] is repeated", i), false)
		}
		want[h] = true
	}
	have := map[string]bool{}
	for _, imp := range imports {
		if !want[imp.Hash] {
			return nil, plugin.InputError(fmt.Errorf("body imports helper %s that is not declared in helpers", short(imp.Hash)), false)
		}
		have[imp.Hash] = true
	}
	for i, h := range declared {
		if !have[h] {
			return nil, plugin.InputError(fmt.Errorf("helpers[%d] (%s) is declared but not imported", i, short(h)), false)
		}
	}
	return imports, nil
}

func short(hash string) string {
	if len(hash) > 12 {
		return hash[:12]
	}
	return hash
}

func helperImports(body []byte) ([]HelperImport, error) {
	file, err := parser.ParseFile(token.NewFileSet(), "body.go", body, parser.ImportsOnly)
	if err != nil {
		return nil, fmt.Errorf("parse body: %w", err)
	}
	var out []HelperImport
	aliases, hashes := map[string]bool{}, map[string]bool{}
	for _, imp := range file.Imports {
		path, err := strconv.Unquote(imp.Path.Value)
		if err != nil {
			return nil, fmt.Errorf("parse body: bad import %s", imp.Path.Value)
		}
		if !isBurrowfn(path) {
			continue
		}
		hash, ok := strings.CutPrefix(path, HelperImportPrefix)
		if !ok || !isHash(hash) {
			return nil, fmt.Errorf("import %s is not allowed", echoPath(path))
		}
		if imp.Name == nil {
			return nil, errors.New("helper import must have an alias")
		}
		alias := imp.Name.Name
		if alias == "_" || alias == "." || !token.IsIdentifier(alias) {
			return nil, fmt.Errorf("helper alias %s is not allowed", alias)
		}
		if reservedAlias(alias) {
			return nil, fmt.Errorf("helper alias %s is reserved", alias)
		}
		if aliases[alias] {
			return nil, fmt.Errorf("helper alias %s is repeated", alias)
		}
		if hashes[hash] {
			return nil, fmt.Errorf("helper %s is imported twice", short(hash))
		}
		aliases[alias], hashes[hash] = true, true
		out = append(out, HelperImport{Alias: alias, Hash: hash})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Hash < out[j].Hash })
	return out, nil
}

func isBurrowfn(path string) bool { return path == "burrowfn" || strings.HasPrefix(path, "burrowfn/") }

func isHash(s string) bool {
	if len(s) != 64 {
		return false
	}
	for _, r := range s {
		if !(r >= '0' && r <= '9' || r >= 'a' && r <= 'f') {
			return false
		}
	}
	return true
}

func reservedAlias(name string) bool {
	return reservedNames[name] || universeNames[name] || strings.HasPrefix(name, "Fail") ||
		strings.HasPrefix(name, "harness") || name == "main" || name == "helper" || name == "Run"
}

// maxEchoPath is the most of a client-supplied import path an error message repeats.
const maxEchoPath = 80

// echoPath cuts a path to maxEchoPath bytes on a rune boundary and marks the cut.
func echoPath(path string) string {
	if len(path) <= maxEchoPath {
		return path
	}
	cut := maxEchoPath
	for cut > 0 && !utf8.RuneStart(path[cut]) {
		cut--
	}
	return path[:cut] + "..."
}
