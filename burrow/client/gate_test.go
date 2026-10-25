package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/TeamGopher/burrow/contract"
	"github.com/TeamGopher/burrow/vector"
)

// The server's own wire examples (Phase 4g Task 7) are the client's gate fixtures.
func wireExample(name string) string {
	b, err := os.ReadFile("../server/testdata/gate_wire/" + name)
	if err != nil {
		panic(err)
	}
	return string(b)
}

// wordsContract is the requester contract of the wire examples.
var wordsContract = contract.Contract{Verb: "Count", Object: "Text.Words", Inputs: []contract.Param{{Name: "text", Type: "string"}},
	Outputs: []string{"int64"}, Effects: []string{}, Traits: []string{}, Failures: []string{}}

func wordsVectors() vector.Suite {
	return vector.Suite{
		{Name: "empty", Category: "edge", Input: raw(`""`), Expect: vector.Expect{Output: raw(`0`)}},
		{Input: raw(`"two words"`), Expect: vector.Expect{Output: raw(`2`)}},
		{Input: raw(`" "`), Expect: vector.Expect{Output: raw(`0`)}},
	}
}

func raw(vals ...string) []json.RawMessage {
	out := make([]json.RawMessage, len(vals))
	for i, v := range vals {
		out[i] = json.RawMessage(v)
	}
	return out
}

const (
	wordsBundleID = "text/words/count@d10b1d2a09aa586baa543c152689d330e9fa931de4f9d8c7ab61a3659e4c8f9f"
	wordsPin      = "bv1-5e55c10daeb666dddf63445822238c688e8d3e8798b3ee75b617358fefea3ce7"
)

// mutateDoc parses doc, applies fn to the object and returns the JSON.
func mutateDoc(t *testing.T, doc string, fn func(m map[string]any)) string {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(doc), &m); err != nil {
		t.Fatal(err)
	}
	fn(m)
	b, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func obj(m map[string]any, path ...string) map[string]any {
	for _, p := range path {
		m = m[p].(map[string]any)
	}
	return m
}

func decodeGate(doc string, want contract.Contract) (*GateResult, error) {
	r := &gateReply{want: want}
	if err := decodeStrict(jsonResp(doc), "POST /v1/lookup", r); err != nil {
		return nil, err
	}
	return &r.GateResult, nil
}

