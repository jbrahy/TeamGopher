package client

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"go/parser"
	gotoken "go/token"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
)

const (
	// maxClosure is the most helper functions a bundle has, maxDirectHelpers the most a store declares or a root
	// imports itself, and maxHelperDepth the longest chain of helpers below the root (the server's caps).
	maxClosure       = 16
	maxDirectHelpers = 8
	maxHelperDepth   = 4

	// helperImportPrefix is the import path prefix of a helper package in a bundle's files.
	helperImportPrefix = "burrowfn/h/"
	helperPackage      = "helper"
)

var helperFileRe = regexp.MustCompile(`^h/([0-9a-f]{64})/(body|types)\.go$`)

// versionDep is one direct helper as a bundle version binds it: the helper's intent hash and its bundle version.
type versionDep struct{ hash, version string }

// bundleVersionOf is gate.BundleVersionOf: "bv1-" and the sha256 of "burrow-bundle/v1\nroot go <content hash>\n"
// followed by "helper <intent hash> <version>\n" for each direct helper, sorted by hash. A repeated hash is an error.
// With no helpers it is bundleVersion.
func bundleVersionOf(contentHash string, deps []versionDep) (string, error) {
	if !hex64.MatchString(contentHash) {
		return "", errors.New("content hash is not 64 lowercase hex characters")
	}
	ds := slices.Clone(deps)
	sort.Slice(ds, func(i, j int) bool { return ds[i].hash < ds[j].hash })
	text := "burrow-bundle/v1\nroot go " + contentHash + "\n"
	for i, d := range ds {
		switch {
		case !hex64.MatchString(d.hash):
			return "", errors.New("helper hash is not 64 lowercase hex characters")
		case !bundleVersionRe.MatchString(d.version):
			return "", errors.New("helper version is malformed")
		case i > 0 && d.hash == ds[i-1].hash:
			return "", errors.New("helper hash is repeated")
		}
		text += "helper " + d.hash + " " + d.version + "\n"
	}
	sum := sha256.Sum256([]byte(text))
	return "bv1-" + hex.EncodeToString(sum[:]), nil
}

// hashOfID is the intent hash of a bundle id that bundleIDRe accepted.
func hashOfID(id string) string { return id[strings.LastIndexByte(id, '@')+1:] }

// idPathOf is the intent path of a bundle id that bundleIDRe accepted.
func idPathOf(id string) string { return id[:strings.LastIndexByte(id, '@')] }

// packageClause returns the package name of src and the byte range of that name.
func packageClause(src string) (name string, start, end int, err error) {
	fset := gotoken.NewFileSet()
	f, err := parser.ParseFile(fset, "", src, parser.PackageClauseOnly)
	if err != nil {
		return "", 0, 0, errors.New("the file does not parse")
	}
	return f.Name.Name, fset.Position(f.Name.Pos()).Offset, fset.Position(f.Name.End()).Offset, nil
}

// unrenamePackage returns a helper file's body with its package clause back to main, which is the form whose sha256 is
// the helper's content_hash.
func unrenamePackage(src string) (string, error) {
	name, start, end, err := packageClause(src)
	if err != nil {
		return "", err
	}
	if name != helperPackage {
		return "", errors.New("the file is not in package helper")
	}
	return src[:start] + "main" + src[end:], nil
}

// checkPins checks the conditional helpers and bundle_version of a rendering or a store result: both absent, or both
// present with at most 8 pins, sorted by id without repeats, in the right formats.
func checkPins(what string, pins []HelperRef, version string) error {
	if pins == nil && version == "" {
		return nil
	}
	switch {
	case len(pins) == 0:
		return bad("%s.bundle_version without %s.helpers", what, what)
	case version == "":
		return bad("%s.helpers without %s.bundle_version", what, what)
	case !bundleVersionRe.MatchString(version):
		return bad("%s.bundle_version is not bv1- and 64 lowercase hex characters", what)
	case len(pins) > maxDirectHelpers:
		return bad("%s.helpers has more than %d entries", what, maxDirectHelpers)
	}
	for i, p := range pins {
		switch {
		case !bundleIDRe.MatchString(p.Burrow):
			return bad("%s.helpers[%d].burrow is malformed", what, i)
		case !bundleVersionRe.MatchString(p.Pin):
			return bad("%s.helpers[%d].pin is malformed", what, i)
		case i > 0 && p.Burrow <= pins[i-1].Burrow:
			return bad("%s.helpers is not sorted by id without repeats", what)
		}
	}
	return nil
}

