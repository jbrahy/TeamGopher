package client

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/TeamGopher/burrow/contract"
	"github.com/TeamGopher/burrow/vector"
)

// The gate answer is acted on by callers that write bundle files to disk and call the stored function, so a "hit
// that is not a hit" must be refused. Each case below breaks exactly one rule of a valid server answer.

const otherKey = "string/whitespace/trim@58ab01cd9e22"

func candidate(m map[string]any, i int) map[string]any {
	return obj(m, "trail")["candidates"].([]any)[i].(map[string]any)
}

func files(m map[string]any) []any { return obj(m, "bundle")["files"].([]any) }

// wantProtocol requires a *ProtocolError whose reason names want and no result.
func wantProtocol(t *testing.T, g *GateResult, err error, want string) {
	t.Helper()
	var pe *ProtocolError
	if !errors.As(err, &pe) || g != nil || !errors.Is(err, ErrProtocol) {
		t.Fatalf("err = %v (%T), want a protocol error", err, err)
	}
	if !strings.Contains(pe.Reason, want) {
		t.Fatalf("reason %q, want it to name %q", pe.Reason, want)
	}
}

// twoParam is a hit whose stored contract takes (n int64, text string) and returns (int64, string), asked by a
// requester whose contract takes (text string, n int64) and returns (string, int64).
func twoParam(t *testing.T, inputMap, outputMap []any) (string, contract.Contract) {
	t.Helper()
	stored := map[string]any{"verb": "Count", "object": "Text.Words",
		"inputs":  []any{map[string]any{"name": "n", "type": "int64"}, map[string]any{"name": "text", "type": "string"}},
		"outputs": []any{"int64", "string"}, "effects": []any{}, "traits": []any{}, "failures": []any{}}
	var oldID string
	var sc contract.Contract
	doc := mutateDoc(t, wireExample("lookup_hit.json"), func(m map[string]any) {
		oldID = obj(m, "bundle")["id"].(string)
		m["contract"] = stored
		b := obj(m, "bundle")
		obj(b, "root")["contract"] = stored
		raw, _ := json.Marshal(stored)
		if err := json.Unmarshal(raw, &sc); err != nil {
			t.Fatal(err)
		}
		glue, err := renderGlue(sc, "main") // the served glue follows the stored contract
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range b["files"].([]any) {
			if fm := f.(map[string]any); fm["path"] == "types.go" {
				fm["content"] = glue
			}
		}
		b["param_order"], b["input_map"], b["output_map"] = []any{"n", "text"}, inputMap, outputMap
	})
	// the stored contract has its own intent key, which the id and the key of the answer must name
	k, err := sc.Key()
	if err != nil {
		t.Fatal(err)
	}
	oldKey := oldID[:strings.LastIndexByte(oldID, '@')] + "@" + oldID[strings.LastIndexByte(oldID, '@')+1:][:12]
	doc = strings.ReplaceAll(doc, oldID, k.Path+"@"+k.Hash)
	doc = strings.ReplaceAll(doc, oldKey, k.Path+"@"+k.Hash[:12])
	req := wordsContract
	req.Inputs = []contract.Param{{Name: "text", Type: "string"}, {Name: "n", Type: "int64"}}
	req.Outputs = []string{"string", "int64"}
	return doc, req
}

