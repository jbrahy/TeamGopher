package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/TeamGopher/burrow/catalog"
	"github.com/TeamGopher/burrow/contract"
	"github.com/TeamGopher/burrow/gate"
	"github.com/TeamGopher/burrow/server"
	"github.com/TeamGopher/burrow/vector"
	"github.com/TeamGopher/burrow/web/browse"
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

// cmdRunEnv points run() at the schema of st's pool.
func cmdRunEnv(t *testing.T, pool interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}) {
	t.Helper()
	var schema string
	if err := pool.QueryRow(context.Background(), `select current_schema()`).Scan(&schema); err != nil {
		t.Fatal(err)
	}
	t.Setenv("BURROW_DSN", os.Getenv("BURROW_TEST_DSN"))
	t.Setenv("PGOPTIONS", "-c search_path="+schema+",public")
}

func TestBundleCommandCorruptClosure(t *testing.T) {
	for name, corrupt := range map[string]func(t *testing.T, pool *pgxpool.Pool, hashes map[string]string){
		"tampered edge": func(t *testing.T, pool *pgxpool.Pool, h map[string]string) {
			if _, err := pool.Exec(context.Background(), `update rendering_helpers set helper_content_hash = repeat('7', 64) where helper_hash = $1`, h["f4"]); err != nil {
				t.Fatal(err)
			}
		},
		"over deep": func(t *testing.T, pool *pgxpool.Pool, h map[string]string) {},
	} {
		st, pool := newCmdStorePool(t)
		// a chain of five below the root: root -> f0 -> f1 -> f2 -> f3 -> f4
		hashes := map[string]string{}
		var pin *catalog.HelperPin
		var last contract.IntentKey
		for i := 4; i >= 0; i-- {
			var pins []catalog.HelperPin
			if pin != nil {
				pins = []catalog.HelperPin{*pin}
			}
			name := "f" + strconv.Itoa(i)
			h, k, p := cmdPutFn(t, st, "String.Deep"+strconv.Itoa(i), "package main // "+name+"\n", pins...)
			hashes[name] = h
			pin, last = &p, k
		}
		_, rKey, _ := cmdPutFn(t, st, "String.DeepRoot", "package main // root\n", *pin)
		_ = last
		corrupt(t, pool, hashes)
		out, err := bundleOutput(context.Background(), st, rKey.String())
		if err == nil || out != "" {
			t.Errorf("%s: output %q err %v", name, out, err)
		}
		if exitCodeFor(err) == 0 || strings.Contains(fmt.Sprint(err), "package main") {
			t.Errorf("%s: exit %d err %v", name, exitCodeFor(err), err)
		}
		cmdRunEnv(t, pool)
		var stdout, stderr bytes.Buffer
		if code := run([]string{"bundle", rKey.String()}, &stdout, &stderr); code == 0 || stdout.Len() != 0 || !strings.HasPrefix(stderr.String(), "burrow: ") {
			t.Errorf("%s: run exit %d stdout %q stderr %q", name, code, stdout.String(), stderr.String())
		}
	}
}

func TestBundleCommandDiamondRootPinsLeaf(t *testing.T) {
	st := newCmdStore(t)
	_, dKey, dPin := cmdPutFn(t, st, "String.DiaD", "package main // d\n")
	_, bKey, bPin := cmdPutFn(t, st, "String.DiaB", "package main // b\n", dPin)
	_, rKey, rPin := cmdPutFn(t, st, "String.DiaRoot", "package main // r\n", bPin, dPin)
	out, err := bundleOutput(context.Background(), st, rKey.String())
	if err != nil {
		t.Fatal(err)
	}
	want := "0 " + rKey.String() + " v1 " + rPin.BundleVersion + "\n" +
		"  1 " + bKey.String() + " v1 " + bPin.BundleVersion + "\n" +
		"    2 " + dKey.String() + " v1 " + dPin.BundleVersion + "\n" + "pinned_by 0\n"
	if out != want {
		t.Fatalf("got:\n%s\nwant:\n%s", out, want)
	}
}

