package client

import (
	"encoding/json"

	"github.com/TeamGopher/burrow/contract"
	"github.com/TeamGopher/burrow/vector"
)

// wireSuite returns a copy of s in which every nil Input is empty, so the request carries "input":[] and never
// null. Every request that sends vectors must pass them through it. A nil suite stays nil.
func wireSuite(s vector.Suite) vector.Suite {
	if s == nil {
		return nil
	}
	out := make(vector.Suite, len(s))
	copy(out, s)
	for i := range out {
		if out[i].Input == nil {
			out[i].Input = []json.RawMessage{}
		}
	}
	return out
}

// wireContract returns c with nil lists turned into empty ones, so the request carries arrays and never null.
// Every request that sends a contract must pass it through it.
func wireContract(c contract.Contract) contract.Contract {
	if c.Inputs == nil {
		c.Inputs = []contract.Param{}
	}
	for _, p := range []*[]string{&c.Outputs, &c.Effects, &c.Traits, &c.Failures} {
		if *p == nil {
			*p = []string{}
		}
	}
	return c
}
