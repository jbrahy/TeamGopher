package gate

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/TeamGopher/burrow/contract"
	"github.com/TeamGopher/burrow/internal/localrun"
)

// hspec describes one helper function of a test closure.
type hspec struct {
	obj    string
	body   string
	req    []string
	direct bool
}

// helperFns builds the closure for specs with correct pins; the result is in spec order.
func helperFns(t *testing.T, specs ...hspec) []Helper {
	t.Helper()
	byObj := map[string]hspec{}
	for _, s := range specs {
		byObj[s.obj] = s
	}
	hash := map[string]string{}
	cons := map[string]contract.Contract{}
	for _, s := range specs {
		c := words("Text." + s.obj)
		k, err := c.Key()
		if err != nil {
			t.Fatal(err)
		}
		hash[s.obj], cons[s.obj] = k.Hash, c
	}
	vers := map[string]string{}
	var ver func(obj string) string
	ver = func(obj string) string {
		if v, ok := vers[obj]; ok {
			return v
		}
		s := byObj[obj]
		var deps []BundleDep
		for _, r := range s.req {
			deps = append(deps, BundleDep{Hash: hash[r], Version: ver(r)})
		}
		v, err := BundleVersionOf(sha(s.body), deps)
		if err != nil {
			t.Fatal(err)
		}
		vers[obj] = v
		return v
	}
	var out []Helper
	for _, s := range specs {
		k, _ := cons[s.obj].Key()
		h := Helper{Key: k, Contract: cons[s.obj], Version: 1, Body: s.body, ContentHash: sha(s.body), BehaviorHash: sha(s.body),
			Pin: ver(s.obj), Direct: s.direct}
		for _, r := range s.req {
			h.Requires = append(h.Requires, hash[r])
		}
		out = append(out, h)
	}
	return out
}

