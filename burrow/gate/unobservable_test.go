package gate

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/TeamGopher/burrow/contract"
	"github.com/TeamGopher/burrow/plugin"
)

func outsOnly(outputs []string, failures ...string) contract.Contract {
	return contract.Contract{Verb: "Log", Object: "Log.Line", Inputs: []contract.Param{{Name: "text", Type: "string"}}, Outputs: outputs,
		Effects: []string{}, Traits: []string{}, Failures: failures}
}

// A contract is unobservable when no run of any body can differ in what the contract can see: it has outputs, every
// output type has exactly one value (the empty record, alone or only inside records), and it declares no failure.
func TestUnobservable(t *testing.T) {
	for name, tc := range map[string]struct {
		c    contract.Contract
		want bool
	}{
		"one empty record":          {outsOnly([]string{"record{}"}), true},
		"spelled differently":       {outsOnly([]string{" Record{ } "}), true},
		"two empty records":         {outsOnly([]string{"record{}", "record{}"}), true},
		"nested only empty records": {outsOnly([]string{"record{a:record{},b:record{c:record{}}}"}), true},
		"a failure is observable":   {outsOnly([]string{"record{}"}, "too_long"), false},
		"another output is":         {outsOnly([]string{"record{}", "string"}), false},
		"a record with a field is":  {outsOnly([]string{"record{a:int64}"}), false},
		"a record with a mixed one": {outsOnly([]string{"record{a:record{},b:bool}"}), false},
		"optional of empty is":      {outsOnly([]string{"optional<record{}>"}), false},
		"list of empty is":          {outsOnly([]string{"list<record{}>"}), false},
		"map of empty is":           {outsOnly([]string{"map<string,record{}>"}), false},
		"no outputs is unchanged":   {outsOnly(nil), false},
		"a scalar":                  {outsOnly([]string{"string"}), false},
		"an unparseable output":     {outsOnly([]string{"nonsense"}), false},
		"blank failure names are ignored (Validate refuses them before the engine)": {outsOnly([]string{"record{}"}, " "), true},
		"empty record input counts": {contract.Contract{Verb: "Log", Object: "Log.Line", Inputs: []contract.Param{{Name: "m", Type: "record{}"}}, Outputs: []string{"string"}}, false},
	} {
		if got := Unobservable(tc.c); got != tc.want {
			t.Errorf("%s: Unobservable = %v, want %v", name, got, tc.want)
		}
	}
}

func metricEmit() contract.Contract {
	return contract.Contract{Verb: "Emit", Object: "Metric.Emit", Inputs: []contract.Param{{Name: "name", Type: "string"}},
		Outputs: []string{"record{}"}, Effects: []string{}, Traits: []string{}, Failures: []string{}}
}

// The probe of the review: a different function with the same signature and an unobservable result must not win a
// lookup for Log.Line, whether the embedder nominates it or not.
func TestUnobservableLookupIgnoresNominees(t *testing.T) {
	src := newMemSource()
	other := goBody("metric emit")
	ok := src.add(t, metricEmit(), other)
	src.nominate(ok)
	r := newScript()
	r.bodies[other] = emptyRecord
	o := lookup(t, engine(src, r), request(t, logLine("Log.Line", "text"), logVectors))
	wantResult(t, o, "miss", "no_candidate")
	if src.nearestCalls != 0 {
		t.Errorf("the embedder was asked %d times for an unobservable contract", src.nearestCalls)
	}
	if len(r.runs()) != 0 {
		t.Errorf("a nominee ran %d times", len(r.runs()))
	}
	if o.Trail.Embedding != "skipped" || o.Trail.Note != UnobservableNote || len(o.Trail.Candidates) != 0 {
		t.Errorf("trail %s", trailJSON(o.Trail))
	}
	b, _ := o.Trail.Marshal()
	if !strings.Contains(string(b), `"note":"`+UnobservableNote+`"`) {
		t.Errorf("the trail JSON has no note: %s", b)
	}
}

// The exact key still hits, and the embedder is not asked.
func TestUnobservableExactStillHits(t *testing.T) {
	src := newMemSource()
	body := goBody("log exact")
	k := src.add(t, logLine("Log.Line", "text"), body)
	other := goBody("metric emit")
	src.nominate(src.add(t, metricEmit(), other))
	r := newScript()
	r.bodies[body], r.bodies[other] = emptyRecord, emptyRecord
	o := lookup(t, engine(src, r), request(t, logLine("Log.Line", "text"), logVectors))
	wantResult(t, o, "hit", "")
	if o.Winner.Key != k || o.Winner.FoundBy != "exact" || len(o.Trail.Candidates) != 1 || src.nearestCalls != 0 {
		t.Fatalf("winner %+v nearest calls %d trail %s", o.Winner, src.nearestCalls, trailJSON(o.Trail))
	}
	if o.Trail.Note != UnobservableNote {
		t.Errorf("note %q", o.Trail.Note)
	}
}