// checkHelpers validates the closure of a hit and returns the version the bundle must have: bundleVersion of the root
// content hash without helpers, else bundleVersionOf it and the direct helpers. Every rule is the server's: at most 16
// helpers, sorted unique ids, fields well formed, import paths, requires that name entries, no cycle, depth at most 4,
// a direct entry, every entry reachable, and each version the Merkle version of its content hash and its requires.
func (b *Bundle) checkHelpers() (string, error) {
	if len(b.Helpers) == 0 {
		return bundleVersion(b.Root.ContentHash), nil
	}
	if len(b.Helpers) > maxClosure {
		return "", bad("bundle.helpers has more than %d entries", maxClosure)
	}
	idx := make(map[string]int, len(b.Helpers))
	rootHash := hashOfID(b.ID)
	seenHash := make(map[string]bool, len(b.Helpers))
	for i, h := range b.Helpers {
		field := fmt.Sprintf("bundle.helpers[%d]", i)
		switch {
		case !bundleIDRe.MatchString(h.ID):
			return "", bad("%s.id is malformed", field)
		case hashOfID(h.ID) == rootHash:
			return "", bad("%s is the root function itself", field)
		case i > 0 && h.ID <= b.Helpers[i-1].ID:
			return "", bad("bundle.helpers is not sorted by id without repeats")
		case seenHash[hashOfID(h.ID)]:
			return "", bad("bundle.helpers has one intent hash under two ids")
		case !bundleVersionRe.MatchString(h.Version):
			return "", bad("%s.version is not bv1- and 64 lowercase hex characters", field)
		case !keyRe.MatchString(h.Key):
			return "", bad("%s.key is malformed", field)
		case h.Contract == nil:
			return "", bad("%s.contract is null", field)
		case h.Lang != "go":
			return "", bad("%s.lang is not go", field)
		case h.RenderingVersion < 1:
			return "", bad("%s.rendering_version is below 1", field)
		case !hex64.MatchString(h.BehaviorHash) || !hex64.MatchString(h.ContentHash):
			return "", bad("%s.behavior_hash or content_hash is not 64 lowercase hex characters", field)
		case h.ImportPath != helperImportPrefix+hashOfID(h.ID):
			return "", bad("%s.import_path is not burrowfn/h/ and the hash of its id", field)
		}
		at := strings.LastIndexByte(h.Key, '@')
		if idPath, idHash, _ := strings.Cut(h.ID, "@"); idPath != h.Key[:at] || !strings.HasPrefix(idHash, h.Key[at+1:]) {
			return "", bad("%s.id is not the path of its key with a hash starting with its suffix", field)
		}
		// the contract is the function the id names: its intent key has the id's path and hash
		if k, err := h.Contract.Key(); err != nil || k.Hash != hashOfID(h.ID) || k.Path != idPathOf(h.ID) {
			return "", bad("%s.contract is not the contract of its id", field)
		}
		seenHash[hashOfID(h.ID)] = true
		idx[h.ID] = i
	}
	direct := 0
	for i, h := range b.Helpers {
		if h.Direct {
			direct++
		}
		for j, r := range h.Requires {
			switch {
			case j > 0 && r <= h.Requires[j-1]:
				return "", bad("bundle.helpers[%d].requires is not sorted without repeats", i)
			default:
				if _, ok := idx[r]; !ok {
					return "", bad("bundle.helpers[%d].requires names an id that is not an entry", i)
				}
			}
		}
	}
	if direct == 0 {
		return "", bad("bundle.helpers has no direct entry")
	}
	if direct > maxDirectHelpers {
		return "", bad("bundle.helpers has more than %d direct entries", maxDirectHelpers)
	}
	// cycles and depth: height(i) is the longest chain of helpers from entry i downward, itself included
	const visiting, done = 1, 2
	state := make([]int, len(b.Helpers))
	height := make([]int, len(b.Helpers))
	var walk func(i int) error
	walk = func(i int) error {
		state[i] = visiting
		tall := 0
		for _, r := range b.Helpers[i].Requires {
			j := idx[r]
			switch state[j] {
			case visiting:
				return bad("bundle.helpers has a cycle")
			case 0:
				if err := walk(j); err != nil {
					return err
				}
			}
			tall = max(tall, height[j])
		}
		state[i], height[i] = done, tall+1
		return nil
	}
	for i, h := range b.Helpers {
		if !h.Direct {
			continue
		}
		if state[i] == 0 {
			if err := walk(i); err != nil {
				return "", err
			}
		}
		if height[i] > maxHelperDepth {
			return "", bad("bundle.helpers is deeper than %d levels", maxHelperDepth)
		}
	}
	for i := range b.Helpers {
		if state[i] != done {
			return "", bad("bundle.helpers has an entry the root does not reach")
		}
	}
	// the Merkle versions
	var rootDeps []versionDep
	for i, h := range b.Helpers {
		deps := make([]versionDep, 0, len(h.Requires))
		for _, r := range h.Requires {
			deps = append(deps, versionDep{hashOfID(r), b.Helpers[idx[r]].Version})
		}
		v, err := bundleVersionOf(h.ContentHash, deps)
		if err != nil || v != h.Version {
			return "", bad("bundle.helpers[%d].version is not the bundle version of its content_hash and requires", i)
		}
		if h.Direct {
			rootDeps = append(rootDeps, versionDep{hashOfID(h.ID), h.Version})
		}
	}
	v, err := bundleVersionOf(b.Root.ContentHash, rootDeps)
	if err != nil {
		return "", bad("bundle.root.content_hash or a direct helper is malformed")
	}
	return v, nil
}

