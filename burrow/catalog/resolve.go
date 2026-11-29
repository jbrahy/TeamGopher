package catalog

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
)

// ErrAmbiguousKey is wrapped by ResolveKey when a path@prefix reference matches
// more than one function.
var ErrAmbiguousKey = errors.New("ambiguous key")

var prefixRE = regexp.MustCompile(`^[0-9a-f]{12,64}$`)

// parseRef splits a key reference into either a full hash or a path and hash
// prefix. It touches no database.
func parseRef(ref string) (full bool, path, prefix string, err error) {
	if hexHashRE.MatchString(ref) {
		return true, "", "", nil
	}
	i := strings.LastIndex(ref, "@")
	if i <= 0 {
		return false, "", "", fmt.Errorf("key %q must be 64 hex characters or path@hash-prefix", ref)
	}
	path, prefix = ref[:i], ref[i+1:]
	if !prefixRE.MatchString(prefix) {
		return false, "", "", fmt.Errorf("hash prefix must be 12 to 64 lowercase hex characters")
	}
	return false, path, prefix, nil
}

// ResolveKey turns a key reference into a full intent hash. ref is either the
// full 64 hex hash or path@prefix with a lowercase hex prefix of at least 12
// characters. It returns an error wrapping ErrNotFound when nothing matches
// and an error wrapping ErrAmbiguousKey when more than one function matches.
func (s *Store) ResolveKey(ctx context.Context, ref string) (string, error) {
	full, path, prefix, err := parseRef(ref)
	if err != nil {
		return "", fmt.Errorf("resolve key: %w", err)
	}
	if full {
		var found bool
		err := s.pool.QueryRow(ctx,
			`select exists (select 1 from functions where intent_hash = $1)`, ref).Scan(&found)
		if err != nil {
			return "", fmt.Errorf("select function: %w", err)
		}
		if !found {
			return "", fmt.Errorf("resolve key %s: %w", ref, ErrNotFound)
		}
		return ref, nil
	}
	rows, err := s.pool.Query(ctx,
		`select intent_hash from functions
		 where intent_path = $1 and left(intent_hash, $2::int) = $3
		 order by intent_hash limit 2`, path, len(prefix), prefix)
	if err != nil {
		return "", fmt.Errorf("select by prefix: %w", err)
	}
	defer rows.Close()
	var hashes []string
	for rows.Next() {
		var h string
		if err := rows.Scan(&h); err != nil {
			return "", fmt.Errorf("scan hash: %w", err)
		}
		hashes = append(hashes, h)
	}
	if err := rows.Err(); err != nil {
		return "", fmt.Errorf("iterate hashes: %w", err)
	}
	switch len(hashes) {
	case 0:
		return "", fmt.Errorf("resolve key %s: %w", ref, ErrNotFound)
	case 1:
		return hashes[0], nil
	}
	return "", fmt.Errorf("resolve key %s: %w", ref, ErrAmbiguousKey)
}
