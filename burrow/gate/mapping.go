package gate

import (
	"encoding/json"
	"sort"
	"strings"

	"github.com/TeamGopher/burrow/contract"
	"github.com/TeamGopher/burrow/vector"
)

// Mapping maps a candidate's stored positions to the requester's positions:
// Input[i] is the requester input index for stored input i, and Output[i] the
// requester output index that stored output i corresponds to. Failure maps a requester failure name, lowercased and
// trimmed, to the stored contract's spelling of it.
type Mapping struct {
	Input, Output []int
	Failure       map[string]string
}

// TypeGate returns "pass" with the mapping, or one of "signature", "effects", "failures", "params".
// want is the requester's contract and cand the stored one. The mapping never decides acceptance (the vector gate
// judges the mapped call); it decides whether a candidate can be tried and how to call it.
func TypeGate(want, cand contract.Contract) (string, Mapping) {
	if len(cand.Effects) > 0 {
		return "effects", Mapping{}
	}
	wIn, ok1 := inputTypes(want)
	cIn, ok2 := inputTypes(cand)
	wOut, ok3 := outputTypes(want)
	cOut, ok4 := outputTypes(cand)
	if !ok1 || !ok2 || !ok3 || !ok4 || !sameMultiset(wIn, cIn) || !sameMultiset(wOut, cOut) {
		return "signature", Mapping{}
	}
	if !sameMultiset(failureSet(want), failureSet(cand)) {
		return "failures", Mapping{}
	}
	in, ok := mapInputs(want, cand, wIn, cIn)
	if !ok {
		return "params", Mapping{}
	}
	out, ok := mapOutputs(wOut, cOut)
	if !ok || !isPermutation(in) || !isPermutation(out) {
		return "params", Mapping{}
	}
	fail := map[string]string{}
	for _, f := range cand.Failures {
		n := normFailure(f)
		if _, dup := fail[n]; !dup {
			fail[n] = f
		}
	}
	return "pass", Mapping{Input: in, Output: out, Failure: fail}
}

// isPermutation reports whether m maps onto every index 0..len(m)-1 exactly once.
func isPermutation(m []int) bool {
	seen := make([]bool, len(m))
	for _, j := range m {
		if j < 0 || j >= len(m) || seen[j] {
			return false
		}
		seen[j] = true
	}
	return true
}

func inputTypes(c contract.Contract) ([]string, bool) {
	out := make([]string, len(c.Inputs))
	for i, in := range c.Inputs {
		t, err := contract.ParseType(in.Type)
		if err != nil {
			return nil, false
		}
		out[i] = t.String()
	}
	return out, true
}

func outputTypes(c contract.Contract) ([]string, bool) {
	out := make([]string, len(c.Outputs))
	for i, o := range c.Outputs {
		t, err := contract.ParseType(o)
		if err != nil {
			return nil, false
		}
		out[i] = t.String()
	}
	return out, true
}

func sameMultiset(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	x := append([]string(nil), a...)
	y := append([]string(nil), b...)
	sort.Strings(x)
	sort.Strings(y)
	for i := range x {
		if x[i] != y[i] {
			return false
		}
	}
	return true
}

// failureSet returns the sorted distinct failure names, lowercased and trimmed as Canonical normalizes them.
func failureSet(c contract.Contract) []string {
	seen := map[string]bool{}
	var out []string
	for _, f := range c.Failures {
		n := normFailure(f)
		if !seen[n] {
			seen[n] = true
			out = append(out, n)
		}
	}
	sort.Strings(out)
	return out
}

func normFailure(f string) string { return strings.ToLower(strings.TrimSpace(f)) }

func mapInputs(want, cand contract.Contract, wTypes, cTypes []string) ([]int, bool) {
	byName := map[string]int{}
	for j, in := range want.Inputs {
		byName[strings.ToLower(in.Name)] = j
	}
	namesEqual := len(want.Inputs) == len(cand.Inputs)
	if namesEqual {
		for _, in := range cand.Inputs {
			if _, ok := byName[strings.ToLower(in.Name)]; !ok {
				namesEqual = false
				break
			}
		}
	}
	m := make([]int, len(cand.Inputs))
	if namesEqual {
		for i, in := range cand.Inputs {
			j := byName[strings.ToLower(in.Name)]
			if wTypes[j] != cTypes[i] {
				return nil, false
			}
			m[i] = j
		}
		return m, true
	}
	same := true
	for i := range cTypes {
		if wTypes[i] != cTypes[i] {
			same = false
			break
		}
	}
	if same {
		for i := range m {
			m[i] = i
		}
		return m, true
	}
	return byDistinctType(wTypes, cTypes)
}

func mapOutputs(wTypes, cTypes []string) ([]int, bool) {
	same := true
	for i := range cTypes {
		if wTypes[i] != cTypes[i] {
			same = false
			break
		}
	}
	if same {
		m := make([]int, len(cTypes))
		for i := range m {
			m[i] = i
		}
		return m, true
	}
	return byDistinctType(wTypes, cTypes)
}

// byDistinctType maps stored position i to the requester position with the same type; every type must be distinct
// on both sides (the callers have already checked the multisets are equal).
func byDistinctType(wTypes, cTypes []string) ([]int, bool) {
	pos := map[string]int{}
	for j, t := range wTypes {
		if _, dup := pos[t]; dup {
			return nil, false
		}
		pos[t] = j
	}
	m := make([]int, len(cTypes))
	seen := map[string]bool{}
	for i, t := range cTypes {
		j, ok := pos[t]
		if !ok || seen[t] {
			return nil, false
		}
		seen[t] = true
		m[i] = j
	}
	return m, true
}

// MapSuite rewrites a requester suite into stored order (inputs and expected outputs permuted, failure names respelled as the stored contract spells them; vector names kept). The
// suite must already be valid for the requester's contract and m must come from TypeGate for the same contracts.
// The result shares no slices with s.
func MapSuite(s vector.Suite, m Mapping) vector.Suite {
	out := make(vector.Suite, len(s))
	for k, v := range s {
		nv := vector.Vector{Name: v.Name, Category: v.Category, Expect: vector.Expect{Failure: v.Expect.Failure}}
		if v.Expect.Failure != "" {
			if stored, ok := m.Failure[normFailure(v.Expect.Failure)]; ok {
				nv.Expect.Failure = stored
			}
		}
		nv.Input = make([]json.RawMessage, len(m.Input))
		for i, j := range m.Input {
			nv.Input[i] = append(json.RawMessage(nil), v.Input[j]...)
		}
		if len(v.Expect.Output) > 0 {
			nv.Expect.Output = make([]json.RawMessage, len(m.Output))
			for i, j := range m.Output {
				nv.Expect.Output[i] = append(json.RawMessage(nil), v.Expect.Output[j]...)
			}
		}
		out[k] = nv
	}
	return out
}
