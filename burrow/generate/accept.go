package generate

import (
	"encoding/json"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/TeamGopher/burrow/contract"
	"github.com/TeamGopher/burrow/vector"
	"github.com/TeamGopher/burrow/verify"
)

const maxNameBytes = 64

// MinVectors is the fewest accepted vectors a model-proposed suite may have.
const MinVectors = 3

// Stats counts what Accept did with a proposed suite. Every proposed vector is
// counted once in Accepted or in one drop counter, except that a vector removed
// later by a conflict is counted in Conflicting and not in Accepted.
type Stats struct {
	Proposed, Accepted, Invalid, Oversize, DuplicateName, DuplicateInput, Conflicting int
	SuiteRule                                                                         bool
	// Floor is how many otherwise-acceptable vectors were dropped because the
	// suite failed the proposer floor (MinVectors, one success vector).
	Floor int
}

type keyState struct {
	expect   string
	index    int // position in kept, valid while !poisoned
	poisoned bool
}

// Accept filters untrusted proposed vectors, in order, against the contract:
// invalid names, oversize, vectors that fail Vector.Validate, repeated names,
// repeated inputs (the later one is dropped) and contradictions (same input,
// different expectation: both sides are dropped, as is any later vector with
// that input). If anything is left and the suite breaks Suite.Validate (in
// practice the contract lists failures and none survived), the result is empty
// and SuiteRule is true. A model-proposed suite also needs at least MinVectors
// vectors and at least one success vector (one expecting an output); otherwise
// the result is empty and Floor counts the vectors it would have kept.
func Accept(c contract.Contract, proposed vector.Suite) (vector.Suite, Stats) {
	st := Stats{Proposed: len(proposed)}
	kept := make([]*vector.Vector, 0, len(proposed))
	names := map[string]bool{}
	keys := map[string]*keyState{}
	for i := range proposed {
		v := proposed[i]
		if !goodName(v.Name) {
			st.Invalid++
			continue
		}
		if b, err := json.Marshal(v); err != nil {
			st.Invalid++
			continue
		} else if len(b) > maxVectorBytes {
			st.Oversize++
			continue
		}
		if v.Validate(c) != nil {
			st.Invalid++
			continue
		}
		if names[v.Name] {
			st.DuplicateName++
			continue
		}
		names[v.Name] = true
		key, expect, ok := vectorKey(v)
		if !ok {
			st.Invalid++
			continue
		}
		ks := keys[key]
		switch {
		case ks == nil:
			keys[key] = &keyState{expect: expect, index: len(kept)}
			kept = append(kept, &v)
		case ks.poisoned:
			st.Conflicting++
		case ks.expect == expect:
			st.DuplicateInput++
		default:
			kept[ks.index] = nil
			ks.poisoned = true
			st.Conflicting += 2
		}
	}
	var out vector.Suite
	for _, v := range kept {
		if v != nil {
			out = append(out, *v)
		}
	}
	if len(out) > 0 && out.Validate(c) != nil {
		st.SuiteRule = true
		return nil, st
	}
	if len(out) > 0 && (len(out) < MinVectors || !hasSuccess(out)) {
		st.Floor = len(out)
		return nil, st
	}
	st.Accepted = len(out)
	return out, st
}

// goodName: non-blank after trimming, at most 64 bytes, valid UTF-8, no control character.
func goodName(n string) bool {
	if strings.TrimSpace(n) == "" || len(n) > maxNameBytes || !utf8.ValidString(n) {
		return false
	}
	return !strings.ContainsFunc(n, unicode.IsControl)
}

// vectorKey is the canonical form of the inputs in order and of the expectation.
func vectorKey(v vector.Vector) (key, expect string, ok bool) {
	var kb strings.Builder
	for _, raw := range v.Input {
		s, err := verify.Canonical(raw)
		if err != nil {
			return "", "", false
		}
		kb.WriteString(s)
		kb.WriteByte(0)
	}
	if v.Expect.Failure != "" {
		return kb.String(), "f:" + v.Expect.Failure, true
	}
	var eb strings.Builder
	eb.WriteString("o:")
	for _, raw := range v.Expect.Output {
		s, err := verify.Canonical(raw)
		if err != nil {
			return "", "", false
		}
		eb.WriteString(s)
		eb.WriteByte(0)
	}
	return kb.String(), eb.String(), true
}

func hasSuccess(s vector.Suite) bool {
	for _, v := range s {
		if v.Expect.Failure == "" {
			return true
		}
	}
	return false
}
