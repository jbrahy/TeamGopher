package gate

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"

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

// BundleVersion returns "bv1-" plus the sha256 hex of "burrow-bundle/v1\nroot go <contentHash>\n". Phase 4h appends one
// "helper <version>" line per helper; with none the text is exactly this one.
func BundleVersion(contentHash string) (string, error) {
	if !contentHashRE.MatchString(contentHash) {
		return "", errors.New("content hash must be 64 lowercase hex characters")
	}
	sum := sha256.Sum256([]byte("burrow-bundle/v1\nroot go " + contentHash + "\n"))
	return "bv1-" + hex.EncodeToString(sum[:]), nil
}

// BundleFiles returns the two code files of a Phase 4g bundle: body.go (role root, the stored body verbatim) and
// types.go (role glue, rendered from the stored contract by the generator the sandbox uses, so In, Out, Fail and the
// Fail constants match the body). The harness main.go and go.mod are not included. The body is linted as the sandbox
// lints it.
func BundleFiles(stored contract.Contract, body []byte) ([]File, error) {
	proj, err := (gocode.Lang{}).Generate(stored, body)
	if err != nil {
		return nil, fmt.Errorf("bundle files: %w", err)
	}
	return []File{
		{Path: "body.go", Role: "root", Content: append([]byte(nil), body...)},
		{Path: "types.go", Role: "glue", Content: proj.Files["types.go"]},
	}, nil
}
