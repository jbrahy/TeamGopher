package gate

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestTrailMarshalShape(t *testing.T) {
	ff, e := 2, "timeout"
	bv, bb := "bv1-"+strings.Repeat("a", 64), 812
	tr := Trail{
		ID: 4711, RequestID: "0123456789abcdef", Key: "text/words/count@3f0c1d2e4b5a", KeyHash: strings.Repeat("b", 64),
		Embedding: "used",
		Candidates: []TrailCandidate{
			{Key: "k1", FoundBy: "exact", Rank: 0, Served: true, TypeGate: "pass", Prefilter: "skipped",
				VectorGate: VectorGate{Status: "pass", Passed: 3, Total: 3, MS: 412}, BundleVersion: &bv, BodyBytes: &bb},
			{Key: "k2", FoundBy: "embedding", Rank: 1, Served: true, TypeGate: "pass", Prefilter: "skipped",
				VectorGate: VectorGate{Status: "fail", Passed: 2, Total: 3, FirstFailed: &ff, Error: &e}},
		},
		Verdict: Verdict{Result: "miss", Reason: ptr("all_failed")},
		MS:      1830,
	}
	b, err := tr.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"id", "request_id", "key", "key_hash", "pinned", "embedding", "candidates", "cross_check", "verdict", "ms"} {
		if _, ok := m[k]; !ok {
			t.Errorf("missing %q in %s", k, b)
		}
	}
	if m["pinned"] != nil || m["cross_check"] != nil {
		t.Fatalf("pinned and cross_check must be null: %s", b)
	}
	c1 := m["candidates"].([]any)[1].(map[string]any)
	for _, k := range []string{"key", "found_by", "rank", "served", "type_gate", "prefilter", "vector_gate", "bundle_version", "body_bytes"} {
		if _, ok := c1[k]; !ok {
			t.Errorf("candidate missing %q", k)
		}
	}
	if c1["bundle_version"] != nil || c1["body_bytes"] != nil {
		t.Fatalf("unset bundle fields must be null: %s", b)
	}
	g := c1["vector_gate"].(map[string]any)
	for _, k := range []string{"status", "passed", "total", "first_failed", "error", "ms"} {
		if _, ok := g[k]; !ok {
			t.Errorf("vector_gate missing %q", k)
		}
	}
	v := m["verdict"].(map[string]any)
	for _, k := range []string{"result", "reason", "chosen", "rule"} {
		if _, ok := v[k]; !ok {
			t.Errorf("verdict missing %q", k)
		}
	}
	cc := CrossCheck{Generator: GeneratorName, Seed: "0011223344556677", Inputs: 200, Candidates: []string{"a", "b"}, Status: "agree"}
	b, err = json.Marshal(cc)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"generator":"gen/v1","seed":"0011223344556677","inputs":200,"candidates":["a","b"],"status":"agree","first_disagreement":null,"error":null}`
	if string(b) != want {
		t.Fatalf("cross-check %s, want %s", b, want)
	}
	p, _ := json.Marshal(TrailPin{ID: "x", Version: "y", Resolved: true})
	if string(p) != `{"id":"x","version":"y","resolved":true}` {
		t.Fatalf("pinned %s", p)
	}
}

func TestTrailMarshalNilCandidatesIsArray(t *testing.T) {
	b, err := (Trail{}).Marshal()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `"candidates":[]`) {
		t.Fatalf("%s", b)
	}
}

func TestTrailMarshalCap(t *testing.T) {
	tr := Trail{Key: strings.Repeat("k", MaxTrailBytes)}
	if _, err := tr.Marshal(); err == nil {
		t.Fatal("trail over 64 KiB marshalled")
	}
}

func ptr(s string) *string { return &s }
