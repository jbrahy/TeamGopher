package gate

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/TeamGopher/burrow/vector"
)

// The sizes are what Postgres 16 printed for octet_length(x::jsonb::text) (server/gate_caps_test.go checks the same
// against the database for generated samples).
func TestStoredSizeMatchesJSONB(t *testing.T) {
	for raw, want := range map[string]int{
		`[1e308]`: 311,
		`[1.50e2, 1.5e-3, -0, 0.10, 1E+2, -1.0e-1, 0e5, 0.0e-3, 1.23e1]`: len(`[150, 0.0015, 0, 0.10, 100, -0.10, 0, 0.0000, 12.3]`),
		`{"a":[1,{"b":"x"}],"c":"é<\n\u0001"}`:                           len(`{"a": [1, {"b": "x"}], "c": "é<\n\u0001"}`),
		`[-0.0, -0e-2, 100e-2, 1.0e+1, 7E-1, -7.25E-10]`:                 len(`[0.0, 0.00, 1.00, 10, 0.7, -0.000000000725]`),
		`["\u007f\u001f\/\\\""]`:                                         len("[\"\x7f\\u001f/\\\\\\\"\"]"),
		`["😀"]`:                                                          len(`["😀"]`),
		` [ ] `:                                                          2,
		`{}`:                                                             2,
		`[true,false,null,"",{}]`:                                        len(`[true, false, null, "", {}]`),
	} {
		got, err := StoredSize([]byte(raw))
		if err != nil || got != want {
			t.Errorf("%s: got %d %v, want %d", raw, got, err, want)
		}
	}
}

func TestStoredSizeRefuses(t *testing.T) {
	for raw, want := range map[string]string{
		`["\u0000"]`:               "NUL",
		`["\ud800"]`:               "surrogate",
		`["\udfff"]`:               "surrogate",
		`["\ud800\ud800"]`:         "surrogate",
		`["\ud800\n"]`:             "surrogate",
		`{"\ud800":1}`:             "surrogate",
		"[\"\xff\"]":               "UTF-8",
		`[1e-16384]`:               "number",
		`[1e1024]`:                 "number",
		`[0e-5000]`:                "number",
		`[1e99999]`:                "number",
		`[1e99999999999999999999]`: "number",
	} {
		if _, err := StoredSize([]byte(raw)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: err %v, want it to name %q", raw, err, want)
		}
	}
	// the largest and smallest float64 magnitudes fit
	for _, raw := range []string{`[1.7976931348623157e308]`, `[-4.9e-324]`, `[1e1023]`, `[0e-1022]`} {
		if _, err := StoredSize([]byte(raw)); err != nil {
			t.Errorf("%s: %v", raw, err)
		}
	}
}

// A pin id path is an intent path and has the same cap.
func TestParsePinPathCap(t *testing.T) {
	hash := strings.Repeat("a", 64)
	ver := "bv1-" + strings.Repeat("b", 64)
	path := func(n int) string { return "a/" + strings.Repeat("b", n-2) }
	if _, err := ParsePin(path(MaxIntentPathBytes)+"@"+hash, ver); err != nil {
		t.Fatalf("at the cap: %v", err)
	}
	_, err := ParsePin(path(MaxIntentPathBytes+1)+"@"+hash, ver)
	if !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "pin id path is 513 bytes") {
		t.Fatalf("over the cap: %v", err)
	}
}

// CheckContract caps the intent path and the stored contract; the engine applies it whatever the caller checked.
func TestCheckContractCaps(t *testing.T) {
	c := testContract()
	c.Object = "P.Range"
	k, _ := c.Key()
	c.Object = "P" + strings.Repeat("a", MaxIntentPathBytes-len(k.Path)) + ".Range"
	if err := CheckContract(c); err != nil {
		t.Fatalf("path at the cap: %v", err)
	}
	c.Object = "Pa" + c.Object[1:]
	if err := CheckContract(c); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "intent path") {
		t.Fatalf("path over the cap: %v", err)
	}
	_, err := engine(failSource{t}, newScript()).Lookup(context.Background(),
		Request{Contract: c, Vectors: request(t, testContract(), okVectors()).Vectors})
	if !errors.Is(err, ErrInvalid) {
		t.Fatalf("engine: %v", err)
	}
	c = testContract()
	c.Traits = []string{strings.Repeat("t", MaxContractBytes)}
	if err := CheckContract(c); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "as stored json") {
		t.Fatalf("big contract: %v", err)
	}
}

// The engine refuses vectors the trail cannot store even when they did not come through PrepareVectors.
func TestLookupRejectsUnstorableVectors(t *testing.T) {
	c := words("Text.Words")
	req := request(t, c, wordVectors)
	req.Vectors = append(vector.Suite{}, req.Vectors...)
	req.Vectors[0].Input = []json.RawMessage{json.RawMessage(`"\ud800"`)}
	_, err := engine(failSource{t}, newScript()).Lookup(context.Background(), req)
	if !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "surrogate") {
		t.Fatalf("err %v", err)
	}
}

// M4: everything a request controls in a trail (its own key, the pin) is capped, so a trail built from a request at
// every cap, with four candidates whose keys are as long and every optional field set, stays under MaxTrailBytes. A
// trail over the cap can then only come from catalog keys longer than a request may carry; that stays an engine
// error (502), not a request error.
func TestTrailFitsWithRequestAtEveryCap(t *testing.T) {
	path := "a/" + strings.Repeat("b", MaxIntentPathBytes-2)
	hash := strings.Repeat("c", 64)
	key := path + "@" + hash[:12]
	ver := "bv1-" + strings.Repeat("d", 64)
	n, first, errText := 1<<20, 63, "harness"
	reason, rule := "ambiguous", "smallest_bundle"
	tr := Trail{ID: 1 << 62, RequestID: strings.Repeat("e", 16), Key: key, KeyHash: hash,
		Pinned: &TrailPin{ID: path + "@" + hash, Version: ver, Resolved: true}, Embedding: "unavailable",
		CrossCheck: &CrossCheck{Generator: "gen/v1", Seed: strings.Repeat("f", 64), Inputs: 1 << 20,
			Candidates: []string{key, key, key, key}, Status: "disagree", FirstDisagreement: &first, Error: &errText},
		Verdict: Verdict{Result: "hit", Reason: &reason, Chosen: &key, Rule: &rule}, MS: 1 << 40}
	for range 4 {
		tr.Candidates = append(tr.Candidates, TrailCandidate{Key: key, FoundBy: "embedding", Rank: 3, Served: true,
			TypeGate: "signature", Prefilter: "error", VectorGate: VectorGate{Status: "error", Passed: MaxVectors,
				Total: MaxVectors, FirstFailed: &first, Error: &errText, MS: 1 << 40}, BundleVersion: &ver, BodyBytes: &n})
	}
	b, err := tr.Marshal()
	if err != nil || len(b) > MaxTrailBytes/4 {
		t.Fatalf("%d bytes, %v", len(b), err)
	}
}