func TestDecodeGateHit(t *testing.T) {
	g, err := decodeGate(wireExample("lookup_hit.json"), wordsContract)
	if err != nil {
		t.Fatal(err)
	}
	if g.Gate != "vectors" || g.Result == nil || *g.Result != "hit" || g.Reason != nil || g.Bundle == nil || g.Trail == nil {
		t.Fatalf("result %+v", g)
	}
	b := g.Bundle
	if b.ID != wordsBundleID || b.Version != wordsPin || b.Root.Key != "text/words/count@d10b1d2a09aa" || b.Root.Contract == nil ||
		b.Root.Lang != "go" || b.Root.RenderingVersion != 1 || len(b.Files) != 2 || b.Files[0].Path != "body.go" ||
		b.Files[0].Role != "root" || b.Files[1].Role != "glue" || b.Helpers == nil || len(b.Helpers) != 0 ||
		fmt.Sprint(b.ParamOrder, b.InputMap, b.OutputMap) != "[text] [0] [0]" {
		t.Fatalf("bundle %+v", b)
	}
	if g.Rendering == nil || g.Rendering.Body != b.Files[0].Content || g.Outcome != "exact" || g.Key == nil || *g.Key != b.Root.Key {
		t.Fatalf("legacy fields %+v", g.LookupResult)
	}
	tr := g.Trail
	if tr.ID != 4711 || tr.RequestID != "0123456789abcdef" || tr.Embedding != "used" || tr.Pinned != nil || tr.CrossCheck != nil ||
		len(tr.Candidates) != 1 || tr.Candidates[0].VectorGate.Passed != 3 || tr.Candidates[0].BundleVersion == nil ||
		*tr.Candidates[0].BundleVersion != wordsPin || tr.Verdict.Result != "hit" || tr.Verdict.Rule == nil || *tr.Verdict.Rule != "only_pass" {
		t.Fatalf("trail %+v", tr)
	}
	if o := g.Origin(); o != OriginReused {
		t.Fatalf("origin %q", o)
	}
	// A hit whose exact key waits for a model suite while a similar function won is still reused.
	doc := mutateDoc(t, wireExample("lookup_hit.json"), func(m map[string]any) {
		m["awaiting_confirmation"], m["outcome"] = true, "similar"
	})
	if g, err := decodeGate(doc, wordsContract); err != nil || g.Origin() != OriginReused {
		t.Fatalf("similar hit with awaiting_confirmation: %v", err)
	}
	// A cross-check and a pinned trail decode too.
	for _, name := range []string{"trail_cross_check.json", "trail_pinned.json"} {
		doc := mutateDoc(t, wireExample("lookup_miss.json"), func(m map[string]any) {
			var tr map[string]any
			if err := json.Unmarshal([]byte(wireExample(name)), &tr); err != nil {
				t.Fatal(err)
			}
			m["trail"], m["reason"] = tr, obj(tr, "verdict")["reason"]
			cons := []any{}
			for _, c := range tr["candidates"].([]any) {
				cons = append(cons, c.(map[string]any)["key"])
			}
			m["considered"] = cons
		})
		if _, err := decodeGate(doc, wordsContract); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestDecodeGateMissReasons(t *testing.T) {
	for _, reason := range []string{"not_eligible", "no_candidate", "all_failed", "ambiguous"} {
		// The trail is made consistent with the reason (gate/engine.go decide).
		doc := mutateDoc(t, wireExample("lookup_miss.json"), missWith(reason, func(m map[string]any) {
			switch reason {
			case "not_eligible":
				obj(m, "trail")["candidates"], m["considered"] = []any{}, []any{}
			case "ambiguous":
				setPass(m, 0)
			}
		}))
		g, err := decodeGate(doc, wordsContract)
		if err != nil {
			t.Fatalf("%s: %v", reason, err)
		}
		if *g.Result != "miss" || g.Reason == nil || *g.Reason != reason || g.Bundle != nil || g.Outcome != "none" {
			t.Fatalf("%s: %+v", reason, g)
		}
		want := OriginLookupMissed
		if reason == "not_eligible" {
			want = OriginNotEligible
		}
		if o := g.Origin(); o != want {
			t.Fatalf("%s: origin %q", reason, o)
		}
	}
	// A miss can say awaiting_confirmation.
	doc := mutateDoc(t, wireExample("lookup_miss.json"), func(m map[string]any) { m["awaiting_confirmation"] = true })
	if _, err := decodeGate(doc, wordsContract); err != nil {
		t.Fatalf("awaiting miss: %v", err)
	}
}

func TestDecodeGateProtocolErrors(t *testing.T) {
	hit, miss := wireExample("lookup_hit.json"), wireExample("lookup_miss.json")
	hitMap, err := decodeMap(hit)
	if err != nil {
		t.Fatal(err)
	}
	hitBundle := hitMap["bundle"]
	setBundle := func(f func(b map[string]any)) func(m map[string]any) {
		return func(m map[string]any) { f(obj(m, "bundle")) }
	}
	cases := []struct {
		name, doc string
		fn        func(m map[string]any)
		nIn       int // 2 asks with a two-input requester contract
		want      string
	}{
		{"hit without bundle", hit, func(m map[string]any) { m["bundle"] = nil }, 1, "bundle"},
		{"hit with empty files", hit, setBundle(func(b map[string]any) { b["files"] = []any{} }), 1, "files"},
		{"hit without a root file", hit, setBundle(func(b map[string]any) {
			b["files"] = b["files"].([]any)[1:]
		}), 1, "root"},
		{"hit with helpers", hit, setBundle(func(b map[string]any) { b["helpers"] = []any{map[string]any{}} }), 1, "helpers"},
		{"input_map out of range", hit, setBundle(func(b map[string]any) { b["input_map"] = []any{1} }), 1, "input_map"},
		{"input_map too short", hit, setBundle(func(b map[string]any) { b["input_map"] = []any{} }), 1, "input_map"},
		{"input_map not for the requester", hit, nil, 2, "input_map"},
		{"input_map negative", hit, setBundle(func(b map[string]any) { b["input_map"] = []any{-1} }), 1, "input_map"},
		{"output_map out of range", hit, setBundle(func(b map[string]any) { b["output_map"] = []any{3} }), 1, "output_map"},
		{"param_order differs from the stored inputs", hit, setBundle(func(b map[string]any) { b["param_order"] = []any{"words"} }), 1, "param_order"},
		{"bundle id malformed", hit, setBundle(func(b map[string]any) { b["id"] = "text/words/count@d10b1d2a09aa" }), 1, "bundle.id"},
		{"bundle version malformed", hit, setBundle(func(b map[string]any) { b["version"] = "bv2-" + strings.Repeat("a", 64) }), 1, "bundle.version"},
		{"bundle root contract null", hit, setBundle(func(b map[string]any) { obj(b, "root")["contract"] = nil }), 1, "contract"},
		{"bundle root differs from the rendering", hit, setBundle(func(b map[string]any) { obj(b, "root")["content_hash"] = strings.Repeat("0", 64) }), 1, "content_hash"},
		{"reason on a hit", hit, func(m map[string]any) { m["reason"] = "all_failed" }, 1, "reason"},
		{"hit with outcome none", hit, func(m map[string]any) { m["outcome"] = "none" }, 1, "outcome"},
		{"hit without rendering", hit, func(m map[string]any) { m["rendering"] = nil }, 1, "rendering"},
		{"unknown reason", miss, func(m map[string]any) { m["reason"] = "timeout"; obj(m, "trail", "verdict")["reason"] = "timeout" }, 1, "reason"},
		{"miss without reason", miss, func(m map[string]any) { m["reason"] = nil }, 1, "reason"},
		{"miss with a bundle", miss, func(m map[string]any) { m["bundle"] = hitBundle }, 1, "bundle"},
		{"miss with a key", miss, func(m map[string]any) { m["key"] = "text/words/count@d10b1d2a09aa" }, 1, "key"},
		{"not_eligible but eligible", miss, func(m map[string]any) {
			m["reason"] = "not_eligible"
			obj(m, "trail", "verdict")["reason"] = "not_eligible"
		}, 1, "eligible"},
		{"result maybe", miss, func(m map[string]any) { m["result"] = "maybe" }, 1, "result"},
		{"result null", miss, func(m map[string]any) { m["result"] = nil }, 1, "result"},
		{"gate legacy", miss, func(m map[string]any) { m["gate"] = "legacy" }, 1, "gate"},
		{"trail null", miss, func(m map[string]any) { m["trail"] = nil }, 1, "trail"},
		{"trail id zero", miss, func(m map[string]any) { obj(m, "trail")["id"] = 0 }, 1, "trail.id"},
		{"trail request id malformed", miss, func(m map[string]any) { obj(m, "trail")["request_id"] = "x" }, 1, "trail.request_id"},
		{"verdict disagrees", miss, func(m map[string]any) { obj(m, "trail", "verdict")["result"] = "hit" }, 1, "verdict"},
		{"considered not in trail order", miss, func(m map[string]any) { m["considered"] = []any{} }, 1, "considered"},
		{"vector gate status unknown", miss, func(m map[string]any) {
			obj(m["trail"].(map[string]any)["candidates"].([]any)[0].(map[string]any), "vector_gate")["status"] = "maybe"
		}, 1, "vector_gate.status"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			doc := c.doc
			if c.fn != nil {
				doc = mutateDoc(t, doc, c.fn)
			}
			req := wordsContract
			if c.nIn == 2 {
				req.Inputs = []contract.Param{{Name: "text", Type: "string"}, {Name: "sep", Type: "string"}}
			}
			g, err := decodeGate(doc, req)
			var pe *ProtocolError
			if !errors.As(err, &pe) || g != nil {
				t.Fatalf("err = %v (%T)", err, err)
			}
			if !errors.Is(err, ErrProtocol) || !strings.Contains(pe.Reason, c.want) {
				t.Fatalf("reason %q, want it to name %q", pe.Reason, c.want)
			}
		})
	}
}

// A legacy reply carries null for the four gate fields; Lookup accepts exactly that.
func TestDecodeLegacyLookup(t *testing.T) {
	legacy := wireExample("lookup_legacy.json")
	c, _ := capture(t, legacy)
	r, err := c.Lookup(context.Background(), wordsContract, "")
	if err != nil {
		t.Fatal(err)
	}
	if r.Gate != "legacy" || r.Outcome != "exact" || r.Rendering == nil || r.Origin() != OriginReused {
		t.Fatalf("result %+v", r)
	}
	for name, fn := range map[string]func(m map[string]any){
		"gate vectors":     func(m map[string]any) { m["gate"] = "vectors" },
		"gate missing":     func(m map[string]any) { delete(m, "gate") },
		"trail missing":    func(m map[string]any) { delete(m, "trail") },
		"result set":       func(m map[string]any) { m["result"] = "hit" },
		"reason set":       func(m map[string]any) { m["reason"] = "all_failed" },
		"trail set":        func(m map[string]any) { m["trail"], _ = decodeMap(wireExample("trail.json")) },
		"outcome similar":  func(m map[string]any) { m["outcome"] = "similar" },
		"considered given": func(m map[string]any) { m["considered"] = []any{"text/words/count@d10b1d2a09aa"} },
	} {
		c, _ := capture(t, mutateDoc(t, legacy, fn))
		if r, err := c.Lookup(context.Background(), wordsContract, ""); !errors.Is(err, ErrProtocol) || r != nil {
			t.Errorf("%s: accepted (%v)", name, err)
		}
	}
}

func decodeMap(doc string) (map[string]any, error) {
	var m map[string]any
	err := json.Unmarshal([]byte(doc), &m)
	return m, err
}

func TestLookupWithVectorsRequestShape(t *testing.T) {
	ctx := context.Background()
	c, got := capture(t, wireExample("lookup_hit.json"))
	in := wordsVectors()
	res, err := c.LookupWithVectors(ctx, LookupRequest{Contract: wordsContract, Vectors: in, Lang: "go", Burrow: wordsBundleID, Pin: wordsPin})
	if err != nil {
		t.Fatal(err)
	}
	if res.Result == nil || *res.Result != "hit" || res.Bundle == nil {
		t.Fatalf("result %+v", res)
	}
	g := got()
	if g[0].uri != "/v1/lookup" {
		t.Errorf("uri %s", g[0].uri)
	}
	// Exactly the documented request: unnamed vectors carry no name and no category.
	wantBody(t, g[0], wireExample("lookup_request.json"))

	// Lang "", no pin and a contract with nil lists: no lang, burrow or pin keys, arrays never null.
	bare := contract.Contract{Verb: "Count", Object: "Text.Words", Inputs: []contract.Param{{Name: "text", Type: "string"}}, Outputs: []string{"int64"}}
	if _, err := c.LookupWithVectors(ctx, LookupRequest{Contract: bare, Vectors: vector.Suite{{Input: raw(`""`), Expect: vector.Expect{Output: raw(`0`)}}}}); err != nil {
		t.Fatal(err)
	}
	wantBody(t, got()[1], `{"contract":{"verb":"Count","object":"Text.Words","inputs":[{"name":"text","type":"string"}],"outputs":["int64"],"effects":[],"traits":[],"failures":[]},"vectors":[{"input":[""],"expect":{"output":[0]}}]}`)
	if bare.Effects != nil || in[1].Name != "" {
		t.Error("the caller's request was modified")
	}

	// The input_map is checked against the REQUESTER's contract: the same hit for a two-input request is refused.
	two := wordsContract
	two.Inputs = []contract.Param{{Name: "text", Type: "string"}, {Name: "sep", Type: "string"}}
	_, err = c.LookupWithVectors(ctx, LookupRequest{Contract: two, Vectors: vector.Suite{{Input: raw(`""`, `" "`), Expect: vector.Expect{Output: raw(`0`)}}}})
	if !errors.Is(err, ErrProtocol) || !strings.Contains(err.Error(), "input_map") {
		t.Fatalf("two-input requester: %v", err)
	}
}

func TestLookupWithVectorsValidatesLocally(t *testing.T) {
	var hits atomic.Int32
	c, _, _ := newTest(t, func(w http.ResponseWriter, r *http.Request) { hits.Add(1) })
	ctx := context.Background()
	one := vector.Suite{{Input: raw(`""`), Expect: vector.Expect{Output: raw(`0`)}}}
	many := make(vector.Suite, 65)
	for i := range many {
		many[i] = one[0]
	}
	cases := []struct {
		name string
		req  LookupRequest
		arg  string
	}{
		{"nil vectors", LookupRequest{Contract: wordsContract}, "vectors"},
		{"empty vectors", LookupRequest{Contract: wordsContract, Vectors: vector.Suite{}}, "vectors"},
		{"65 vectors", LookupRequest{Contract: wordsContract, Vectors: many}, "vectors"},
		{"wrong input count", LookupRequest{Contract: wordsContract, Vectors: vector.Suite{{Input: raw(`""`, `""`), Expect: vector.Expect{Output: raw(`0`)}}}}, "vectors"},
		{"burrow without pin", LookupRequest{Contract: wordsContract, Vectors: one, Burrow: wordsBundleID}, "pin"},
		{"pin without burrow", LookupRequest{Contract: wordsContract, Vectors: one, Pin: wordsPin}, "burrow"},
		{"burrow with 12 hex", LookupRequest{Contract: wordsContract, Vectors: one, Burrow: "text/words/count@d10b1d2a09aa", Pin: wordsPin}, "burrow"},
		{"burrow uppercase", LookupRequest{Contract: wordsContract, Vectors: one, Burrow: strings.ToUpper(wordsBundleID), Pin: wordsPin}, "burrow"},
		{"burrow traversal", LookupRequest{Contract: wordsContract, Vectors: one, Burrow: "../x@" + strings.Repeat("a", 64), Pin: wordsPin}, "burrow"},
		{"pin bv2", LookupRequest{Contract: wordsContract, Vectors: one, Burrow: wordsBundleID, Pin: "bv2-" + strings.Repeat("a", 64)}, "pin"},
		{"pin uppercase", LookupRequest{Contract: wordsContract, Vectors: one, Burrow: wordsBundleID, Pin: strings.ToUpper(wordsPin)}, "pin"},
		{"lang python", LookupRequest{Contract: wordsContract, Vectors: one, Lang: "python"}, "lang"},
	}
	for _, tc := range cases {
		_, err := c.LookupWithVectors(ctx, tc.req)
		var ae *ArgumentError
		if !errors.As(err, &ae) || ae.Name != tc.arg {
			t.Errorf("%s: err = %v, want an ArgumentError for %s", tc.name, err, tc.arg)
		}
		if err != nil && (strings.Contains(err.Error(), wordsPin) || strings.Contains(err.Error(), "d10b1d2a09aa")) {
			t.Errorf("%s: error repeats the value: %v", tc.name, err)
		}
	}
	if hits.Load() != 0 {
		t.Fatalf("%d requests were sent", hits.Load())
	}
}

func TestLookupWithVectorsRetries429(t *testing.T) {
	ctx := context.Background()
	req := LookupRequest{Contract: wordsContract, Vectors: wordsVectors()}
	t.Run("429 Retry-After", func(t *testing.T) {
		var n atomic.Int32
		c, _, sl := newTest(t, func(w http.ResponseWriter, r *http.Request) {
			if n.Add(1) == 1 {
				w.Header().Set("Retry-After", "30")
				writeJSON(w, 429, env("busy", "too many gate lookups, retry later"))
				return
			}
			writeJSON(w, 200, wireExample("lookup_miss.json"))
		})
		res, err := c.LookupWithVectors(ctx, req)
		if err != nil || *res.Reason != "all_failed" {
			t.Fatal(err)
		}
		if n.Load() != 2 || fmt.Sprint(sl.list()) != "[30s]" {
			t.Fatalf("requests %d sleeps %v", n.Load(), sl.list())
		}
	})
	t.Run("502 and transport", func(t *testing.T) {
		var n atomic.Int32
		c, _, sl := newTest(t, func(w http.ResponseWriter, r *http.Request) {
			n.Add(1)
			writeJSON(w, 502, env("upstream", "upstream failure"))
		})
		if _, err := c.LookupWithVectors(ctx, req); !errors.Is(err, ErrUpstream) || n.Load() != 4 || fmt.Sprint(sl.list()) != "[5s 15s 45s]" {
			t.Fatalf("err %v requests %d sleeps %v", err, n.Load(), sl.list())
		}
	})
	t.Run("400 is one try", func(t *testing.T) {
		var n atomic.Int32
		c, _, _ := newTest(t, func(w http.ResponseWriter, r *http.Request) { n.Add(1); writeJSON(w, 400, env("invalid_request", "x")) })
		if _, err := c.LookupWithVectors(ctx, req); !errors.Is(err, ErrInvalidRequest) || n.Load() != 1 {
			t.Fatalf("err %v requests %d", err, n.Load())
		}
	})
}

func TestStoreProvenanceSent(t *testing.T) {
	ctx := context.Background()
	prov := &Provenance{Project: "news-site", RunID: "20261025T1830Z-7", LeafID: "l12"}
	provJSON := `{"project":"news-site","run_id":"20261025T1830Z-7","leaf_id":"l12"}`
	suite := vector.Suite{{Name: "n", Category: "happy", Input: raw(`1`), Expect: vector.Expect{Output: raw(`2`)}}}
	suiteJSON := `[{"name":"n","category":"happy","input":[1],"expect":{"output":[2]}}]`

	echo := strings.Replace(fixtureDoc("StoreResult"), `"provenance":null`, `"provenance":`+provJSON, 1)
	c, got := capture(t, echo)
	res, err := c.Store(ctx, StoreRequest{Contract: testContract, Vectors: suite, Body: "b", Provenance: prov})
	if err != nil {
		t.Fatal(err)
	}
	if res.Provenance == nil || *res.Provenance != *prov {
		t.Fatalf("echo %+v", res.Provenance)
	}
	wantBody(t, got()[0], `{"contract":`+testContractJSON+`,"vectors":`+suiteJSON+`,"body":"b","provenance":`+provJSON+`}`)

	c, got = capture(t, fixtureDoc("GenerateStart"))
	if _, err := c.Generate(ctx, GenerateRequest{Contract: testContract, Vectors: suite, Provenance: prov}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Generate(ctx, GenerateRequest{Contract: testContract, Vectors: suite}); err != nil {
		t.Fatal(err)
	}
	wantBody(t, got()[0], `{"contract":`+testContractJSON+`,"lang":"go","vectors":`+suiteJSON+`,"provenance":`+provJSON+`}`)
	wantBody(t, got()[1], `{"contract":`+testContractJSON+`,"lang":"go","vectors":`+suiteJSON+`}`)

	// Get lists the records; a malformed echo is a protocol error.
	doc := strings.Replace(fixtureDoc("FunctionResult"), `"provenance":[]`,
		`"provenance":[{"project":"news-site","run_id":"r:1","leaf_id":"l12","recorded_at":"2026-10-25T18:30:00Z"}]`, 1)
	c, _ = capture(t, doc)
	fr, err := c.GetFunction(ctx, keyVal, "go")
	if err != nil || len(fr.Provenance) != 1 || fr.Provenance[0].RunID != "r:1" || fr.Provenance[0].RecordedAt.IsZero() {
		t.Fatalf("get %+v %v", fr, err)
	}
	for name, bad := range map[string]string{
		"store run id with @":  strings.Replace(echo, `"20261025T1830Z-7"`, `"a@b"`, 1),
		"store empty leaf":     strings.Replace(echo, `"leaf_id":"l12"`, `"leaf_id":""`, 1),
		"get project space":    strings.Replace(doc, `"project":"news-site"`, `"project":"news site"`, 1),
		"get provenance null":  strings.Replace(fixtureDoc("FunctionResult"), `"provenance":[]`, `"provenance":null`, 1),
		"get recorded_at zero": strings.Replace(doc, `"2026-10-25T18:30:00Z"`, `"0001-01-01T00:00:00Z"`, 1),
	} {
		c, _ := capture(t, bad)
		var err error
		if strings.HasPrefix(name, "store") {
			_, err = c.Store(ctx, StoreRequest{Contract: testContract, Body: "b"})
		} else {
			_, err = c.GetFunction(ctx, keyVal, "go")
		}
		if !errors.Is(err, ErrProtocol) {
			t.Errorf("%s: %v", name, err)
		}
	}
}
