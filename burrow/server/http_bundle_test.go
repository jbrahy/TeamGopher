package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/TeamGopher/burrow/build"
	"github.com/TeamGopher/burrow/catalog"
	"github.com/TeamGopher/burrow/contract"
	"github.com/TeamGopher/burrow/gate"
	"github.com/TeamGopher/burrow/plugin/gocode"
	"github.com/TeamGopher/burrow/vector"
)

const textHelperBody = "package main\n\nfunc Run(in In) (Out, error) { return Out{R0: in.Text}, nil }\n"

func textContract(object string) contract.Contract {
	return contract.Contract{Verb: "Convert", Object: object, Inputs: []contract.Param{{Name: "text", Type: "string"}},
		Outputs: []string{"string"}, Effects: []string{}, Traits: []string{}, Failures: []string{}}
}

func shaHex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// bundleHitFake is a gate hit on a root that imports helper One, which pins helper Two. Every key and version is derived.
type bundleHitFake struct {
	res      GateResult
	root     contract.Contract
	rootBody string
	one, two gate.Helper
}

func newBundleHitFake(t *testing.T) bundleHitFake {
	t.Helper()
	mk := func(object, tag string, requires []gate.Helper, direct bool) gate.Helper {
		c := textContract(object)
		k, err := c.Key()
		if err != nil {
			t.Fatal(err)
		}
		body := textHelperBody + "// " + tag + "\n"
		var deps []gate.BundleDep
		h := gate.Helper{Key: k, Contract: c, Version: 1, Body: body, ContentHash: shaHex(body), BehaviorHash: strings.Repeat("e", 64), Direct: direct}
		for _, r := range requires {
			deps = append(deps, gate.BundleDep{Hash: r.Key.Hash, Version: r.Pin})
			h.Requires = append(h.Requires, r.Key.Hash)
		}
		if h.Pin, err = gate.BundleVersionOf(h.ContentHash, deps); err != nil {
			t.Fatal(err)
		}
		return h
	}
	f := bundleHitFake{root: textContract("String.BundleRoot")}
	f.two = mk("String.BundleTwo", "two", nil, false)
	f.one = mk("String.BundleOne", "one", []gate.Helper{f.two}, true)
	f.rootBody = "package main\n\nimport one \"burrowfn/h/" + f.one.Key.Hash + "\"\n\nfunc Run(in In) (Out, error) {\n\to, err := one.Run(one.In{Text: in.Text})\n\treturn Out{R0: o.R0}, err\n}\n"
	rk, err := f.root.Key()
	if err != nil {
		t.Fatal(err)
	}
	content := shaHex(f.rootBody)
	bv, err := gate.BundleVersionOf(content, []gate.BundleDep{{Hash: f.one.Key.Hash, Version: f.one.Pin}})
	if err != nil {
		t.Fatal(err)
	}
	n := len(f.rootBody) + len(f.one.Body) + len(f.two.Body)
	chosen, rule := rk.String(), "only_pass"
	f.res = GateResult{TrailID: 4712, Stored: &f.root, Key: rk.String(), Outcome: gate.Outcome{
		Result: "hit", Winner: &gate.Candidate{Key: rk, Contract: f.root, FoundBy: "exact"},
		Rendering: &gate.Served{Version: 1, Body: f.rootBody, ContentHash: content, BehaviorHash: strings.Repeat("b", 64),
			VerifiedAt: time.Date(2026, 10, 26, 1, 30, 0, 0, time.UTC), Helpers: []gate.Helper{f.two, f.one}},
		Mapping: gate.Mapping{Input: []int{0}, Output: []int{0}}, BundleVersion: bv,
		Trail: gate.Trail{RequestID: "0123456789abcdef", Key: rk.String(), KeyHash: rk.Hash, Embedding: "used",
			Candidates: []gate.TrailCandidate{{Key: rk.String(), FoundBy: "exact", Served: true, TypeGate: "pass", Prefilter: "skipped",
				VectorGate: gate.VectorGate{Status: "pass", Passed: 1, Total: 1, MS: 3}, BundleVersion: &bv, BodyBytes: &n}},
			Verdict: gate.Verdict{Result: "hit", Chosen: &chosen, Rule: &rule}, MS: 9}}}
	return f
}