// bundleVersionOf is the root's bundle version over the direct helpers.
func bundleVersionFor(t *testing.T, rootBody string, helpers []Helper) string {
	t.Helper()
	var deps []BundleDep
	for _, h := range helpers {
		if h.Direct {
			deps = append(deps, BundleDep{Hash: h.Key.Hash, Version: h.Pin})
		}
	}
	v, err := BundleVersionOf(sha(rootBody), deps)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

// addBundle stores c served with body and the closure helpers.
func (m *memSource) addBundle(t *testing.T, c contract.Contract, body string, helpers []Helper) contract.IntentKey {
	t.Helper()
	k := m.add(t, c, body)
	m.served[k.Hash].Helpers = helpers
	return k
}

func TestBundleHitRunsHelpers(t *testing.T) {
	src := newMemSource()
	body := goBody("root")
	helpers := helperFns(t, hspec{obj: "One", body: goBody("one"), req: []string{"Two"}, direct: true}, hspec{obj: "Two", body: goBody("two")})
	k := src.addBundle(t, words("Text.Words"), body, helpers)
	r := newScript()
	r.bodies[body] = fieldsCount
	o := lookup(t, engine(src, r), request(t, words("Text.Words"), wordVectors))
	wantResult(t, o, "hit", "")
	if o.Winner.Key != k {
		t.Fatalf("winner %v", o.Winner.Key)
	}
	runs := r.runs()
	if len(runs) != 1 {
		t.Fatalf("%d runs", len(runs))
	}
	want := []string{"body.go", "go.mod", "main.go", "types.go"}
	for _, h := range helpers {
		want = append(want, "h/"+h.Key.Hash+"/body.go", "h/"+h.Key.Hash+"/types.go")
	}
	got := strings.Join(runs[0].files, ",")
	for _, f := range want {
		if !strings.Contains(got, f) {
			t.Errorf("project lacks %s: %s", f, got)
		}
	}
}

func TestBundleVersionInOutcomeAndTrail(t *testing.T) {
	src := newMemSource()
	body := goBody("root")
	helpers := helperFns(t, hspec{obj: "One", body: goBody("one"), direct: true})
	src.addBundle(t, words("Text.Words"), body, helpers)
	r := newScript()
	r.bodies[body] = fieldsCount
	o := lookup(t, engine(src, r), request(t, words("Text.Words"), wordVectors))
	wantResult(t, o, "hit", "")
	want := bundleVersionFor(t, body, helpers)
	plain, _ := BundleVersion(sha(body))
	c := o.Trail.Candidates[0]
	if o.BundleVersion != want || deref(c.BundleVersion) != want || want == plain {
		t.Fatalf("bundle version %q, trail %q, want %q (root-only %q)", o.BundleVersion, deref(c.BundleVersion), want, plain)
	}
	if deref(c.BodyBytes) != len(body)+len(helpers[0].Body) {
		t.Fatalf("body_bytes %d, want %d", deref(c.BodyBytes), len(body)+len(helpers[0].Body))
	}
}

func TestBodyBytesIsBundleBytes(t *testing.T) {
	s := &Served{Body: "abc", Helpers: []Helper{{Body: "de"}, {Body: "fghi"}}}
	if got := bundleBytes(s); got != 9 {
		t.Fatalf("bundleBytes = %d, want 9", got)
	}
	if got := bundleBytes(&Served{Body: "abc"}); got != 3 {
		t.Fatalf("self-contained bundleBytes = %d, want 3", got)
	}
}

func TestUnservableHelperIsServedFalse(t *testing.T) {
	src := newMemSource()
	body := goBody("root")
	helpers := helperFns(t, hspec{obj: "One", body: goBody("one"), direct: true})
	k := src.addBundle(t, words("Text.Words"), body, helpers)
	delete(src.served, k.Hash) // the source returns nil for a root whose closure is not served
	r := newScript()
	o := lookup(t, engine(src, r), request(t, words("Text.Words"), wordVectors))
	wantResult(t, o, "miss", "no_candidate")
	if c := o.Trail.Candidates[0]; c.Served || len(r.runs()) != 0 {
		t.Fatalf("candidate %+v runs %d", c, len(r.runs()))
	}
}

func TestCorruptHelperIsError(t *testing.T) {
	two := func() []Helper {
		return helperFns(t, hspec{obj: "One", body: goBody("one"), req: []string{"Two"}, direct: true}, hspec{obj: "Two", body: goBody("two")})
	}
	cases := map[string]func(h []Helper) []Helper{
		"helper body hash": func(h []Helper) []Helper { h[1].Body += "// tampered\n"; return h },
		"pin mismatch":     func(h []Helper) []Helper { h[1].Pin = "bv1-" + strings.Repeat("9", 64); return h },
		"cycle": func(h []Helper) []Helper {
			h[1].Requires = []string{h[0].Key.Hash}
			return h
		},
		"helper contract":  func(h []Helper) []Helper { h[0].Contract.Failures = []string{"extra"}; return h },
		"requires missing": func(h []Helper) []Helper { h[0].Requires = []string{strings.Repeat("c", 64)}; return h },
		"depth five": func([]Helper) []Helper {
			return helperFns(t,
				hspec{obj: "A", body: goBody("a"), req: []string{"B"}, direct: true}, hspec{obj: "B", body: goBody("b"), req: []string{"C"}},
				hspec{obj: "C", body: goBody("c"), req: []string{"D"}}, hspec{obj: "D", body: goBody("d"), req: []string{"E"}},
				hspec{obj: "E", body: goBody("e")})
		},
	}
	for name, mod := range cases {
		for _, pinned := range []bool{false, true} {
			src := newMemSource()
			body := goBody("root")
			helpers := mod(two())
			k := src.addBundle(t, words("Text.Words"), body, helpers)
			r := newScript()
			r.bodies[body] = fieldsCount
			req := request(t, words("Text.Words"), wordVectors)
			if pinned {
				req.Pin = &Pin{ID: BundleID(k), Version: bundleVersionFor(t, body, helpers)}
			}
			o, err := engine(src, r).Lookup(context.Background(), req)
			if !errors.Is(err, ErrCorruptRendering) || o.Result == "hit" || len(r.runs()) != 0 {
				t.Errorf("%s pinned=%v: err %v result %q runs %d", name, pinned, err, o.Result, len(r.runs()))
			}
		}
	}
}

func TestPinnedBundleResolves(t *testing.T) {
	src := newMemSource()
	body := goBody("root")
	helpers := helperFns(t, hspec{obj: "One", body: goBody("one"), direct: true})
	k := src.addBundle(t, words("Text.Words"), body, helpers)
	r := newScript()
	r.bodies[body] = fieldsCount
	req := request(t, words("Text.Words"), wordVectors)
	req.Pin = &Pin{ID: BundleID(k), Version: bundleVersionFor(t, body, helpers)}
	o := lookup(t, engine(src, r), req)
	wantResult(t, o, "hit", "")
	if o.BundleVersion != req.Pin.Version || o.Winner.FoundBy != "pinned" {
		t.Fatalf("outcome %+v", o)
	}
}

func TestPinnedBundleWrongVersion(t *testing.T) {
	src := newMemSource()
	body := goBody("root")
	helpers := helperFns(t, hspec{obj: "One", body: goBody("one"), direct: true})
	k := src.addBundle(t, words("Text.Words"), body, helpers)
	r := newScript()
	r.bodies[body] = fieldsCount
	rootOnly, _ := BundleVersion(sha(body))
	req := request(t, words("Text.Words"), wordVectors)
	req.Pin = &Pin{ID: BundleID(k), Version: rootOnly}
	o := lookup(t, engine(src, r), req)
	wantResult(t, o, "miss", "no_candidate")
	if len(r.runs()) != 0 {
		t.Fatal("ran a root-only pin of a bundle")
	}
}

func TestSmallestBundleCountsHelpers(t *testing.T) {
	src := newMemSource()
	short, medium := goBody("s"), goBody("a medium length self-contained body")
	long := goBody(strings.Repeat("a long helper ", 20))
	helpers := helperFns(t, hspec{obj: "Long", body: long, direct: true})
	kb := src.addBundle(t, words("Text.Tokens"), short, helpers)
	km := src.add(t, words("Text.Pieces"), medium)
	src.nominate(kb, km)
	r := newScript()
	r.bodies[short], r.bodies[medium] = fieldsCount, fieldsCount
	o := lookup(t, engine(src, r), request(t, words("Text.Words"), wordVectors))
	wantResult(t, o, "hit", "")
	if o.Winner.Key != km || deref(o.Trail.Verdict.Rule) != "smallest_bundle" {
		t.Fatalf("winner %v rule %v: the short root with a long helper must lose", o.Winner.Key, deref(o.Trail.Verdict.Rule))
	}
}

// The no-helper trail is byte-identical to the one the 4g engine produced (testdata/trail_zero_helper.json, written
// by the engine before Phase 4h).
func TestZeroHelperTrailUnchanged(t *testing.T) {
	src := newMemSource()
	body := goBody("exact")
	src.add(t, words("Text.Words"), body)
	r := newScript()
	r.bodies[body] = fieldsCount
	e := engine(src, r)
	e.Now = func() time.Time { return time.Unix(1700000000, 0) }
	o := lookup(t, e, request(t, words("Text.Words"), wordVectors))
	want, err := os.ReadFile(filepath.Join("testdata", "trail_zero_helper.json"))
	if err != nil {
		t.Fatal(err)
	}
	got, err := json.Marshal(o.Trail)
	if err != nil {
		t.Fatal(err)
	}
	if string(got)+"\n" != string(want) {
		t.Fatalf("trail changed:\n got %s\nwant %s", got, want)
	}
}

// A corrupt closure fails the lookup even when the candidate would fail the type gate.
func TestCorruptClosureBeforeTypeGate(t *testing.T) {
	src := newMemSource()
	helpers := helperFns(t, hspec{obj: "One", body: goBody("one"), direct: true})
	helpers[0].Body += "// tampered\n"
	other := contract.Contract{Verb: "Count", Object: "Text.Other", Inputs: []contract.Param{{Name: "n", Type: "int64"}},
		Outputs: []string{"int64"}, Effects: []string{}, Traits: []string{}, Failures: []string{}}
	k := src.addBundle(t, other, goBody("other"), helpers)
	src.nominate(k)
	r := newScript()
	o, err := engine(src, r).Lookup(context.Background(), request(t, words("Text.Words"), wordVectors))
	if !errors.Is(err, ErrCorruptRendering) || o.Result == "hit" || len(r.runs()) != 0 {
		t.Fatalf("err %v result %q runs %d", err, o.Result, len(r.runs()))
	}
}

// --- local runner: two roots with identical code apart from the helper they import ---

func trimHelpers(t *testing.T, obj, body string) ([]Helper, string) {
	t.Helper()
	c := contract.Contract{Verb: "Convert", Object: "String." + obj, Inputs: []contract.Param{{Name: "text", Type: "string"}},
		Outputs: []string{"string"}, Effects: []string{}, Traits: []string{}, Failures: []string{}}
	k, err := c.Key()
	if err != nil {
		t.Fatal(err)
	}
	return []Helper{{Key: k, Contract: c, Version: 1, Body: body, ContentHash: sha(body), BehaviorHash: sha(body),
		Pin: mustVersion(t, body), Direct: true}}, k.Hash
}

func mustVersion(t *testing.T, body string) string {
	t.Helper()
	v, err := BundleVersion(sha(body))
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func cleanContract(object string) contract.Contract {
	return contract.Contract{Verb: "Convert", Object: object, Inputs: []contract.Param{{Name: "text", Type: "string"}},
		Outputs: []string{"string"}, Effects: []string{}, Traits: []string{}, Failures: []string{}}
}

func rootImporting(hash string) string {
	return "package main\n\nimport h \"burrowfn/h/" + hash + "\"\n\nfunc Run(in In) (Out, error) {\n\to, err := h.Run(h.In{Text: in.Text})\n\tif err != nil {\n\t\treturn Out{}, err\n\t}\n\treturn Out{R0: o.R0}, nil\n}\n"
}

const (
	trimBody     = "package main\n\nimport \"strings\"\n\nfunc Run(in In) (Out, error) { return Out{R0: strings.TrimSpace(in.Text)}, nil }\n"
	trimLeftBody = "package main\n\nimport \"strings\"\n\nfunc Run(in In) (Out, error) { return Out{R0: strings.TrimLeft(in.Text, \" \\t\\n\")}, nil }\n"
)

func swapSource(t *testing.T) (*memSource, contract.IntentKey, contract.IntentKey) {
	t.Helper()
	src := newMemSource()
	hTrim, hashTrim := trimHelpers(t, "TrimBoth", trimBody)
	hLeft, hashLeft := trimHelpers(t, "TrimStart", trimLeftBody)
	kTrim := src.addBundle(t, cleanContract("Text.CleanedOne"), rootImporting(hashTrim), hTrim)
	kLeft := src.addBundle(t, cleanContract("Text.CleanedTwo"), rootImporting(hashLeft), hLeft)
	src.nominate(kTrim, kLeft)
	return src, kTrim, kLeft
}

func TestLocalBundleHelperSwapDistinguished(t *testing.T) {
	needLocalGo(t)
	r := &localrun.Runner{}
	defer r.Close()
	src, kTrim, _ := swapSource(t)
	req := request(t, cleanContract("Text.Clean"), `[{"input":["a "],"expect":{"output":["a"]}},{"input":[" b"],"expect":{"output":["b"]}}]`)
	o := lookup(t, engine(src, r), req)
	wantResult(t, o, "hit", "")
	if o.Winner.Key != kTrim || o.Trail.CrossCheck != nil {
		t.Fatalf("winner %v trail %s", o.Winner.Key, trailJSON(o.Trail))
	}
}

func TestLocalBundleHelperSwapAmbiguous(t *testing.T) {
	needLocalGo(t)
	r := &localrun.Runner{}
	defer r.Close()
	src, _, _ := swapSource(t)
	req := request(t, cleanContract("Text.Clean"), `[{"input":["a"],"expect":{"output":["a"]}},{"input":[" b"],"expect":{"output":["b"]}}]`)
	o := lookup(t, engine(src, r), req)
	wantResult(t, o, "miss", "ambiguous")
	if o.Trail.CrossCheck == nil || o.Trail.CrossCheck.Status != "disagree" {
		t.Fatalf("cross-check %+v", o.Trail.CrossCheck)
	}
}