func TestGateMappingTypeChecked(t *testing.T) {
	hit := wireExample("lookup_hit.json")
	// The review's scenario: the stored function takes an int64, the requester a string, and input_map [0] is a
	// permutation. Both contracts of the answer say int64.
	doc := mutateDoc(t, hit, func(m map[string]any) {
		obj(m, "contract")["inputs"].([]any)[0].(map[string]any)["type"] = "int64"
		obj(m, "bundle", "root", "contract")["inputs"].([]any)[0].(map[string]any)["type"] = "int64"
	})
	g, err := decodeGate(doc, wordsContract)
	wantProtocol(t, g, err, "input type")

	// The same answer for a requester whose input is an int64 is refused the other way round.
	req := wordsContract
	req.Inputs = []contract.Param{{Name: "text", Type: "int64"}}
	g, err = decodeGate(hit, req)
	wantProtocol(t, g, err, "input type")

	req = wordsContract
	req.Outputs = []string{"string"}
	g, err = decodeGate(hit, req)
	wantProtocol(t, g, err, "output type")

	// With two parameters of different types the maps must point at the matching requester positions.
	doc, req = twoParam(t, []any{1, 0}, []any{1, 0})
	if _, err := decodeGate(doc, req); err != nil {
		t.Fatalf("correct two-parameter maps: %v", err)
	}
	doc, req = twoParam(t, []any{0, 1}, []any{1, 0})
	g, err = decodeGate(doc, req)
	wantProtocol(t, g, err, "input type")
	doc, req = twoParam(t, []any{1, 0}, []any{0, 1})
	g, err = decodeGate(doc, req)
	wantProtocol(t, g, err, "output type")

	// output_map has one entry per stored output and the requester has as many outputs.
	g, err = decodeGate(mutateDoc(t, hit, func(m map[string]any) { obj(m, "bundle")["output_map"] = []any{} }), wordsContract)
	wantProtocol(t, g, err, "output_map")
	req = wordsContract
	req.Outputs = []string{"int64", "int64"}
	g, err = decodeGate(hit, req)
	wantProtocol(t, g, err, "output_map")
}

func TestBundleVersionFormula(t *testing.T) {
	// lookup_hit.json is pinned to gate.BundleVersion by the server's TestWireExamplesDecode, so this pins the
	// client's copy of the formula to the server's.
	var m map[string]any
	if err := json.Unmarshal([]byte(wireExample("lookup_hit.json")), &m); err != nil {
		t.Fatal(err)
	}
	b := obj(m, "bundle")
	if got := bundleVersion(obj(b, "root")["content_hash"].(string)); got != b["version"] {
		t.Fatalf("bundleVersion = %s, server wrote %s", got, b["version"])
	}
	// "bv1-" + sha256("burrow-bundle/v1\nroot go " + 64 zeros + "\n"), computed with shasum -a 256 by hand.
	if got := bundleVersion(strings.Repeat("0", 64)); got != "bv1-"+zeroVersion {
		t.Fatalf("bundleVersion(zeros) = %s", got)
	}
}

const zeroVersion = "843d11b529dd9c881651c2a64aed011d273544b1929d3e43f060266e3614b64f"

func TestGateHitCrossFields(t *testing.T) {
	hit := wireExample("lookup_hit.json")
	wrongVersion := "bv1-" + strings.Repeat("a", 64)
	cases := []struct {
		name string
		fn   func(m map[string]any)
		want string
	}{
		{"contract differs from bundle.root.contract", func(m map[string]any) { obj(m, "contract")["verb"] = "Tally" }, "bundle.root.contract"},
		{"root file content differs from rendering.body", func(m map[string]any) { obj(m, "rendering")["body"] = "package main\n" }, "rendering.body"},
		{"rendering.content_hash differs from the root", func(m map[string]any) {
			obj(m, "rendering")["content_hash"] = strings.Repeat("0", 64)
		}, "content_hash"},
		// The trail candidate carries the same wrong version, so only the formula can catch it.
		{"bundle.version is not the bv1 formula", func(m map[string]any) {
			obj(m, "bundle")["version"] = wrongVersion
			candidate(m, 0)["bundle_version"] = wrongVersion
		}, "bundle.version"},
		{"bundle.id path differs from root.key", func(m map[string]any) {
			b := obj(m, "bundle")
			b["id"] = strings.Replace(b["id"].(string), "text/words/count@", "text/words/tally@", 1)
		}, "bundle.id"},
		{"bundle.id hash does not start with the key suffix", func(m map[string]any) {
			obj(m, "bundle")["id"] = "text/words/count@" + strings.Repeat("e", 64)
		}, "bundle.id"},
		{"hit is not eligible", func(m map[string]any) { m["eligible"] = false }, "eligible"},
		{"key is not the bundle root key", func(m map[string]any) { m["key"] = otherKey }, "key"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			g, err := decodeGate(mutateDoc(t, hit, c.fn), wordsContract)
			wantProtocol(t, g, err, c.want)
		})
	}
}

