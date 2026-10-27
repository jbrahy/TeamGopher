package gate

import (
	"strings"

	"github.com/TeamGopher/burrow/contract"
)

// UnobservableNote is the trail note of a lookup for an unobservable contract.
const UnobservableNote = "unobservable_output: only the exact key is considered"

// UnobservablePinnedNote is the trail note of a PINNED lookup for an unobservable contract: the pin is an explicit
// choice and is considered whatever its intent, but the vectors cannot tell it from any same-signature function.
const UnobservablePinnedNote = "unobservable_output: a pin is an explicit choice and is not limited to the exact key"

// Unobservable reports whether nothing a run can return or fail with is visible to the contract: it has at least one
// output, every output type has exactly one value (the empty record record{}, alone or only as fields of records), and
// it declares no failure. Any function with the same signature passes every vector of such a contract, so the vectors
// cannot tell two functions apart; the gate therefore never takes a nominated candidate for it, only the exact key
// (and a pin, which names its candidate). A contract with no outputs is not counted: that is unchanged behavior.
func Unobservable(c contract.Contract) bool {
	if len(c.Outputs) == 0 {
		return false
	}
	for _, f := range c.Failures {
		if strings.TrimSpace(f) != "" {
			return false
		}
	}
	for _, o := range c.Outputs {
		t, err := contract.ParseType(o)
		if err != nil || !singleValued(t) {
			return false
		}
	}
	return true
}

// singleValued reports whether t has exactly one value: a record whose fields all do (record{} has no fields).
func singleValued(t contract.Type) bool {
	if t.Kind != contract.KindRecord {
		return false
	}
	for _, f := range t.Fields {
		if !singleValued(f.Type) {
			return false
		}
	}
	return true
}