// A pinned lookup names its candidate: a pin is an explicit choice and is not limited to the exact key, so a pin to a
// same-signature function of another intent is considered, passes and is a hit (found_by pinned). The trail says why
// the vectors prove little (UnobservablePinnedNote).
func TestUnobservablePinnedStillConsidered(t *testing.T) {
	src := newMemSource()
	body := goBody("metric pinned")
	k := src.add(t, metricEmit(), body)
	r := newScript()
	r.bodies[body] = emptyRecord
	req := request(t, logLine("Log.Line", "text"), logVectors)
	req.Pin = &Pin{ID: BundleID(k), Version: mustBundleVersion(t, src, k)}
	o := lookup(t, engine(src, r), req)
	wantResult(t, o, "hit", "")
	if o.Winner.Key != k || o.Winner.FoundBy != "pinned" || o.Trail.Pinned == nil || !o.Trail.Pinned.Resolved ||
		len(o.Trail.Candidates) != 1 || src.nearestCalls != 0 {
		t.Fatalf("winner %+v trail %s", o.Winner, trailJSON(o.Trail))
	}
	if o.Trail.Note != UnobservablePinnedNote {
		t.Errorf("note %q, want %q", o.Trail.Note, UnobservablePinnedNote)
	}
	// An observable contract pinned the same way carries no note.
	obs := newMemSource()
	wbody := goBody("words pinned")
	wk := obs.add(t, words("Text.Words"), wbody)
	wr := newScript()
	wr.bodies[wbody] = fieldsCount
	wreq := request(t, words("Text.Words"), wordVectors)
	wreq.Pin = &Pin{ID: BundleID(wk), Version: mustBundleVersion(t, obs, wk)}
	if wo := lookup(t, engine(obs, wr), wreq); wo.Trail.Note != "" {
		t.Errorf("an observable pinned lookup has the note %q", wo.Trail.Note)
	}
}

func mustBundleVersion(t *testing.T, src *memSource, k contract.IntentKey) string {
	t.Helper()
	v, err := BundleVersion(src.served[k.Hash].ContentHash)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

// With an observable result (a declared failure, or another output) the normal path stays: the embedder nominates and
// a nominee that passes the vectors can win, and no note is written.
func TestObservableRecordOutputKeepsNormalPath(t *testing.T) {
	for name, build := range map[string]struct {
		want, cand contract.Contract
		vectors    string
		run        behavior
	}{
		"declared failure": {
			outsOnly([]string{"record{}"}, "too_long"), outsOnly([]string{"record{}"}, "too_long"),
			`[{"input":["a"],"expect":{"output":[{}]}},{"input":["b"],"expect":{"failure":"too_long"}}]`,
			func(_ int, in []json.RawMessage) plugin.Result {
				if string(in[0]) == `"b"` {
					return plugin.Result{Failure: "too_long"}
				}
				return out(map[string]any{})
			}},
		"another output": {
			outsOnly([]string{"record{}", "string"}), outsOnly([]string{"record{}", "string"}),
			`[{"input":["a"],"expect":{"output":[{},"a"]}}]`,
			func(_ int, in []json.RawMessage) plugin.Result {
				var s string
				_ = json.Unmarshal(in[0], &s)
				return out(map[string]any{}, s)
			}},
	} {
		src := newMemSource()
		cand := build.cand
		cand.Verb, cand.Object = "Emit", "Metric.Emit"
		body := goBody("nominee " + name)
		k := src.add(t, cand, body)
		src.nominate(k)
		r := newScript()
		r.bodies[body] = build.run
		o := lookup(t, engine(src, r), request(t, build.want, build.vectors))
		if src.nearestCalls != 1 || o.Trail.Note != "" || o.Trail.Embedding != "used" {
			t.Errorf("%s: nearest calls %d note %q embedding %q", name, src.nearestCalls, o.Trail.Note, o.Trail.Embedding)
		}
		wantResult(t, o, "hit", "")
		if o.Winner.FoundBy != "embedding" {
			t.Errorf("%s: winner %+v", name, o.Winner)
		}
	}
}
