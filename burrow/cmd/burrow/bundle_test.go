package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/TeamGopher/burrow/catalog"
	"github.com/TeamGopher/burrow/contract"
	"github.com/TeamGopher/burrow/gate"
	"github.com/TeamGopher/burrow/server"
	"github.com/TeamGopher/burrow/vector"
)

func TestVerifyHelpersFlag(t *testing.T) {
	for _, tc := range []struct {
		args []string
		ok   bool
	}{
		{[]string{"verify", "--helpers", "h.json", "k", "b"}, true},
		{[]string{"verify", "--lang", "go", "--helpers", "h.json", "k", "b"}, true},
		{[]string{"verify", "--helpers", "h.json", "--lang", "go", "k", "b"}, true},
		{[]string{"verify", "--helpers", "h.json", "k"}, false},
		{[]string{"verify", "--helpers", "", "k", "b"}, false},
		{[]string{"verify", "--helpers"}, false},
		{[]string{"verify", "--helpers", "a", "--helpers", "b", "k", "b"}, false},
		{[]string{"verify", "--lang", "go", "--lang", "go", "k", "b"}, false},
		{[]string{"verify", "k", "--helpers", "h.json", "b"}, false},
		{[]string{"verify", "--bogus", "x", "k", "b"}, false},
	} {
		if got := validArgs(tc.args); got != tc.ok {
			t.Errorf("validArgs(%v) = %v, want %v", tc.args, got, tc.ok)
		}
	}
	var out, errb bytes.Buffer
	if code := run([]string{"verify", "--helpers", "h.json", "k"}, &out, &errb); code != 2 ||
		!strings.Contains(errb.String(), "  verify [--lang L] [--helpers <helpers.json>] <key> <body>") ||
		!strings.Contains(errb.String(), "  bundle <key>") {
		t.Fatalf("usage: exit %d stderr %q", code, errb.String())
	}
	// the helpers file is read before the database is touched, and a bad one names the problem
	t.Setenv("BURROW_DSN", "")
	dir := t.TempDir()
	write := func(name, body string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	id, pin := "string/x/convert@"+strings.Repeat("a", 64), "bv1-"+strings.Repeat("b", 64)
	for name, body := range map[string]string{
		"unknown field": `[{"burrow":"` + id + `","pin":"` + pin + `","extra":1}]`,
		"case variant":  `[{"Burrow":"` + id + `","pin":"` + pin + `"}]`,
		"missing pin":   `[{"burrow":"` + id + `"}]`,
		"not an array":  `{"burrow":"` + id + `"}`,
		"empty":         `[]`,
		"not json":      `x`,
	} {
		var out, errb bytes.Buffer
		code := run([]string{"verify", "--helpers", write(name+".json", body), "k@abcdefabcdef", "b.go"}, &out, &errb)
		if code != 1 || out.Len() != 0 || !strings.HasPrefix(errb.String(), "burrow: ") || strings.Contains(errb.String(), "BURROW_DSN") {
			t.Errorf("%s: exit %d stdout %q stderr %q", name, code, out.String(), errb.String())
		}
	}
	good := write("good.json", `[{"burrow":"`+id+`","pin":"`+pin+`"}]`)
	refs, err := readHelpersFile(good)
	if err != nil || len(refs) != 1 || refs[0] != (server.HelperRef{Burrow: id, Pin: pin}) {
		t.Fatalf("readHelpersFile: %+v %v", refs, err)
	}
	// helpers are Go only
	out.Reset()
	errb.Reset()
	if code := run([]string{"verify", "--lang", "python", "--helpers", good, "k@abcdefabcdef", "b.go"}, &out, &errb); code != 1 ||
		!strings.Contains(errb.String(), "helpers require lang") {
		t.Fatalf("non-go: exit %d stderr %q", code, errb.String())
	}
}

func hitResult(helpers int) server.GateResult {
	rule := "only_pass"
	bv := "bv1-" + strings.Repeat("a", 64)
	res := server.GateResult{Key: "text/words/count@d10b1d2a09aa"}
	res.Outcome.Result, res.Outcome.BundleVersion = "hit", bv
	res.Outcome.Trail.Verdict.Rule = &rule
	res.Outcome.Trail.Candidates = []gate.TrailCandidate{{Key: res.Key, FoundBy: "exact", Served: true, TypeGate: "pass", Prefilter: "skipped",
		VectorGate: gate.VectorGate{Status: "pass", Passed: 3, Total: 3}}}
	if helpers > 0 {
		res.Outcome.Rendering = &gate.Served{}
		for i := 0; i < helpers; i++ {
			res.Outcome.Rendering.Helpers = append(res.Outcome.Rendering.Helpers, gate.Helper{})
		}
	}
	return res
}

func TestLookupNoHelpersOutputUnchanged(t *testing.T) {
	want := "hit text/words/count@d10b1d2a09aa bv1-" + strings.Repeat("a", 64) + " rule=only_pass\n" +
		"exact 0 text/words/count@d10b1d2a09aa served=true type=pass prefilter=skipped vectors=pass 3/3\n"
	if got := gateText(hitResult(0)); got != want {
		t.Fatalf("got %q want %q", got, want)
	}
	// a hit whose rendering is self-contained prints no helpers line either
	r := hitResult(0)
	r.Outcome.Rendering = &gate.Served{}
	if got := gateText(r); got != want {
		t.Fatalf("empty closure: %q", got)
	}
}

func TestLookupPrintsHelpers(t *testing.T) {
	got := gateText(hitResult(2))
	lines := strings.Split(strings.TrimSuffix(got, "\n"), "\n")
	if len(lines) != 3 || !strings.HasPrefix(lines[0], "hit ") || lines[1] != "helpers 2 bv1-"+strings.Repeat("a", 64) {
		t.Fatalf("got %q", got)
	}
	// a miss never prints helpers
	miss := hitResult(2)
	miss.Outcome.Result, miss.Outcome.Reason = "miss", "all_failed"
	if strings.Contains(gateText(miss), "helpers") {
		t.Fatalf("miss prints helpers: %q", gateText(miss))
	}
}

func cmdSha(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// cmdPutFn stores a function with a verified body and pins; it returns its hash, key and the pin a parent stores.
func cmdPutFn(t *testing.T, st *catalog.Store, object, body string, pins ...catalog.HelperPin) (string, contract.IntentKey, catalog.HelperPin) {
	t.Helper()
	ctx := context.Background()
	c := contract.Contract{Verb: "Convert", Object: object, Inputs: []contract.Param{{Name: "text", Type: "string"}}, Outputs: []string{"string"}}
	key, _, err := st.Put(ctx, c)
	if err != nil {
		t.Fatal(err)
	}
	suite := vector.Suite{{Name: "v", Category: "happy", Input: []jsonRaw{jsonRaw(`"x"`)}, Expect: vector.Expect{Output: []jsonRaw{jsonRaw(`"x"`)}}}}
	if err := st.PutVectors(ctx, key.Hash, suite); err != nil {
		t.Fatal(err)
	}
	var deps []gate.BundleDep
	for _, p := range pins {
		deps = append(deps, gate.BundleDep{Hash: p.Hash, Version: p.BundleVersion})
	}
	bv, err := gate.BundleVersionOf(cmdSha(body), deps)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	stored, err := st.Vectors(ctx, key.Hash)
	if err != nil {
		t.Fatal(err)
	}
	sj, err := jsonMarshal(stored)
	if err != nil {
		t.Fatal(err)
	}
	v, err := st.PutRendering(ctx, catalog.Rendering{IntentHash: key.Hash, Lang: "go", Body: body, BehaviorHash: strings.Repeat("a", 64),
		Status: "verified", VerifiedAt: &now, SuiteJSON: sj, Helpers: pins})
	if err != nil {
		t.Fatal(err)
	}
	return key.Hash, key, catalog.HelperPin{Hash: key.Hash, Version: v, ContentHash: cmdSha(body), BundleVersion: bv}
}

func TestBundleCommandTree(t *testing.T) {
	st := newCmdStore(t)
	_, dKey, dPin := cmdPutFn(t, st, "String.TreeD", "package main // d\n")
	_, bKey, bPin := cmdPutFn(t, st, "String.TreeB", "package main // b\n", dPin)
	_, cKey, cPin := cmdPutFn(t, st, "String.TreeC", "package main // c\n", dPin)
	_, rKey, rPin := cmdPutFn(t, st, "String.TreeRoot", "package main // r\n", bPin, cPin)
	out, err := bundleOutput(context.Background(), st, rKey.String())
	if err != nil {
		t.Fatal(err)
	}
	line := func(depth int, k contract.IntentKey, v int, bv string) string {
		return strings.Repeat("  ", depth) + itoa(depth) + " " + k.String() + " v" + itoa(v) + " " + bv + "\n"
	}
	want := line(0, rKey, 1, rPin.BundleVersion)
	// direct helpers first (depth 1) in hash order, the shared leaf once at its longest depth (2)
	first, second := bKey, cKey
	fp, sp := bPin, cPin
	if cKey.Hash < bKey.Hash {
		first, second, fp, sp = cKey, bKey, cPin, bPin
	}
	want += line(1, first, 1, fp.BundleVersion) + line(1, second, 1, sp.BundleVersion) + line(2, dKey, 1, dPin.BundleVersion) + "pinned_by 0\n"
	if out != want {
		t.Fatalf("got:\n%s\nwant:\n%s", out, want)
	}
}

func TestBundleCommandPinnedBy(t *testing.T) {
	st := newCmdStore(t)
	_, hKey, hPin := cmdPutFn(t, st, "String.PinnedH", "package main // h\n")
	cmdPutFn(t, st, "String.PinnedR1", "package main // r1\n", hPin)
	cmdPutFn(t, st, "String.PinnedR2", "package main // r2\n", hPin)
	out, err := bundleOutput(context.Background(), st, hKey.String())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(out, "pinned_by 2\n") || !strings.HasPrefix(out, "0 "+hKey.String()+" v1 "+hPin.BundleVersion+"\n") {
		t.Fatalf("got %q", out)
	}
}

func TestBundleCommandMissing(t *testing.T) {
	st := newCmdStore(t)
	ctx := context.Background()
	c := contract.Contract{Verb: "Convert", Object: "String.NoRendering", Inputs: []contract.Param{{Name: "text", Type: "string"}}, Outputs: []string{"string"}}
	key, _, err := st.Put(ctx, c)
	if err != nil {
		t.Fatal(err)
	}
	_, err = bundleOutput(ctx, st, key.String())
	var ns *notServedError
	if !errors.As(err, &ns) || exitCodeFor(err) != exitMiss {
		t.Fatalf("err %v exit %d", err, exitCodeFor(err))
	}
}

type jsonRaw = json.RawMessage

func jsonMarshal(v any) ([]byte, error) { return json.Marshal(v) }

func itoa(n int) string { return strconv.Itoa(n) }