// checkHelperFile checks one nested file of a bundle against the helper entries, by intent hash.
func (b *Bundle) checkHelperFile(f BundleFile, byHash map[string]int) error {
	m := helperFileRe.FindStringSubmatch(f.Path)
	if m == nil {
		return bad("bundle.files path is not a plain .go file name or h/<hash>/body.go or types.go")
	}
	i, ok := byHash[m[1]] // the hashes of the entries are unique (checkHelpers)
	if !ok {
		return bad("bundle.files has a file of a helper that is not an entry")
	}
	wantRole := "helper"
	if m[2] == "types" {
		wantRole = "helper_glue"
	}
	if f.Role != wantRole {
		return bad("bundle.files role of %s is not %s", m[2]+".go", wantRole)
	}
	name, _, _, perr := packageClause(f.Content)
	if perr != nil || name != helperPackage {
		return bad("bundle.files helper file is not in package helper")
	}
	if m[2] == "body" {
		src, err := unrenamePackage(f.Content)
		if err != nil || sha256Hex(src) != b.Helpers[i].ContentHash {
			return bad("bundle.files helper body is not the stored body: its sha256 is not the entry's content_hash")
		}
	}
	return nil
}

func sha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// ---- Relocate ----

// importElemRe is one element of an import path prefix: it starts with a letter or digit, so it is not empty, ".",
// ".." or "...", and has no leading "-", "." or "~"; it may hold letters, digits and . _ - after that.
var importElemRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

// validImportPrefix reports whether p is a module-style import path every element of which Go accepts: the elements
// above, none ending in "." or holding "..".
func validImportPrefix(p string) bool {
	for _, e := range strings.Split(p, "/") {
		if !importElemRe.MatchString(e) || strings.HasSuffix(e, ".") || strings.Contains(e, "..") {
			return false
		}
	}
	return true
}

