package main

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/TeamGopher/burrow/catalog"
)

const defaultKeep = 5

type pruneOpts struct {
	key  string
	keep int
}

// parsePruneArgs reads the arguments after "prune": an optional key and an
// optional --keep N with N a positive decimal integer. Each may appear once,
// in any order.
func parsePruneArgs(args []string) (pruneOpts, bool) {
	o := pruneOpts{keep: defaultKeep}
	seenKeep := false
	for i := 0; i < len(args); i++ {
		switch a := args[i]; {
		case a == "--keep":
			if seenKeep || i+1 >= len(args) {
				return pruneOpts{}, false
			}
			n, err := strconv.Atoi(args[i+1])
			if err != nil || n < 1 || strconv.Itoa(n) != args[i+1] {
				return pruneOpts{}, false
			}
			seenKeep = true
			i++
			o.keep = n
		case a == "" || strings.HasPrefix(a, "-") || o.key != "":
			return pruneOpts{}, false
		default:
			o.key = a
		}
	}
	return o, true
}

// pruneOutput deletes old candidate renderings, for the function named by
// opts.key or for every function when there is none.
func pruneOutput(ctx context.Context, st *catalog.Store, opts pruneOpts) (string, error) {
	var hash string
	if opts.key != "" {
		key, _, err := resolveKey(ctx, st, opts.key)
		if err != nil {
			return "", err
		}
		hash = key.Hash
	}
	n, err := st.PruneAllCandidates(ctx, hash, opts.keep)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("pruned %d\n", n), nil
}