func TestGateBundleFilePaths(t *testing.T) {
	hit := wireExample("lookup_hit.json")
	setPath := func(i int, p string) func(m map[string]any) {
		return func(m map[string]any) { files(m)[i].(map[string]any)["path"] = p }
	}
	cases := []struct {
		name string
		fn   func(m map[string]any)
		want string
	}{
		{"traversal", setPath(0, "../../../.ssh/authorized_keys"), "path"},
		{"subdirectory", setPath(0, "a/b.go"), "path"},
		{"backslash", setPath(1, `a\b.go`), "path"},
		{"empty", setPath(1, ""), "path"},
		{"dot", setPath(1, "."), "path"},
		{"dot dot", setPath(1, ".."), "path"},
		{"NUL", setPath(1, "x\x00.go"), "path"},
		{"newline", setPath(1, "x\n.go"), "path"},
		{"not .go", setPath(1, "types.txt"), "path"},
		{"65 bytes", setPath(1, strings.Repeat("a", 62)+".go"), "path"},
		{"duplicate", setPath(1, "body.go"), "path"},
		{"glue before root", func(m map[string]any) {
			f := files(m)
			f[0], f[1] = f[1], f[0]
		}, "files[0] is not the root"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			g, err := decodeGate(mutateDoc(t, hit, c.fn), wordsContract)
			wantProtocol(t, g, err, c.want)
		})
	}
	// A plain file is body.go or types.go, whatever its length: the server emits no other.
	g, err := decodeGate(mutateDoc(t, hit, setPath(1, strings.Repeat("a", 61)+".go")), wordsContract)
	wantProtocol(t, g, err, "path")
}

// setPass turns candidate i into a vector gate pass with the hit's bundle version.
func setPass(m map[string]any, i int) {
	c := candidate(m, i)
	c["type_gate"], c["bundle_version"], c["body_bytes"] = "pass", wordsPin, 245
	vg := c["vector_gate"].(map[string]any)
	vg["status"], vg["passed"], vg["total"], vg["first_failed"] = "pass", 3, 3, nil
}

func setStatus(m map[string]any, i int, status string) {
	c := candidate(m, i)
	c["bundle_version"], c["body_bytes"] = nil, nil
	c["vector_gate"].(map[string]any)["status"] = status
}

func missWith(reason string, fn func(m map[string]any)) func(m map[string]any) {
	return func(m map[string]any) {
		m["reason"] = reason
		obj(m, "trail", "verdict")["reason"] = reason
		m["eligible"] = reason != "not_eligible"
		if fn != nil {
			fn(m)
		}
	}
}

func TestGateHitAgreesWithTrail(t *testing.T) {
	hit := wireExample("lookup_hit.json")
	cases := []struct {
		name string
		fn   func(m map[string]any)
	}{
		{"chosen candidate failed", func(m map[string]any) {
			setStatus(m, 0, "fail")
			candidate(m, 0)["vector_gate"].(map[string]any)["first_failed"] = 0
		}},
		{"chosen is another key", func(m map[string]any) { obj(m, "trail", "verdict")["chosen"] = otherKey }},
		{"candidate bundle_version differs", func(m map[string]any) {
			candidate(m, 0)["bundle_version"] = "bv1-" + strings.Repeat("b", 64)
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			g, err := decodeGate(mutateDoc(t, hit, c.fn), wordsContract)
			wantProtocol(t, g, err, "trail")
		})
	}
}

