package conformance

import (
	"encoding/json"

	"github.com/TeamGopher/burrow/contract"
	"github.com/TeamGopher/burrow/vector"
)

// hmacKey is the live key of the shipped hmac example.
const hmacKey = "hmac/signature/validate@bc103e9a75b9"

// missingKey is well formed and names no function.
const missingKey = "burrowconformance/missing/probe@000000000000"

const zeroID = "00000000000000000000000000000000"

const probeTrait = "conformance probe not for reuse"

func params(nt ...string) []contract.Param {
	var out []contract.Param
	for i := 0; i+1 < len(nt); i += 2 {
		out = append(out, contract.Param{Name: nt[i], Type: nt[i+1]})
	}
	return out
}

// hmacContract is examples/hmac/contract.json.
func hmacContract() contract.Contract {
	return contract.Contract{
		Verb: "Verify", Object: "HMAC.Signature",
		Inputs:  params("key", "bytes", "message", "bytes", "signature", "bytes"),
		Outputs: []string{"bool"}, Effects: []string{}, Traits: []string{"constant time", "sha256"},
		Failures: []string{"invalid_input"},
	}
}

// hmacPermuted is the hmac contract with its inputs in the order signature, key, message.
func hmacPermuted() contract.Contract {
	c := hmacContract()
	c.Inputs = params("signature", "bytes", "key", "bytes", "message", "bytes")
	return c
}

// missContract fails the verifier's local pre-check against every stored function, so a lookup of it makes no model
// call (it still costs one embedder call).
func missContract() contract.Contract {
	return contract.Contract{
		Verb: "Probe", Object: "BurrowConformance.Miss",
		Inputs:  params("a", "map<string,list<optional<float64>>>", "b", "map<string,list<optional<float64>>>"),
		Outputs: []string{"optional<bytes>"}, Effects: []string{}, Traits: []string{}, Failures: []string{},
	}
}

func storeProbeContract() contract.Contract {
	return contract.Contract{
		Verb: "Count", Object: "BurrowConformance.StoreProbe",
		Inputs:  params("flags", "list<bool>"),
		Outputs: []string{"int64"}, Effects: []string{}, Traits: []string{probeTrait}, Failures: []string{},
	}
}

func generateProbeContract() contract.Contract {
	return contract.Contract{
		Verb: "Sum", Object: "BurrowConformance.GenerateProbe",
		Inputs:  params("values", "list<int64>"),
		Outputs: []string{"int64"}, Effects: []string{}, Traits: []string{probeTrait}, Failures: []string{},
	}
}

func raws(vals ...string) []json.RawMessage {
	out := make([]json.RawMessage, len(vals))
	for i, v := range vals {
		out[i] = json.RawMessage(v)
	}
	return out
}

func vec(name, category, input, output string) vector.Vector {
	return vector.Vector{Name: name, Category: category, Input: raws(input), Expect: vector.Expect{Output: raws(output)}}
}

func storeProbeVectors() vector.Suite {
	return vector.Suite{
		vec("no flags", "edge", `[]`, `0`),
		vec("two of three", "happy", `[true,false,true]`, `2`),
		vec("one false", "happy", `[false]`, `0`),
		vec("all true", "happy", `[true,true,true,true]`, `4`),
	}
}

// storeProbeVectorsChanged differs from storeProbeVectors in one expected value.
func storeProbeVectorsChanged() vector.Suite {
	s := storeProbeVectors()
	s[1] = vec("two of three", "happy", `[true,false,true]`, `3`)
	return s
}

func generateProbeVectors() vector.Suite {
	return vector.Suite{
		vec("one two three", "happy", `[1,2,3]`, `6`),
		vec("empty", "edge", `[]`, `0`),
		vec("cancel", "happy", `[-5,5]`, `0`),
		vec("single", "happy", `[7]`, `7`),
		vec("large cancel", "edge", `[9007199254740991,-9007199254740991]`, `0`),
	}
}

// storeProbeBody counts the true values. Field names come from gocode.GeneratedConventions for the contract.
const storeProbeBody = `package main

func Run(in In) (Out, error) {
	var n int64
	for _, f := range in.Flags {
		if f {
			n++
		}
	}
	return Out{R0: n}, nil
}
`

// storeProbeBadBody does not compile.
const storeProbeBadBody = `package main

func Run(in In) (Out, error) {
	return Out{R0: notDefined}, nil
}
`

// generateProbeBody is used only by the operator fallback in Task 8; the suite never sends it.
const generateProbeBody = `package main

func Run(in In) (Out, error) {
	var s int64
	for _, v := range in.Values {
		s += v
	}
	return Out{R0: s}, nil
}
`

// stringForListBool has a string where the contract wants list<bool>.
func stringForListBool() vector.Suite {
	return vector.Suite{vec("bad input", "happy", `"not a list"`, `0`)}
}