func TestBundleCommandNotServedThroughRun(t *testing.T) {
	st, pool := newCmdStorePool(t)
	ctx := context.Background()
	cmdRunEnv(t, pool)
	plain := contract.Contract{Verb: "Convert", Object: "String.OnlyContract", Inputs: []contract.Param{{Name: "text", Type: "string"}}, Outputs: []string{"string"}}
	k1, _, err := st.Put(ctx, plain)
	if err != nil {
		t.Fatal(err)
	}
	cand := plain
	cand.Object = "String.OnlyCandidate"
	k2, _, err := st.Put(ctx, cand)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `insert into renderings (intent_hash, lang, version, body, content_hash, behavior_hash, status)
		values ($1, 'go', 1, 'package main', repeat('c', 64), repeat('b', 64), 'candidate')`, k2.Hash); err != nil {
		t.Fatal(err)
	}
	for name, key := range map[string]string{"no rendering": k1.String(), "only a candidate": k2.String()} {
		var stdout, stderr bytes.Buffer
		if code := run([]string{"bundle", key}, &stdout, &stderr); code != 4 || stdout.Len() != 0 || !strings.Contains(stderr.String(), "no served go rendering") {
			t.Errorf("%s: exit %d stdout %q stderr %q", name, code, stdout.String(), stderr.String())
		}
	}
}

func TestVerifyOutputStalePinRefused(t *testing.T) {
	st, pool := newCmdStorePool(t)
	ctx := context.Background()
	_, hKey, hPin := cmdPutFn(t, st, "String.StaleH", "package main // h\n")
	rHash, rKey, _ := cmdPutFn(t, st, "String.StaleR", "package main // plain root\n")
	body := filepath.Join(t.TempDir(), "root.go")
	src := "package main\n\nimport h \"burrowfn/h/" + hKey.Hash + "\"\n\nfunc Run(in In) (Out, error) {\n\to, err := h.Run(h.In{Text: in.Text})\n\treturn Out{R0: o.R0}, err\n}\n"
	if err := os.WriteFile(body, []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}
	stale := []byte(hPin.BundleVersion)
	stale[len(stale)-1] ^= 1 // flips between 0-9 and a-f neighbors: still hex, no longer the served version
	if stale[len(stale)-1] > 'f' || (stale[len(stale)-1] > '9' && stale[len(stale)-1] < 'a') {
		stale[len(stale)-1] = '0'
	}
	if string(stale) == hPin.BundleVersion {
		stale[len(stale)-1] = '1'
	}
	_, err := verifyOutput(ctx, pool, rKey.String(), body, "go", []server.HelperRef{{Burrow: gate.BundleID(hKey), Pin: string(stale)}})
	if !errors.Is(err, server.ErrHelperPinStale) {
		t.Fatalf("err %v", err)
	}
	var n int
	if err := pool.QueryRow(ctx, `select count(*) from renderings where intent_hash = $1`, rHash).Scan(&n); err != nil || n != 1 {
		t.Fatalf("root renderings %d (%v), want 1", n, err)
	}
}