func TestGateMissAgreesWithTrail(t *testing.T) {
	miss := wireExample("lookup_miss.json")
	cases := []struct {
		name string
		fn   func(m map[string]any)
		want string
	}{
		{"not_eligible with candidates", missWith("not_eligible", nil), "not_eligible"},
		{"no_candidate with a pass", missWith("no_candidate", func(m map[string]any) { setPass(m, 0) }), "no_candidate"},
		{"all_failed without a fail or error", missWith("all_failed", func(m map[string]any) { setStatus(m, 0, "skipped") }), "all_failed"},
		{"ambiguous without a pass", missWith("ambiguous", nil), "ambiguous"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			g, err := decodeGate(mutateDoc(t, miss, c.fn), wordsContract)
			wantProtocol(t, g, err, c.want)
		})
	}
	// all_failed accepts an error candidate in place of a fail.
	doc := mutateDoc(t, miss, missWith("all_failed", func(m map[string]any) {
		setStatus(m, 0, "error")
		candidate(m, 0)["vector_gate"].(map[string]any)["error"] = "timeout"
	}))
	if _, err := decodeGate(doc, wordsContract); err != nil {
		t.Fatalf("all_failed with an error candidate: %v", err)
	}
}

func TestGateBundleVersionExactlyForPass(t *testing.T) {
	cases := []struct {
		name, doc string
		fn        func(m map[string]any)
	}{
		{"pass without bundle_version", wireExample("lookup_hit.json"), func(m map[string]any) { candidate(m, 0)["bundle_version"] = nil }},
		{"pass without body_bytes", wireExample("lookup_hit.json"), func(m map[string]any) { candidate(m, 0)["body_bytes"] = nil }},
		{"fail with bundle_version and body_bytes", wireExample("lookup_miss.json"), func(m map[string]any) {
			candidate(m, 0)["bundle_version"], candidate(m, 0)["body_bytes"] = wordsPin, 245
		}},
		{"skipped with body_bytes only", wireExample("lookup_miss.json"), func(m map[string]any) { candidate(m, 1)["body_bytes"] = 1 }},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			g, err := decodeGate(mutateDoc(t, c.doc, c.fn), wordsContract)
			wantProtocol(t, g, err, "bundle_version and body_bytes")
		})
	}
}

// Every server wire example goes through the client's validators, not only through json.Unmarshal.
func TestGateWireExamplesValidate(t *testing.T) {
	names, err := filepath.Glob("../server/testdata/gate_wire/*.json")
	if err != nil || len(names) == 0 {
		t.Fatalf("no wire examples (%v)", err)
	}
	for _, path := range names {
		name := filepath.Base(path)
		t.Run(name, func(t *testing.T) {
			doc := wireExample(name)
			switch {
			case name == "lookup_hit.json" || name == "lookup_miss.json":
				if _, err := decodeGate(doc, wordsContract); err != nil {
					t.Fatal(err)
				}
			case name == "lookup_legacy.json":
				if err := decodeStrict(jsonResp(doc), "POST /v1/lookup", new(legacyLookup)); err != nil {
					t.Fatal(err)
				}
			case strings.HasPrefix(name, "trail"):
				var tr Trail
				if reason := decodeBytes([]byte(doc), &tr); reason != "" {
					t.Fatal(reason)
				}
				if err := tr.validate(tr.Verdict.Result, tr.Verdict.Reason); err != nil {
					t.Fatal(err)
				}
			case name == "provenance.json":
				var p Provenance
				if reason := decodeBytes([]byte(doc), &p); reason != "" {
					t.Fatal(reason)
				}
				if err := p.validate("provenance"); err != nil {
					t.Fatal(err)
				}
			case name == "lookup_request.json":
				var req struct {
					Contract    contract.Contract `json:"contract"`
					Lang        string            `json:"lang"`
					Vectors     vector.Suite      `json:"vectors"`
					Burrow, Pin string
				}
				dec := json.NewDecoder(strings.NewReader(doc))
				dec.DisallowUnknownFields()
				if err := dec.Decode(&req); err != nil {
					t.Fatal(err)
				}
				if err := checkLookupRequest(LookupRequest{req.Contract, req.Vectors, req.Lang, req.Burrow, req.Pin}); err != nil {
					t.Fatal(err)
				}
			case name == "hit_bundle.json":
				if _, err := decodeGate(doc, bundleWant); err != nil {
					t.Fatal(err)
				}
			default:
				t.Fatalf("no client validator for %s: add it here", name)
			}
		})
	}
}