const bundleLookupRequest = `{"contract":{"verb":"Convert","object":"String.BundleRoot","inputs":[{"name":"text","type":"string"}],` +
	`"outputs":["string"],"effects":[],"traits":[],"failures":[]},"vectors":[{"input":["a"],"expect":{"output":["a"]}}]}`

func bundleHitResponse(t *testing.T) (bundleHitFake, []byte) {
	t.Helper()
	f := newBundleHitFake(t)
	api := okAPI()
	api.gate = func(context.Context, GateInput) (GateResult, error) { return f.res, nil }
	h, _ := testHandler(api)
	rec := do(h, "POST", "/v1/lookup", bundleLookupRequest, nil)
	if rec.Code != 200 {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	return f, rec.Body.Bytes()
}

func TestLookupHitBundleShape(t *testing.T) {
	f, body := bundleHitResponse(t)
	var m map[string]any
	if err := json.Unmarshal(body, &m); err != nil {
		t.Fatal(err)
	}
	b := m["bundle"].(map[string]any)
	root := b["root"].(map[string]any)
	hs := b["helpers"].([]any)
	if len(hs) != 2 {
		t.Fatalf("%d helpers", len(hs))
	}
	var ids []string
	byID := map[string]map[string]any{}
	for _, x := range hs {
		e := x.(map[string]any)
		if len(e) != 11 {
			t.Errorf("helper entry has %d fields: %v", len(e), e)
		}
		ids = append(ids, e["id"].(string))
		byID[e["id"].(string)] = e
	}
	if !sort.StringsAreSorted(ids) {
		t.Errorf("helpers not sorted by id: %v", ids)
	}
	one, two := byID[gate.BundleID(f.one.Key)], byID[gate.BundleID(f.two.Key)]
	if one == nil || two == nil {
		t.Fatalf("entries %v", ids)
	}
	if one["direct"] != true || two["direct"] != false || one["import_path"] != "burrowfn/h/"+f.one.Key.Hash ||
		one["version"] != f.one.Pin || one["key"] != f.one.Key.String() || one["lang"] != "go" || one["rendering_version"] != float64(1) {
		t.Errorf("helper One entry %v", one)
	}
	if r := one["requires"].([]any); len(r) != 1 || r[0] != gate.BundleID(f.two.Key) {
		t.Errorf("One requires %v", one["requires"])
	}
	if r := two["requires"].([]any); len(r) != 0 {
		t.Errorf("Two requires %v, want []", two["requires"])
	}
	// the Merkle rule the client checks
	rv, err := gate.BundleVersionOf(root["content_hash"].(string), []gate.BundleDep{{Hash: f.one.Key.Hash, Version: one["version"].(string)}})
	if err != nil || rv != b["version"] {
		t.Errorf("root version %v, rule gives %q (%v)", b["version"], rv, err)
	}
	ov, err := gate.BundleVersionOf(one["content_hash"].(string), []gate.BundleDep{{Hash: f.two.Key.Hash, Version: two["version"].(string)}})
	if err != nil || ov != one["version"] {
		t.Errorf("One version %v, rule gives %q (%v)", one["version"], ov, err)
	}
	// files: the root's two, then body and glue per helper in id order
	files := b["files"].([]any)
	wantPaths := []string{"body.go", "types.go"}
	wantRoles := []string{"root", "glue"}
	for _, id := range ids {
		h := id[strings.LastIndexByte(id, '@')+1:]
		wantPaths = append(wantPaths, "h/"+h+"/body.go", "h/"+h+"/types.go")
		wantRoles = append(wantRoles, "helper", "helper_glue")
	}
	if len(files) != len(wantPaths) {
		t.Fatalf("%d files, want %d", len(files), len(wantPaths))
	}
	for i, x := range files {
		e := x.(map[string]any)
		if e["path"] != wantPaths[i] || e["role"] != wantRoles[i] {
			t.Errorf("file %d = %v %v, want %s %s", i, e["path"], e["role"], wantPaths[i], wantRoles[i])
		}
		if e["role"] == "helper" {
			c := e["content"].(string)
			if !strings.HasPrefix(c, "package helper\n") {
				t.Errorf("helper body does not start with the renamed clause: %.30q", c)
			}
			back, err := gocode.UnrenamePackage([]byte(c), gocode.HelperPackage)
			if err != nil {
				t.Fatal(err)
			}
			entry := byID[id2of(wantPaths[i], ids)]
			if entry["content_hash"] != shaHex(string(back)) {
				t.Errorf("content_hash of %s is not the sha256 of the un-renamed body", wantPaths[i])
			}
		}
	}
	if files[0].(map[string]any)["content"] != f.rootBody {
		t.Error("root body not verbatim")
	}
	// the legacy rendering describes the root: direct pins and the bundle version only
	r := m["rendering"].(map[string]any)
	pins := r["helpers"].([]any)
	if len(pins) != 1 || pins[0].(map[string]any)["burrow"] != gate.BundleID(f.one.Key) || pins[0].(map[string]any)["pin"] != f.one.Pin ||
		r["bundle_version"] != b["version"] {
		t.Errorf("rendering %v", r)
	}
	if strings.Contains(string(mustMarshal(t, r)), f.one.Body) {
		t.Error("the rendering object carries helper code")
	}
}

func mustMarshal(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// id2of finds the id whose hash appears in path.
func id2of(path string, ids []string) string {
	for _, id := range ids {
		if strings.Contains(path, id[strings.LastIndexByte(id, '@')+1:]) {
			return id
		}
	}
	return ""
}

// The fixture is the handler's own output for the derived bundle, so no hash in it is typed by hand.
func TestBundleFixtureMatchesHandler(t *testing.T) {
	_, body := bundleHitResponse(t)
	var buf bytes.Buffer
	if err := json.Indent(&buf, body, "", "  "); err != nil {
		t.Fatal(err)
	}
	want, err := os.ReadFile(filepath.Join("testdata", "gate_wire", "hit_bundle.json"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(buf.String()) != strings.TrimSpace(string(want)) {
		t.Fatalf("hit_bundle.json is stale:\n%s", buf.String())
	}
}

func TestBundleExampleDecodes(t *testing.T) {
	var r lookupResponse
	wireExample(t, "hit_bundle.json", &r)
	k := exampleKey(t, "hit_bundle.json", mustMarshal(t, r.Bundle.Root.Contract))
	if r.Bundle.ID != gate.BundleID(k) || r.Bundle.Root.Key != k.String() {
		t.Errorf("bundle id %s root key %s, derived %s", r.Bundle.ID, r.Bundle.Root.Key, gate.BundleID(k))
	}
	for _, h := range r.Bundle.Helpers {
		hk := exampleKey(t, "hit_bundle.json", mustMarshal(t, h.Contract))
		if h.ID != gate.BundleID(hk) || h.Key != hk.String() || h.ImportPath != "burrowfn/h/"+hk.Hash {
			t.Errorf("helper %s: derived %s", h.ID, gate.BundleID(hk))
		}
	}
}

func TestZeroHelperBytesUnchanged(t *testing.T) {
	api := okAPI()
	api.store = func(context.Context, contract.Contract, vector.Suite, []byte, string) (StoreResult, error) {
		return StoreResult{Key: "k@bc103e9a75b9", Created: true, Status: "verified", Version: 3, Behavior: "0123456789ab", Embedded: true, Served: true}, nil
	}
	res, _ := hmacHit(t)
	api.gate = func(context.Context, GateInput) (GateResult, error) { return res, nil }
	api.lookup = func(context.Context, contract.Contract, string) (LookupResult, error) {
		c, _ := hmacFixture(t)
		k, _ := c.Key()
		return LookupResult{Outcome: "exact", Key: k.String(), Contract: &c, Rendering: &RenderingInfo{Lang: "go", Version: 2, Body: hmacBody(t),
			BehaviorHash: "b", ContentHash: "c"}}, nil
	}
	api.get = func(context.Context, string, string) (string, RenderingInfo, bool, error) {
		return "k@bc103e9a75b9", RenderingInfo{Lang: "go", Version: 2, Body: "package main", BehaviorHash: "b", ContentHash: "c"}, true, nil
	}
	h, _ := testHandler(api)
	cj, err := os.ReadFile(filepath.Join("..", "examples", "hmac", "contract.json"))
	if err != nil {
		t.Fatal(err)
	}
	_, suite := hmacFixture(t)
	// the goldens were written by the 4g handler
	for name, c := range map[string]struct{ method, path, body string }{
		"store.json":         {"POST", "/v1/store", storeBody("package main")},
		"get.json":           {"GET", "/v1/functions/k@bc103e9a75b9/go", ""},
		"lookup_legacy.json": {"POST", "/v1/lookup", `{"contract":` + string(cj) + `}`},
		"lookup_hit.json":    {"POST", "/v1/lookup", `{"contract":` + string(cj) + `,"vectors":` + requestSuite(t, suite) + `}`},
	} {
		want, err := os.ReadFile(filepath.Join("testdata", "golden_4g", name))
		if err != nil {
			t.Fatal(err)
		}
		if got := do(h, c.method, c.path, c.body, nil).Body.Bytes(); !bytes.Equal(got, want) {
			t.Errorf("%s changed:\n got %s\nwant %s", name, got, want)
		}
	}
}

func TestStoreHelpersField(t *testing.T) {
	var got StoreInput
	api := okAPI()
	api.storeIn = func(_ context.Context, in StoreInput) (StoreResult, error) {
		got = in
		res := StoreResult{Key: "k@bc103e9a75b9", Created: true, Status: "verified", Version: 1, Behavior: "0123456789ab", Served: true}
		if len(in.Helpers) > 0 {
			res.Helpers, res.BundleVersion = in.Helpers, "bv1-"+strings.Repeat("a", 64)
		}
		return res, nil
	}
	h, _ := testHandler(api)
	with := func(helpers string) string {
		return strings.Replace(storeBody("package main"), `"body":`, `"helpers":`+helpers+`,"body":`, 1)
	}
	id, pin := "string/x/convert@"+strings.Repeat("a", 64), "bv1-"+strings.Repeat("b", 64)
	rec := do(h, "POST", "/v1/store", with(`[{"burrow":"`+id+`","pin":"`+pin+`"}]`), nil)
	if rec.Code != 200 {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	if len(got.Helpers) != 1 || got.Helpers[0] != (HelperRef{Burrow: id, Pin: pin}) {
		t.Fatalf("service got %+v", got.Helpers)
	}
	var out map[string]any
	json.Unmarshal(rec.Body.Bytes(), &out)
	hs, _ := out["helpers"].([]any)
	if len(hs) != 1 || hs[0].(map[string]any)["burrow"] != id || out["bundle_version"] != "bv1-"+strings.Repeat("a", 64) {
		t.Fatalf("response %v", out)
	}
	for _, same := range []string{`null`, `[]`} {
		got = StoreInput{Helpers: []HelperRef{{}}}
		rec = do(h, "POST", "/v1/store", with(same), nil)
		var plain map[string]any
		json.Unmarshal(rec.Body.Bytes(), &plain)
		if rec.Code != 200 || len(got.Helpers) != 0 || plain["helpers"] != nil || plain["bundle_version"] != nil {
			t.Errorf("helpers %s: %d %s (service saw %+v)", same, rec.Code, rec.Body, got.Helpers)
		}
	}
	entry := func(fields string) string { return with(`[{` + fields + `}]`) }
	bad := map[string]string{
		"unknown field":   entry(`"burrow":"` + id + `","pin":"` + pin + `","extra":1`),
		"case variant":    entry(`"Burrow":"` + id + `","pin":"` + pin + `"`),
		"duplicate key":   entry(`"burrow":"` + id + `","burrow":"` + id + `","pin":"` + pin + `"`),
		"missing pin":     entry(`"burrow":"` + id + `"`),
		"missing burrow":  entry(`"pin":"` + pin + `"`),
		"number pin":      entry(`"burrow":"` + id + `","pin":3`),
		"not an object":   with(`["x"]`),
		"not an array":    with(`{"burrow":"` + id + `"}`),
		"nine entries":    with("[" + strings.TrimSuffix(strings.Repeat(`{"burrow":"`+id+`","pin":"`+pin+`"},`, 9), ",") + "]"),
		"string helpers":  with(`"x"`),
		"duplicate field": strings.Replace(with(`[]`), `"helpers":[],`, `"helpers":[],"helpers":[],`, 1),
	}
	for name, body := range bad {
		if rec := do(h, "POST", "/v1/store", body, nil); rec.Code != 400 {
			t.Errorf("%s: %d %s", name, rec.Code, rec.Body)
		}
	}
}

func TestStoreHelperErrorMapping(t *testing.T) {
	cases := []struct {
		name   string
		err    error
		status int
		code   string
		msg    string
	}{
		{"stale pin", errors.New("x"), 409, "conflict", "not the served version"},
		{"changed", errors.New("x"), 409, "conflict", "a helper changed during verification; retry"},
		{"corrupt", errors.New("x"), 500, "internal", "internal error"},
	}
	cases[0].err = errorsWrap(ErrHelperPinStale, "helper abc is not the served version; look it up again")
	cases[1].err = errorsWrap(catalog.ErrHelperChanged, "store")
	cases[2].err = errorsWrap(gate.ErrCorruptRendering, "served body stored under secret-looking text")
	for _, c := range cases {
		api := okAPI()
		api.store = func(context.Context, contract.Contract, vector.Suite, []byte, string) (StoreResult, error) {
			return StoreResult{}, c.err
		}
		h, _ := testHandler(api)
		rec := do(h, "POST", "/v1/store", storeBody("package main"), nil)
		msg := wantError(t, rec, c.status, c.code)
		if !strings.Contains(msg, c.msg) || strings.Contains(msg, "secret-looking") {
			t.Errorf("%s: message %q", c.name, msg)
		}
	}
}

func errorsWrap(sentinel error, text string) error { return &wrapped{sentinel, text} }

type wrapped struct {
	err  error
	text string
}

func (w *wrapped) Error() string { return w.err.Error() + ": " + w.text }
func (w *wrapped) Unwrap() error { return w.err }

func TestRenderingHelpersConditional(t *testing.T) {
	pins := []HelperRef{{Burrow: "string/x/convert@" + strings.Repeat("a", 64), Pin: "bv1-" + strings.Repeat("b", 64)}}
	bv := "bv1-" + strings.Repeat("c", 64)
	mk := func(withPins bool) *RenderingInfo {
		r := &RenderingInfo{Lang: "go", Version: 1, Body: "package main", BehaviorHash: "b", ContentHash: "c"}
		if withPins {
			r.Helpers, r.BundleVersion = pins, bv
		}
		return r
	}
	for _, withPins := range []bool{false, true} {
		api := okAPI()
		api.get = func(context.Context, string, string) (string, RenderingInfo, bool, error) {
			return "k@bc103e9a75b9", *mk(withPins), true, nil
		}
		api.lookup = func(context.Context, contract.Contract, string) (LookupResult, error) {
			c := textContract("String.X")
			return LookupResult{Outcome: "exact", Key: "k@bc103e9a75b9", Contract: &c, Rendering: mk(withPins)}, nil
		}
		api.start = func(context.Context, string, string) (BuildStart, error) {
			return BuildStart{Key: "k@bc103e9a75b9", Lang: "python", Status: "verified", Rendering: mk(withPins)}, nil
		}
		api.status = func(context.Context, string) (BuildInfo, error) {
			return BuildInfo{ID: "0123456789abcdef0123456789abcdef", Key: "k@bc103e9a75b9", Lang: "python", Status: "verified", Rendering: mk(withPins)}, nil
		}
		api.gen = func(context.Context, GenerateInput) (GenerateStartInfo, error) {
			return GenerateStartInfo{Key: "k@bc103e9a75b9", Status: "verified", Rendering: mk(withPins)}, nil
		}
		h, _ := testHandler(api)
		calls := map[string]*httpCall{
			"get":    {"GET", "/v1/functions/k@bc103e9a75b9/go", ""},
			"legacy": {"POST", "/v1/lookup", `{"contract":` + string(mustMarshal(t, textContract("String.X"))) + `}`},
			"build":  {"POST", "/v1/build", `{"key":"k@bc103e9a75b9","lang":"python"}`},
			"status": {"GET", "/v1/builds/0123456789abcdef0123456789abcdef", ""},
		}
		for name, c := range calls {
			rec := do(h, c.method, c.path, c.body, nil)
			if rec.Code != 200 {
				t.Errorf("%s: %d %s", name, rec.Code, rec.Body)
				continue
			}
			var m map[string]any
			json.Unmarshal(rec.Body.Bytes(), &m)
			r, _ := m["rendering"].(map[string]any)
			_, hasH := r["helpers"]
			_, hasB := r["bundle_version"]
			if hasH != withPins || hasB != withPins {
				t.Errorf("%s pins=%v: rendering %v", name, withPins, r)
			}
			if withPins && (r["bundle_version"] != bv || len(r["helpers"].([]any)) != 1) {
				t.Errorf("%s: rendering %v", name, r)
			}
		}
	}
}

type httpCall struct{ method, path, body string }

func TestBuildBundleRoot409(t *testing.T) {
	api := okAPI()
	api.start = func(context.Context, string, string) (BuildStart, error) {
		return BuildStart{}, build.ErrBundleNotTranslatable
	}
	h, _ := testHandler(api)
	rec := do(h, "POST", "/v1/build", `{"key":"k@bc103e9a75b9","lang":"python"}`, nil)
	msg := wantError(t, rec, 409, "conflict")
	if msg != "function's go rendering has helpers; bundles cannot be translated" {
		t.Fatalf("message %q", msg)
	}
}

// serviceBundle stores a helper and a root pinning it directly in the catalog and returns their keys.
func serviceBundle(t *testing.T, e *bundleEnv) (rootHash, helperID string, helperPin catalog.HelperPin, rootPin catalog.HelperPin) {
	t.Helper()
	hHash, hPin, hID := putFn(t, e.st, "String.PinsH", "package main // h\n")
	rHash, rPin, _ := putFn(t, e.st, "String.PinsR", "package main // r\n", hPin)
	_ = hHash
	return rHash, hID, hPin, rPin
}

func TestRenderingCarriesPins(t *testing.T) {
	e := newBundleEnv(t)
	ctx := context.Background()
	rHash, hID, hPin, rPin := serviceBundle(t, e)
	plain := newPlainFn(t, e)
	_, info, found, err := e.svc.Get(ctx, rHash, "go")
	if err != nil || !found {
		t.Fatalf("get: %v %v", found, err)
	}
	if len(info.Helpers) != 1 || info.Helpers[0] != (HelperRef{Burrow: hID, Pin: hPin.BundleVersion}) || info.BundleVersion != rPin.BundleVersion {
		t.Fatalf("get: %+v", info)
	}
	_, pinfo, found, err := e.svc.Get(ctx, plain, "go")
	if err != nil || !found || len(pinfo.Helpers) != 0 || pinfo.BundleVersion != "" {
		t.Fatalf("plain get: %+v %v %v", pinfo, found, err)
	}
	rc, err := e.st.Get(ctx, rHash)
	if err != nil {
		t.Fatal(err)
	}
	res, err := e.svc.LookupExact(ctx, rc, "go")
	if err != nil || res.Rendering == nil || len(res.Rendering.Helpers) != 1 || res.Rendering.BundleVersion != rPin.BundleVersion {
		t.Fatalf("lookup exact: %+v %v", res, err)
	}
}

// newPlainFn stores a function with no helpers and returns its hash.
func newPlainFn(t *testing.T, e *bundleEnv) string {
	t.Helper()
	h, _, _ := putFn(t, e.st, "String.NoPins", "package main // plain\n")
	return h
}

func TestStoreHelpersFieldReal(t *testing.T) {
	e := newBundleEnv(t)
	h, _ := testHandler(e.svc)
	in := e.input()
	body := func(helpers string) string {
		return `{"contract":` + string(mustMarshal(t, e.rootC)) + `,"vectors":` + string(mustMarshal(t, e.rootSuite)) + `,"body":` +
			string(mustMarshal(t, e.rootBody)) + `,"helpers":` + helpers + `}`
	}
	ref := `{"burrow":"` + in.Helpers[0].Burrow + `","pin":"` + in.Helpers[0].Pin + `"}`
	// malformed pin, a repeat and a stale pin write nothing
	for name, c := range map[string]struct {
		helpers string
		status  int
	}{
		"malformed pin": {`[{"burrow":"` + in.Helpers[0].Burrow + `","pin":"bv2-x"}]`, 400},
		"repeat":        {`[` + ref + `,` + ref + `]`, 400},
		"stale pin":     {`[{"burrow":"` + in.Helpers[0].Burrow + `","pin":"bv1-` + strings.Repeat("0", 64) + `"}]`, 409},
	} {
		rec := do(h, "POST", "/v1/store", body(c.helpers), nil)
		if rec.Code != c.status {
			t.Errorf("%s: %d %s", name, rec.Code, rec.Body)
		}
		e.nothingWritten(t, name)
	}
	rec := do(h, "POST", "/v1/store", body(`[`+ref+`]`), nil)
	if rec.Code != 200 {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	var out struct {
		Status        string      `json:"status"`
		Served        bool        `json:"served"`
		Helpers       []HelperRef `json:"helpers"`
		BundleVersion string      `json:"bundle_version"`
	}
	json.Unmarshal(rec.Body.Bytes(), &out)
	want, _ := gate.BundleVersionOf(shaHex(e.rootBody), []gate.BundleDep{{Hash: e.helperKey.Hash, Version: e.helperPin}})
	if out.Status != "verified" || !out.Served || len(out.Helpers) != 1 || out.Helpers[0] != in.Helpers[0] || out.BundleVersion != want {
		t.Fatalf("response %+v", out)
	}
}

func TestLookupBundleHitReal(t *testing.T) {
	e := newBundleEnv(t)
	ctx := context.Background()
	if res, err := e.svc.Store(ctx, e.input()); err != nil || res.Status != "verified" {
		t.Fatalf("store: %+v %v", res, err)
	}
	h, _ := testHandler(e.svc)
	req := `{"contract":` + string(mustMarshal(t, e.rootC)) + `,"vectors":` + string(mustMarshal(t, e.rootSuite[:3])) + `}`
	rec := do(h, "POST", "/v1/lookup", req, nil)
	if rec.Code != 200 {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	var m struct {
		Result string `json:"result"`
		Bundle struct {
			Version string `json:"version"`
			Files   []struct{ Path, Role string }
			Helpers []struct {
				ID, Version string
				Direct      bool
			}
		}
	}
	json.Unmarshal(rec.Body.Bytes(), &m)
	want, _ := gate.BundleVersionOf(shaHex(e.rootBody), []gate.BundleDep{{Hash: e.helperKey.Hash, Version: e.helperPin}})
	if m.Result != "hit" || m.Bundle.Version != want || len(m.Bundle.Helpers) != 1 || m.Bundle.Helpers[0].ID != e.helperID ||
		!m.Bundle.Helpers[0].Direct || len(m.Bundle.Files) != 4 || m.Bundle.Files[2].Role != "helper" || m.Bundle.Files[3].Role != "helper_glue" {
		t.Fatalf("hit %+v", m)
	}
	// the pinned lookup of the same bundle resolves
	pinned := strings.TrimSuffix(req, "}") + `,"burrow":"` + gate.BundleID(e.rootKey) + `","pin":"` + want + `"}`
	if rec := do(h, "POST", "/v1/lookup", pinned, nil); rec.Code != 200 || !strings.Contains(rec.Body.String(), `"result":"hit"`) {
		t.Fatalf("pinned: %d %s", rec.Code, rec.Body)
	}
}

func TestStartBuildRefusesBundleRoot(t *testing.T) {
	env := newBuildEnv(t, 1)
	ctx := context.Background()
	hHash, hPin, _ := putFn(t, env.st, "String.BuildPinsH", "package main // h\n")
	_ = hHash
	rHash, _, _ := putFn(t, env.st, "String.BuildPinsR", "package main // r\n", hPin)
	env.useRunner(func(context.Context, string) (build.Result, error) { t.Fatal("run called"); return build.Result{}, nil })
	_, err := env.svc.StartBuild(ctx, rHash, "python")
	if !errors.Is(err, build.ErrBundleNotTranslatable) || buildCount(t, env.pool) != 0 {
		t.Fatalf("err %v builds %d", err, buildCount(t, env.pool))
	}
}

// A pinned helper whose function row is gone is catalog corruption: 500, never a 404 for the root.
func TestRenderingMissingHelperFunction500(t *testing.T) {
	e := newBundleEnv(t)
	ctx := context.Background()
	rHash, _, hPin, _ := serviceBundle(t, e)
	conn, err := e.pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// the throwaway schema only: replica mode skips the foreign keys for this one connection
	_, err = conn.Exec(ctx, `set session_replication_role = replica`)
	if err == nil {
		_, err = conn.Exec(ctx, `delete from functions where intent_hash = $1`, hPin.Hash)
	}
	conn.Conn().Exec(ctx, `reset session_replication_role`)
	conn.Release()
	if err != nil {
		t.Skipf("cannot disable foreign keys on this database: %v", err)
	}
	rc, err := e.st.Get(ctx, rHash)
	if err != nil {
		t.Fatal(err)
	}
	h, _ := testHandler(e.svc)
	rec := do(h, "GET", "/v1/functions/"+rHash+"/go", "", nil)
	if msg := wantError(t, rec, 500, "internal"); msg != "internal error" {
		t.Errorf("GET message %q", msg)
	}
	rec = do(h, "POST", "/v1/lookup", `{"contract":`+string(mustMarshal(t, rc))+`}`, nil)
	if msg := wantError(t, rec, 500, "internal"); msg != "internal error" {
		t.Errorf("legacy lookup message %q", msg)
	}
}

// A suite that would retire a pinned rendering is a 409 that names nothing beyond a fixed text.
func TestStorePinnedHelperIs409(t *testing.T) {
	api := okAPI()
	hash := strings.Repeat("a", 64)
	api.store = func(context.Context, contract.Contract, vector.Suite, []byte, string) (StoreResult, error) {
		return StoreResult{}, errorsWrap(catalog.ErrPinnedHelper, "retire renderings "+hash+": secret body text")
	}
	h, _ := testHandler(api)
	rec := do(h, "POST", "/v1/store", storeBody("package main"), nil)
	msg := wantError(t, rec, 409, "conflict")
	if !strings.Contains(msg, "pinned as a helper") || strings.Contains(msg, hash) || strings.Contains(msg, "secret") {
		t.Fatalf("message %q", msg)
	}
}
