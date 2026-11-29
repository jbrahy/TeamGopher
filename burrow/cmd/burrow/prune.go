package main

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/TeamGopher/burrow/catalog"
)

const (
	defaultKeep = 5
	// minTrailDays and maxTrailDays bound "prune --trails --older-than"; catalog.PruneTrails refuses under 30 days too.
	minTrailDays = 30
	maxTrailDays = 36500
)

type pruneOpts struct {
	key  string
	keep int
	// trails selects "prune --trails --older-than <olderThan days>".
	trails    bool
	olderThan int
}

// parsePruneArgs reads the arguments after "prune": an optional key and an
// optional --keep N with N a positive decimal integer, or --trails with
// --older-than D, D a decimal integer from 30 to 36500. Each may appear once,
// in any order.
func parsePruneArgs(args []string) (pruneOpts, bool) {
	o := pruneOpts{keep: defaultKeep}
	seenKeep := false
	for i := 0; i < len(args); i++ {
		switch a := args[i]; {
		case a == "--trails":
			if o.trails {
				return pruneOpts{}, false
			}
			o.trails = true
		case a == "--older-than":
			if o.olderThan != 0 || i+1 >= len(args) {
				return pruneOpts{}, false
			}
			n, err := strconv.Atoi(args[i+1])
			if err != nil || n < minTrailDays || n > maxTrailDays || strconv.Itoa(n) != args[i+1] {
				return pruneOpts{}, false
			}
			i++
			o.olderThan = n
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
	if o.trails || o.olderThan != 0 {
		return o, o.trails && o.olderThan != 0 && !seenKeep && o.key == ""
	}
	return o, true
}

// pruneTrailsOutput deletes the lookup trails older than days days.
func pruneTrailsOutput(ctx context.Context, st *catalog.Store, days int) (string, error) {
	n, err := st.PruneTrails(ctx, time.Duration(days)*24*time.Hour)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("pruned %d trails\n", n), nil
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
