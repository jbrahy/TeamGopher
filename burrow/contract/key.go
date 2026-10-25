package contract

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
)

// IntentKey identifies a contract's intent: a readable path plus a hash of its canonical form.
type IntentKey struct {
	// Path is the object with "." replaced by "/", then "/" and the canonical verb.
	Path string
	// Hash is the lowercase hex sha256 of the canonical contract text.
	Hash string
}

// Key derives the intent key of the contract.
func (c Contract) Key() (IntentKey, error) {
	canon, err := c.Canonical()
	if err != nil {
		return IntentKey{}, err
	}
	sum := sha256.Sum256([]byte(canon))
	return IntentKey{Path: IntentPath(c.Verb, c.Object), Hash: hex.EncodeToString(sum[:])}, nil
}

// IntentPath returns the Path of the intent key of any contract with this verb and object: two contracts have the
// same verb and object, compared canonically, exactly when their paths are equal.
func IntentPath(verb, object string) string {
	return strings.ReplaceAll(strings.ToLower(object), ".", "/") + "/" + canonicalVerb(verb)
}

// String returns the path and the first 12 hex characters of the hash, joined by "@". A hash shorter than 12 characters is used whole.
func (k IntentKey) String() string {
	if len(k.Hash) < 12 {
		return k.Path + "@" + k.Hash
	}
	return k.Path + "@" + k.Hash[:12]
}
