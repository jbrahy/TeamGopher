package main

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/TeamGopher/burrow/catalog"
)

const verdictListLimit = 50

type verdictsOpts struct {
	clear    bool
	verifier string
}

// parseVerdictsArgs reads the flags after "verdicts". Each flag may appear
// once, in any order, and --verifier needs a valid verifier name.
func parseVerdictsArgs(args []string) (verdictsOpts, bool) {
	var o verdictsOpts
	seenVerifier := false
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--clear":
			if o.clear {
				return verdictsOpts{}, false
			}
			o.clear = true
		case "--verifier":
			if seenVerifier || i+1 >= len(args) || catalog.ValidateVerifierName(args[i+1]) != nil {
				return verdictsOpts{}, false
			}
			seenVerifier = true
			i++
			o.verifier = args[i]
		default:
			return verdictsOpts{}, false
		}
	}
	return o, true
}

// verdictsOutput lists stored verdicts, or clears them with opts.clear. It
// prints stored reasons only, never contract text.
func verdictsOutput(ctx context.Context, st *catalog.Store, opts verdictsOpts) (string, error) {
	if opts.clear {
		n, err := st.ClearVerdicts(ctx, opts.verifier)
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("cleared %d\n", n), nil
	}
	vs, err := st.Verdicts(ctx, opts.verifier, verdictListLimit)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	for _, v := range vs {
		verdict := "nomatch"
		if v.Matched {
			verdict = "match"
		}
		fmt.Fprintf(&b, "%s %s %s %s %s %s\n",
			verdictKey("want", v.WantPath, v.WantHash), verdictKey("candidate", v.CandidatePath, v.CandidateHash),
			v.Verifier, verdict, catalog.CleanReason(v.Reason), v.Created.UTC().Format(time.RFC3339))
	}
	return b.String(), nil
}

// verdictKey is path@12hex when the function is stored, else label:12hex.
func verdictKey(label, path, hash string) string {
	if len(hash) > 12 {
		hash = hash[:12]
	}
	if path == "" {
		return label + ":" + hash
	}
	return path + "@" + hash
}