func TestHelpersFileLimits(t *testing.T) {
	t.Setenv("BURROW_DSN", "")
	dir := t.TempDir()
	big := filepath.Join(dir, "big.json")
	if err := os.WriteFile(big, bytes.Repeat([]byte(" "), server.MaxBodyBytes+1), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, path := range map[string]string{"oversized": big, "device": "/dev/zero", "directory": dir} {
		var stdout, stderr bytes.Buffer
		code := run([]string{"verify", "--helpers", path, "k@abcdefabcdef", "b.go"}, &stdout, &stderr)
		if code != 2 || stdout.Len() != 0 || !strings.HasPrefix(stderr.String(), "burrow: ") {
			t.Errorf("%s: exit %d stdout %q stderr %q", name, code, stdout.String(), stderr.String())
		}
	}
}

// bundleOutput reports a corrupt closure as such and anything else as itself.
func TestBundleOutputErrorClasses(t *testing.T) {
	st := newCmdStore(t)
	_, dKey, dPin := cmdPutFn(t, st, "String.ClassD", "package main // d\n")
	_, rKey, _ := cmdPutFn(t, st, "String.ClassR", "package main // r\n", dPin)
	_ = dKey
	ctx := context.Background()
	db := errors.New("connection reset")
	for name, c := range map[string]struct {
		err     error
		corrupt bool
	}{
		"database error":  {db, false},
		"timeout":         {context.DeadlineExceeded, false},
		"corrupt closure": {fmt.Errorf("served x: %w: edge", gate.ErrCorruptRendering), true},
	} {
		out, err := bundleOutputWith(ctx, st, rKey.String(), func(context.Context, string) (*gate.Served, error) { return nil, c.err })
		if out != "" || err == nil || errors.Is(err, errBundleCorrupt) != c.corrupt || (!c.corrupt && !errors.Is(err, c.err)) {
			t.Errorf("%s: out %q err %v", name, out, err)
		}
	}
}

// burrow get prints a bundle root's body with its pins (ruling H14), the body alone on stdout.
func TestGetPrintsPinsOfABundleRoot(t *testing.T) {
	st, pool := newCmdStorePool(t)
	_, hKey, hPin := cmdPutFn(t, st, "String.GetH", "package main // h\n")
	_, rKey, rPin := cmdPutFn(t, st, "String.GetR", "package main // r\n", hPin)
	plainHash, plainKey, _ := cmdPutFn(t, st, "String.GetPlain", "package main // plain\n")
	_ = plainHash
	cmdRunEnv(t, pool)
	var stdout, stderr bytes.Buffer
	if code := run([]string{"get", rKey.String(), "go"}, &stdout, &stderr); code != 0 {
		t.Fatalf("exit %d stderr %q", code, stderr.String())
	}
	if stdout.String() != "package main // r\n" {
		t.Fatalf("stdout %q: the body must stay alone on stdout", stdout.String())
	}
	want := "bundle_version " + rPin.BundleVersion + "\nhelper " + gate.BundleID(hKey) + " " + hPin.BundleVersion + "\n"
	if stderr.String() != want {
		t.Fatalf("stderr %q, want %q", stderr.String(), want)
	}
	// a self-contained body prints exactly as before
	stdout.Reset()
	stderr.Reset()
	if code := run([]string{"get", plainKey.String(), "go"}, &stdout, &stderr); code != 0 || stdout.String() != "package main // plain\n" || stderr.Len() != 0 {
		t.Fatalf("plain: exit %d stdout %q stderr %q", code, stdout.String(), stderr.String())
	}
}

// treeText prints a web function detail's bundle tree in the form `burrow bundle` prints.
func treeText(d browse.FunctionDetail) string {
	var b strings.Builder
	for _, n := range d.Tree {
		fmt.Fprintf(&b, "%s%d %s v%d %s\n", strings.Repeat("  ", n.Depth), n.Depth, n.Key, n.Version, n.BundleVersion)
	}
	fmt.Fprintf(&b, "pinned_by %d\n", d.PinnedBy)
	if d.TreeState == browse.TreeClosureNotServed {
		b.WriteString("closure_not_served\n")
	}
	return b.String()
}

// The web browser's bundle tree is the same tree `burrow bundle` prints, in every state it can be in.
func TestWebTreeMatchesBundleCommand(t *testing.T) {
	ctx := context.Background()
	detail := func(t *testing.T, pool *pgxpool.Pool, key string) browse.FunctionDetail {
		t.Helper()
		d, err := browse.New(pool).FunctionDetail(ctx, key)
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	t.Run("served diamond", func(t *testing.T) {
		st, pool := newCmdStorePool(t)
		_, _, dPin := cmdPutFn(t, st, "String.WtD", "package main // d\n")
		_, _, bPin := cmdPutFn(t, st, "String.WtB", "package main // b\n", dPin)
		_, _, cPin := cmdPutFn(t, st, "String.WtC", "package main // c\n", dPin)
		_, rKey, _ := cmdPutFn(t, st, "String.WtRoot", "package main // r\n", bPin, cPin)
		want, err := bundleOutput(ctx, st, rKey.String())
		if err != nil {
			t.Fatal(err)
		}
		d := detail(t, pool, rKey.String())
		if d.TreeState != browse.TreeServed || treeText(d) != want {
			t.Fatalf("web:\n%s\nstate %s\nbundle:\n%s", treeText(d), d.TreeState, want)
		}
	})
	t.Run("pinned_by on a helper", func(t *testing.T) {
		st, pool := newCmdStorePool(t)
		_, hKey, hPin := cmdPutFn(t, st, "String.WtH", "package main // h\n")
		cmdPutFn(t, st, "String.WtP1", "package main // p1\n", hPin)
		cmdPutFn(t, st, "String.WtP2", "package main // p2\n", hPin)
		want, err := bundleOutput(ctx, st, hKey.String())
		if err != nil {
			t.Fatal(err)
		}
		if got := treeText(detail(t, pool, hKey.String())); got != want || !strings.Contains(got, "pinned_by 2") {
			t.Fatalf("web:\n%s\nbundle:\n%s", got, want)
		}
	})
	t.Run("closure not served", func(t *testing.T) {
		st, pool := newCmdStorePool(t)
		hHash, _, hPin := cmdPutFn(t, st, "String.WtNsH", "package main // h\n")
		_, rKey, _ := cmdPutFn(t, st, "String.WtNsR", "package main // r\n", hPin)
		if _, err := pool.Exec(ctx, `update test_vectors set source = 'model', proposer = 'fake-model' where intent_hash = $1`, hHash); err != nil {
			t.Fatal(err)
		}
		want, err := bundleOutput(ctx, st, rKey.String())
		if err != nil || !strings.HasSuffix(want, "closure_not_served\n") {
			t.Fatalf("bundle: %q %v", want, err)
		}
		d := detail(t, pool, rKey.String())
		if d.TreeState != browse.TreeClosureNotServed || treeText(d) != want {
			t.Fatalf("web:\n%s\nstate %s\nbundle:\n%s", treeText(d), d.TreeState, want)
		}
	})
	t.Run("no served rendering", func(t *testing.T) {
		st, pool := newCmdStorePool(t)
		hash, key, _ := cmdPutFn(t, st, "String.WtNone", "package main // x\n")
		if _, err := pool.Exec(ctx, `update test_vectors set source = 'model', proposer = 'fake-model' where intent_hash = $1`, hash); err != nil {
			t.Fatal(err)
		}
		var nse *notServedError
		if _, err := bundleOutput(ctx, st, key.String()); !errors.As(err, &nse) {
			t.Fatalf("bundle: %v", err)
		}
		if d := detail(t, pool, key.String()); d.TreeState != browse.TreeNone || len(d.Tree) != 0 {
			t.Fatalf("web: state %s tree %+v", d.TreeState, d.Tree)
		}
	})
	for name, corrupt := range map[string]func(t *testing.T, pool *pgxpool.Pool, leaf string){
		"tampered edge": func(t *testing.T, pool *pgxpool.Pool, leaf string) {
			if _, err := pool.Exec(ctx, `update rendering_helpers set helper_content_hash = repeat('7', 64) where helper_hash = $1`, leaf); err != nil {
				t.Fatal(err)
			}
		},
		"over deep": func(*testing.T, *pgxpool.Pool, string) {},
		"tampered body": func(t *testing.T, pool *pgxpool.Pool, leaf string) {
			if _, err := pool.Exec(ctx, `update renderings set body = body || '// x' where intent_hash = $1`, leaf); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			st, pool := newCmdStorePool(t)
			var pin *catalog.HelperPin
			var leaf string
			for i := 4; i >= 0; i-- {
				var pins []catalog.HelperPin
				if pin != nil {
					pins = []catalog.HelperPin{*pin}
				}
				h, _, p := cmdPutFn(t, st, "String.WtDeep"+strconv.Itoa(i), "package main // f"+strconv.Itoa(i)+"\n", pins...)
				if i == 4 {
					leaf = h
				}
				pin = &p
			}
			_, rKey, _ := cmdPutFn(t, st, "String.WtDeepRoot", "package main // root\n", *pin)
			corrupt(t, pool, leaf)
			if _, err := bundleOutput(ctx, st, rKey.String()); err == nil || !errors.Is(err, errBundleCorrupt) {
				t.Fatalf("bundle: %v, want the integrity error", err)
			}
			if d := detail(t, pool, rKey.String()); d.TreeState != browse.TreeCorrupt || d.TreeNote == "" {
				t.Fatalf("web: state %s note %q", d.TreeState, d.TreeNote)
			}
		})
	}
}