// preGate is a lookup answer of a server before Phase 4g: no gate, result, reason, bundle or trail field.
const preGate = `{"outcome":"exact","key":"text/words/count@d10b1d2a09aa","contract":{"verb":"Count","object":"Text.Words",` +
	`"inputs":[{"name":"text","type":"string"}],"outputs":["int64"],"effects":[],"traits":[],"failures":[]},` +
	`"rendering":` + renderingJSON + `,"considered":[],"eligible":true,"awaiting_confirmation":false}`

func TestOldServerNamed(t *testing.T) {
	ctx := context.Background()
	c, _ := capture(t, preGate)
	_, err := c.Lookup(ctx, wordsContract, "")
	if !errors.Is(err, ErrProtocol) || !strings.Contains(err.Error(), "server predates the lookup gate") {
		t.Fatalf("legacy lookup: %v", err)
	}
	_, err = c.LookupWithVectors(ctx, LookupRequest{Contract: wordsContract, Vectors: wordsVectors()})
	if !errors.Is(err, ErrProtocol) || !strings.Contains(err.Error(), "server predates the lookup gate") {
		t.Fatalf("gate lookup: %v", err)
	}
	strip := func(name string) string {
		doc := fixtureDoc(name)
		for _, s := range []string{`,"provenance":null`, `,"provenance":[]`} {
			doc = strings.Replace(doc, s, "", 1)
		}
		if strings.Contains(doc, "provenance") {
			t.Fatalf("%s: provenance not stripped", name)
		}
		return doc
	}
	calls := map[string]func(*Client) error{
		"StoreResult": func(c *Client) error {
			_, e := c.Store(ctx, StoreRequest{Contract: testContract, Body: "b"})
			return e
		},
		"FunctionResult": func(c *Client) error { _, e := c.GetFunction(ctx, keyVal, "go"); return e },
		"GenerateStart":  func(c *Client) error { _, e := c.Generate(ctx, GenerateRequest{Contract: testContract}); return e },
		"BuildStatus":    func(c *Client) error { _, e := c.BuildStatus(ctx, id32v); return e },
	}
	for name, call := range calls {
		c, _ := capture(t, strip(name))
		if err := call(c); !errors.Is(err, ErrProtocol) || !strings.Contains(err.Error(), "server predates provenance") {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestProvenanceValidatedLocally(t *testing.T) {
	var hits atomic.Int32
	c, _, _ := newTest(t, func(w http.ResponseWriter, r *http.Request) { hits.Add(1) })
	ctx := context.Background()
	good := Provenance{Project: "news-site", RunID: "20261025T1830Z-7", LeafID: "l12"}
	bad := map[string]Provenance{
		"empty project":   {"", good.RunID, good.LeafID},
		"run id with @":   {good.Project, "a@b", good.LeafID},
		"leaf with space": {good.Project, good.RunID, "l 12"},
		"project 65":      {strings.Repeat("a", 65), good.RunID, good.LeafID},
		"leaf with colon": {good.Project, good.RunID, "l:12"},
		"run id starts .": {good.Project, ".r", good.LeafID},
	}
	for name, p := range bad {
		p := p
		_, err := c.Store(ctx, StoreRequest{Contract: testContract, Body: "b", Provenance: &p})
		var ae *ArgumentError
		if !errors.As(err, &ae) || ae.Name != "provenance" {
			t.Errorf("store %s: %v", name, err)
		}
		_, err = c.Generate(ctx, GenerateRequest{Contract: testContract, Provenance: &p})
		if !errors.As(err, &ae) || ae.Name != "provenance" {
			t.Errorf("generate %s: %v", name, err)
		}
		if err != nil && p.Project != "" && strings.Contains(err.Error(), p.Project) {
			t.Errorf("%s: error repeats the value", name)
		}
	}
	if hits.Load() != 0 {
		t.Fatalf("%d requests were sent", hits.Load())
	}
}
