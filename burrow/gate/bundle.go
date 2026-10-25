package gate

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"sort"

	"github.com/TeamGopher/burrow/contract"
	"github.com/TeamGopher/burrow/plugin/gocode"
)

// File is one code file of a bundle.
type File struct {
	Path, Role string
	Content    []byte
}

// BundleID returns "<path>@<64 hex>" for the root function's intent key.
func BundleID(k contract.IntentKey) string { return k.Path + "@" + k.Hash }

var contentHashRE = regexp.MustCompile(`^[0-9a-f]{64}$`)

var versionRE = regexp.MustCompile(`^bv1-[0-9a-f]{64}$`)

// BundleDep is one direct helper of a function as its bundle version binds it: the helper's intent hash and its own
// bundle version.
type BundleDep struct{ Hash, Version string }

// BundleVersion returns "bv1-" plus the sha256 hex of "burrow-bundle/v1\nroot go <contentHash>\n". With helpers the text
// gains one "helper <hash> <version>" line each; see BundleVersionOf.
func BundleVersion(contentHash string) (string, error) { return BundleVersionOf(contentHash, nil) }

// BundleVersionOf returns "bv1-" + sha256 hex of "burrow-bundle/v1\nroot go <contentHash>\n" followed by
// "helper <64 hex intent hash> <version>\n" for each direct helper, sorted by hash. Binding the hash keeps a swap of
// two helpers' bodies from keeping the version. A malformed dep or a repeated hash is an error.
// BundleVersion(h) equals BundleVersionOf(h, nil).
func BundleVersionOf(contentHash string, direct []BundleDep) (string, error) {
	if !contentHashRE.MatchString(contentHash) {
		return "", errors.New("content hash must be 64 lowercase hex characters")
	}
	deps := append([]BundleDep(nil), direct...)
	sort.Slice(deps, func(i, j int) bool { return deps[i].Hash < deps[j].Hash })
	text := "burrow-bundle/v1\nroot go " + contentHash + "\n"
	for i, d := range deps {
		if !contentHashRE.MatchString(d.Hash) {
			return "", errors.New("helper intent hash must be 64 lowercase hex characters")
		}
		if !versionRE.MatchString(d.Version) {
			return "", errors.New("helper version must be bv1- and 64 lowercase hex characters")
		}
		if i > 0 && d.Hash == deps[i-1].Hash {
			return "", errors.New("helper intent hash is repeated")
		}
		text += "helper " + d.Hash + " " + d.Version + "\n"
	}
	sum := sha256.Sum256([]byte(text))
	return "bv1-" + hex.EncodeToString(sum[:]), nil
}

// BundleFiles returns the code files of a bundle: the 4g files of the root, body.go (role root, the stored body
// verbatim) and types.go (role glue, rendered from the stored contract by the generator the sandbox uses, so In, Out,
// Fail and the Fail constants match the body), followed by, per helper sorted by bundle id, h/<hash>/body.go (role
// helper) and h/<hash>/types.go (role helper_glue), built by gocode.GenerateBundle. The harness main.go and go.mod are
// not included. Every body is linted as the sandbox lints it.
func BundleFiles(stored contract.Contract, body []byte, helpers []Helper) ([]File, error) {
	sorted := append([]Helper(nil), helpers...)
	sort.Slice(sorted, func(i, j int) bool { return BundleID(sorted[i].Key) < BundleID(sorted[j].Key) })
	srcs := make([]gocode.HelperSource, len(sorted))
	for i, h := range sorted {
		srcs[i] = gocode.HelperSource{Hash: h.Key.Hash, Contract: h.Contract, Body: []byte(h.Body)}
	}
	proj, err := gocode.GenerateBundle(stored, body, srcs)
	if err != nil {
		return nil, fmt.Errorf("bundle files: %w", err)
	}
	files := []File{
		{Path: "body.go", Role: "root", Content: append([]byte(nil), body...)},
		{Path: "types.go", Role: "glue", Content: proj.Files["types.go"]},
	}
	for _, h := range sorted {
		dir := "h/" + h.Key.Hash + "/"
		files = append(files,
			File{Path: dir + "body.go", Role: "helper", Content: proj.Files[dir+"body.go"]},
			File{Path: dir + "types.go", Role: "helper_glue", Content: proj.Files[dir+"types.go"]})
	}
	return files, nil
}