// Relocate returns the bundle's files ready to be written under a caller's module: the package clause of the root
// and glue files renamed to rootPackage, and every import path starting with "burrowfn/h/" in every file rewritten to
// importPrefix + "/h/" + <hash>. Only the package clause identifier and those import path literals change; paths and
// roles stay, so write each file at its Path under the directory whose import path is importPrefix. The helper files
// keep package helper. importPrefix must be a module-style import path whose elements Go accepts (they start with a
// letter or digit and hold letters, digits and . _ -, never end in "." or hold "..") and rootPackage a Go identifier. Relocate does not change the bundle.
func (b *Bundle) Relocate(importPrefix, rootPackage string) ([]BundleFile, error) {
	if !validImportPrefix(importPrefix) {
		return nil, errors.New("burrow: relocate: import prefix is not a module-style import path")
	}
	if rootPackage == "_" || !gotoken.IsIdentifier(rootPackage) {
		return nil, errors.New("burrow: relocate: root package is not a Go identifier")
	}
	out := make([]BundleFile, len(b.Files))
	for i, f := range b.Files {
		nested := strings.Contains(f.Path, "/")
		if (nested && helperFileRe.FindStringSubmatch(f.Path) == nil) || (!nested && !plainGoFile(f.Path)) {
			return nil, errors.New("burrow: relocate: a file path is not safe to write")
		}
		content, err := relocateFile(f.Content, importPrefix, rootPackage, !nested)
		if err != nil {
			return nil, err
		}
		out[i] = BundleFile{Path: f.Path, Role: f.Role, Content: content}
	}
	return out, nil
}

// relocateFile rewrites the helper imports of one file and, for a root or glue file, its package clause.
func relocateFile(src, importPrefix, rootPackage string, renamePackage bool) (string, error) {
	fset := gotoken.NewFileSet()
	f, err := parser.ParseFile(fset, "", src, parser.ImportsOnly)
	if err != nil {
		return "", errors.New("burrow: relocate: a file does not parse")
	}
	type edit struct {
		start, end int
		text       string
	}
	var edits []edit
	if renamePackage {
		edits = append(edits, edit{fset.Position(f.Name.Pos()).Offset, fset.Position(f.Name.End()).Offset, rootPackage})
	}
	for _, imp := range f.Imports {
		path, err := strconv.Unquote(imp.Path.Value)
		if err != nil {
			return "", errors.New("burrow: relocate: a file has a malformed import")
		}
		if path != "burrowfn" && !strings.HasPrefix(path, "burrowfn/") {
			continue
		}
		hash, ok := strings.CutPrefix(path, helperImportPrefix)
		if !ok || !hex64.MatchString(hash) {
			return "", errors.New("burrow: relocate: a file imports burrowfn other than a helper")
		}
		edits = append(edits, edit{fset.Position(imp.Path.Pos()).Offset, fset.Position(imp.Path.End()).Offset,
			strconv.Quote(importPrefix + "/h/" + hash)})
	}
	sort.Slice(edits, func(i, j int) bool { return edits[i].start > edits[j].start })
	for _, e := range edits {
		src = src[:e.start] + e.text + src[e.end:]
	}
	return src, nil
}

// checkStoreHelpers refuses helpers the server would refuse for their shape or without looking at the catalog: they
// need lang go, at most 8, each a bundle id and a bundle version, no intent hash twice (whatever path it carries) and
// not the function itself.
func checkStoreHelpers(req StoreRequest) error {
	hs := req.Helpers
	if len(hs) == 0 {
		return nil
	}
	if req.Lang != "" && req.Lang != "go" {
		return &ArgumentError{"helpers", `need lang "" or "go"`}
	}
	if len(hs) > maxDirectHelpers {
		return &ArgumentError{"helpers", "must hold at most 8 entries"}
	}
	self := ""
	if k, err := req.Contract.Key(); err == nil {
		self = k.Hash
	}
	seen := map[string]bool{}
	for i, h := range hs {
		switch {
		case !bundleIDRe.MatchString(h.Burrow):
			return &ArgumentError{"helpers", fmt.Sprintf("[%d].Burrow is not a bundle id (<intent path>@<64 lowercase hex>)", i)}
		case !bundleVersionRe.MatchString(h.Pin):
			return &ArgumentError{"helpers", fmt.Sprintf("[%d].Pin is not a bundle version (bv1- and 64 lowercase hex)", i)}
		case seen[hashOfID(h.Burrow)]:
			return &ArgumentError{"helpers", fmt.Sprintf("[%d] repeats an intent hash", i)}
		case hashOfID(h.Burrow) == self:
			return &ArgumentError{"helpers", fmt.Sprintf("[%d] is the function being stored", i)}
		}
		seen[hashOfID(h.Burrow)] = true
	}
	return nil
}
