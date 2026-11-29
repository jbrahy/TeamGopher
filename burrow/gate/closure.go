package gate

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"

	"github.com/TeamGopher/burrow/contract"
)

// Limits on a bundle, so compile time stays inside the run limit and a response stays small.
const (
	// MaxDirectHelpers caps the helpers a root pins itself.
	MaxDirectHelpers = 8
	// MaxClosure caps the helper functions of a whole closure.
	MaxClosure = 16
	// MaxDepth caps the longest chain of helpers below the root.
	MaxDepth = 4
	// MaxBundleBytes caps the stored bodies of the root and its closure together.
	MaxBundleBytes = 2 << 20
)

// Helper is one function of a bundle closure.
type Helper struct {
	Key          contract.IntentKey
	Contract     contract.Contract
	Version      int      // rendering version
	Body         string   // stored body (package main)
	ContentHash  string   // sha256 hex of Body
	BehaviorHash string   // the rendering's behavior hash
	Pin          string   // the bundle version stored in the parent's edge
	Requires     []string // intent hashes of its direct helpers
	Direct       bool     // pinned by the root
}

func short(hash string) string {
	if len(hash) > 12 {
		return hash[:12]
	}
	return hash
}

func contentHashOf(body string) string {
	sum := sha256.Sum256([]byte(body))
	return hex.EncodeToString(sum[:])
}

// CheckClosure verifies a root and its closure and returns the root's bundle version: every body hashes to its
// ContentHash; every helper's BundleVersionOf over its Requires (hash and version pairs) equals its Pin; the root's hash is not in the
// closure; no function or requirement appears twice; every Requires resolves; every helper is reachable from the root; no path is
// longer than MaxDepth; the caps hold. direct holds the intent hashes the root pins, and they are exactly the helpers
// marked Direct. Errors name the first problem by 12 hex; helpers, direct and each Requires are checked in hash order.
func CheckClosure(rootHash, rootBody, rootContentHash string, direct []string, helpers []Helper) (string, error) {
	if !contentHashRE.MatchString(rootHash) {
		return "", errors.New("root intent hash must be 64 lowercase hex characters")
	}
	if contentHashOf(rootBody) != rootContentHash {
		return "", fmt.Errorf("root %s content hash does not match its body", short(rootHash))
	}
	if len(direct) > MaxDirectHelpers {
		return "", fmt.Errorf("root has more than %d direct helpers", MaxDirectHelpers)
	}
	if len(helpers) > MaxClosure {
		return "", fmt.Errorf("bundle has more than %d helper functions", MaxClosure)
	}
	// Sorted copies, so the first error reported does not depend on the caller's order.
	helpers = append([]Helper(nil), helpers...)
	sort.Slice(helpers, func(i, j int) bool { return helpers[i].Key.Hash < helpers[j].Key.Hash })
	direct = append([]string(nil), direct...)
	sort.Strings(direct)
	byHash := make(map[string]*Helper, len(helpers))
	total := len(rootBody)
	for i := range helpers {
		h := &helpers[i]
		switch {
		case !contentHashRE.MatchString(h.Key.Hash):
			return "", fmt.Errorf("helper %d has a malformed intent hash", i)
		case h.Key.Hash == rootHash:
			return "", errors.New("helper cycle: the root function is reachable from its helpers")
		case byHash[h.Key.Hash] != nil:
			return "", fmt.Errorf("helper %s appears twice", short(h.Key.Hash))
		case contentHashOf(h.Body) != h.ContentHash:
			return "", fmt.Errorf("helper %s content hash does not match its body", short(h.Key.Hash))
		}
		byHash[h.Key.Hash] = h
		total += len(h.Body)
	}
	if total > MaxBundleBytes {
		return "", errors.New("bundle bodies over 2 MiB")
	}
	isDirect := make(map[string]bool, len(direct))
	for _, d := range direct {
		switch {
		case d == rootHash:
			return "", errors.New("a function cannot be its own helper")
		case isDirect[d]:
			return "", fmt.Errorf("direct helper %s is repeated", short(d))
		case byHash[d] == nil:
			return "", fmt.Errorf("direct helper %s is not part of the closure", short(d))
		}
		isDirect[d] = true
	}
	for i := range helpers {
		if helpers[i].Direct != isDirect[helpers[i].Key.Hash] {
			return "", fmt.Errorf("helper %s does not match the direct helpers of the root", short(helpers[i].Key.Hash))
		}
	}
	const (
		visiting = 1
		done     = 2
	)
	state := map[string]int{}
	versions := map[string]string{}
	height := map[string]int{}
	var visit func(h *Helper) error
	visit = func(h *Helper) error {
		state[h.Key.Hash] = visiting
		var vs []BundleDep
		tall := 0
		reqs := append([]string(nil), h.Requires...)
		sort.Strings(reqs)
		for i, r := range reqs {
			if i > 0 && r == reqs[i-1] {
				return fmt.Errorf("helper %s: requirement %s is repeated", short(h.Key.Hash), short(r))
			}
			if r == rootHash {
				return errors.New("helper cycle: the root function is reachable from its helpers")
			}
			c := byHash[r]
			if c == nil {
				return fmt.Errorf("helper %s requires %s, which is not part of the closure", short(h.Key.Hash), short(r))
			}
			switch state[r] {
			case visiting:
				return fmt.Errorf("helper cycle through %s", short(r))
			case 0:
				if err := visit(c); err != nil {
					return err
				}
			}
			vs = append(vs, BundleDep{Hash: r, Version: versions[r]})
			tall = max(tall, height[r])
		}
		v, err := BundleVersionOf(h.ContentHash, vs)
		if err != nil {
			return fmt.Errorf("helper %s: %w", short(h.Key.Hash), err)
		}
		if v != h.Pin {
			return fmt.Errorf("helper %s pin does not match its closure", short(h.Key.Hash))
		}
		versions[h.Key.Hash], height[h.Key.Hash], state[h.Key.Hash] = v, tall+1, done
		return nil
	}
	var rootDeps []BundleDep
	for _, d := range direct {
		if state[d] == 0 {
			if err := visit(byHash[d]); err != nil {
				return "", err
			}
		}
		if height[d] > MaxDepth {
			return "", fmt.Errorf("bundle too deep (max %d)", MaxDepth)
		}
		rootDeps = append(rootDeps, BundleDep{Hash: d, Version: versions[d]})
	}
	for i := range helpers {
		if state[helpers[i].Key.Hash] != done {
			return "", fmt.Errorf("helper %s is not reachable from the root", short(helpers[i].Key.Hash))
		}
	}
	return BundleVersionOf(rootContentHash, rootDeps)
}
