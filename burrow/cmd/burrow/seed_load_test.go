package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/TeamGopher/burrow/catalog"
	"github.com/TeamGopher/burrow/contract"
	"github.com/TeamGopher/burrow/seed"
	"github.com/TeamGopher/burrow/server"
	"github.com/TeamGopher/burrow/vector"
)

// fakeTarget is a seedTarget over a map; Store marks a verified result served.
type fakeTarget struct {
	served   map[string]fakeServed // by intent hash
	storeFn  func(c contract.Contract, body []byte) (server.StoreResult, error)
	stores   []string
	storeCtx []context.Context
	// suiteDiffers lists hashes whose served suite differs from the library's.
	suiteDiffers map[string]bool
}

func (f *fakeTarget) SameSuite(ctx context.Context, hash string, suite vector.Suite) (bool, error) {
	return !f.suiteDiffers[hash], nil
}

type fakeServed struct {
	version int
	body    string
}

func (f *fakeTarget) Served(ctx context.Context, hash string) (int, string, bool, error) {
	s, ok := f.served[hash]
	return s.version, s.body, ok, nil
}

func (f *fakeTarget) Store(ctx context.Context, c contract.Contract, suite vector.Suite, body []byte) (server.StoreResult, error) {
	k, _ := c.Key()
	f.stores = append(f.stores, k.String())
	f.storeCtx = append(f.storeCtx, ctx)
	if f.storeFn != nil {
		return f.storeFn(c, body)
	}
	res := server.StoreResult{Key: k.String(), Status: "verified", Version: 1, Behavior: "abcdef012345", Embedded: true, Served: true}
	if f.served == nil {
		f.served = map[string]fakeServed{}
	}
	f.served[k.Hash] = fakeServed{1, string(body)}
	return res, nil
}

func seedFakeDeps(t *testing.T, tgt seedTarget, la func() (float64, error), sleeps *[]time.Duration) seedDeps {
	t.Helper()
	opened := 0
	t.Cleanup(func() {
		if opened > 1 {
			t.Errorf("target opened %d times", opened)
		}
	})
	return seedDeps{
		open:    func(ctx context.Context) (seedTarget, func(), error) { opened++; return tgt, func() {}, nil },
		loadavg: la,
		sleep: func(ctx context.Context, d time.Duration) bool {
			if sleeps != nil {
				*sleeps = append(*sleeps, d)
			}
			return ctx.Err() == nil
		},
	}
}

func idle() (float64, error) { return 0.1, nil }

func mustSeedOpts(t *testing.T, args ...string) seedOpts {
	t.Helper()
	o, ok := parseSeedArgs(args)
	if !ok {
		t.Fatalf("args %v rejected", args)
	}
	return o
}

func runLoad(t *testing.T, deps seedDeps, args ...string) (int, string, string) {
	t.Helper()
	var out, errb bytes.Buffer
	code := seedRun(context.Background(), mustSeedOpts(t, args...), deps, &out, &errb)
	return code, out.String(), errb.String()
}

func goodHash(t *testing.T, root string) string {
	t.Helper()
	c, err := loadContract(filepath.Join(root, filepath.FromSlash(seedPath), "contract.json"))
	if err != nil {
		t.Fatal(err)
	}
	k, _ := c.Key()
	return k.Hash
}

func TestSeedSelect(t *testing.T) {
	entries := []seed.Entry{
		{Function: seed.Function{Path: "a/one", Batch: 1}},
		{Function: seed.Function{Path: "a/two", Batch: 1, Calibration: true}},
		{Function: seed.Function{Path: "a/three", Batch: 1, Dropped: "no"}},
		{Function: seed.Function{Path: "b/four", Batch: 2}},
		{Function: seed.Function{Path: "b/five", Batch: 2, Calibration: true}},
	}
	paths := func(o seedOpts) string {
		sel, err := seedSelect(entries, o)
		if err != nil {
			t.Fatal(err)
		}
		var p []string
		for _, e := range sel {
			p = append(p, e.Path)
		}
		return strings.Join(p, ",")
	}
	for _, tc := range []struct {
		name string
		o    seedOpts
		want string
	}{
		{"batch", seedOpts{batch: 1}, "a/one"},
		{"batch with calibration", seedOpts{batch: 1, includeCal: true}, "a/one,a/two"},
		{"batch 2", seedOpts{batch: 2}, "b/four"},
		{"only", seedOpts{only: []string{"b/four", "a/one"}}, "a/one,b/four"},
		{"only dropped", seedOpts{only: []string{"a/three", "a/one"}}, "a/one"},
		{"only calibration alone included", seedOpts{only: []string{"a/two"}, includeCal: true}, "a/two"},
	} {
		if got := paths(tc.o); got != tc.want {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}
	for name, o := range map[string]seedOpts{
		"calibration without the flag": {only: []string{"a/two"}},
		"calibration mixed with other": {only: []string{"a/two", "a/one"}, includeCal: true},
		"mixed without the flag":       {only: []string{"a/two", "a/one"}},
	} {
		_, err := seedSelect(entries, o)
		var ue *seedUsageError
		if !errors.As(err, &ue) {
			t.Errorf("%s: err %v, want a usage error", name, err)
		}
	}
	if _, err := seedSelect(entries, seedOpts{only: []string{"nope/x"}}); err == nil {
		t.Error("unknown --only path accepted")
	}
	if _, err := seedSelect(entries, seedOpts{batch: 9}); err == nil {
		t.Error("empty selection accepted")
	}
}

func TestSeedLoadArgs(t *testing.T) {
	for _, tc := range []struct {
		args []string
		ok   bool
	}{
		{[]string{"seed", "--batch", "1", "r"}, true},
		{[]string{"seed", "--only", "a/b", "--only", "c/d", "r"}, true},
		{[]string{"seed", "--batch", "2", "--include-calibration", "--dry-run", "--max-load", "2.5", "r"}, true},
		{[]string{"seed", "--eval", "p.json"}, true},
		{[]string{"seed", "--eval", "p.json", "--ids", "s0"}, true},
		{[]string{"seed", "r"}, false},
		{[]string{"seed", "--dry-run", "r"}, false},
		{[]string{"seed", "--batch", "1"}, false},
		{[]string{"seed", "--batch", "0", "r"}, false},
		{[]string{"seed", "--batch", "x", "r"}, false},
		{[]string{"seed", "--batch", "1", "--batch", "2", "r"}, false},
		{[]string{"seed", "--batch", "1", "--only", "a/b", "r"}, false},
		{[]string{"seed", "--batch", "1", "--max-load", "0", "r"}, false},
		{[]string{"seed", "--batch", "1", "--max-load", "NaN", "r"}, false},
		{[]string{"seed", "--batch", "1", "--dry-run", "--dry-run", "r"}, false},
		{[]string{"seed", "--batch", "1", "a", "b"}, false},
		{[]string{"seed", "--eval"}, false},
		{[]string{"seed", "--eval", "p.json", "--ids"}, false},
		{[]string{"seed", "--eval", "p.json", "extra"}, false},
	} {
		if got := validArgs(tc.args); got != tc.ok {
			t.Errorf("validArgs(%v) = %v, want %v", tc.args, got, tc.ok)
		}
	}
	o := mustSeedOpts(t, "--batch", "3", "r")
	if o.maxLoad != 1.5 {
		t.Errorf("default max load %v", o.maxLoad)
	}
}

func TestSeedDryRunNoDB(t *testing.T) {
	t.Setenv("BURROW_DSN", "")
	root := seedRoot(t)
	code, out, errs := runSeed("--batch", "1", "--dry-run", root)
	want := "select " + seedPath + " " + goodKey(t, root) + "\n"
	if code != 0 || out != want {
		t.Fatalf("exit %d out %q err %q, want %q", code, out, errs, want)
	}
	// Without --dry-run the same command needs the database.
	code, out, errs = runSeed("--batch", "1", root)
	if code != 1 || out != "" || !strings.Contains(errs, "BURROW_DSN not set") {
		t.Fatalf("live without DSN: exit %d out %q err %q", code, out, errs)
	}
}

func TestSeedAbortsOnGateFailure(t *testing.T) {
	root := seedRoot(t)
	if err := os.Remove(filepath.Join(root, filepath.FromSlash(seedPath), "mutant.go.txt")); err != nil {
		t.Fatal(err)
	}
	tgt := &fakeTarget{}
	deps := seedFakeDeps(t, tgt, idle, nil)
	opened := false
	inner := deps.open
	deps.open = func(ctx context.Context) (seedTarget, func(), error) { opened = true; return inner(ctx) }
	code, out, errs := runLoad(t, deps, "--batch", "1", root)
	if code != 1 || len(tgt.stores) != 0 || opened {
		t.Fatalf("exit %d stores %v opened %v out %q err %q", code, tgt.stores, opened, out, errs)
	}
	if !strings.Contains(errs, "missing mutant.go.txt") {
		t.Fatalf("err %q", errs)
	}
	// The same through the real entry point with no database configured.
	t.Setenv("BURROW_DSN", "")
	if code, _, errs := runSeed("--batch", "1", root); code != 1 || strings.Contains(errs, "BURROW_DSN") {
		t.Fatalf("real run: exit %d err %q", code, errs)
	}
	// A bad ledger aborts too.
	root = seedRoot(t)
	writeSeedFile(t, filepath.Join(root, "ledger.jsonl"), []byte("not json\n"))
	if code, _, _ := runLoad(t, deps, "--batch", "1", root); code != 1 || len(tgt.stores) != 0 {
		t.Fatalf("bad ledger: exit %d stores %v", code, tgt.stores)
	}
}

func TestSeedSkipServedIdentical(t *testing.T) {
	root := seedRoot(t)
	body, _ := os.ReadFile(filepath.Join(root, filepath.FromSlash(seedPath), "body.go.txt"))
	tgt := &fakeTarget{served: map[string]fakeServed{goodHash(t, root): {3, string(body)}}}
	code, out, errs := runLoad(t, seedFakeDeps(t, tgt, idle, nil), "--batch", "1", root)
	want := "skip served " + goodKey(t, root) + " v3\nseeded 0, skipped 1 (served-differs 0), candidates 0, errors 0\n"
	if code != 0 || out != want || len(tgt.stores) != 0 {
		t.Fatalf("exit %d out %q err %q stores %v", code, out, errs, tgt.stores)
	}
}

func TestSeedSkipServedDiffers(t *testing.T) {
	root := seedRoot(t)
	tgt := &fakeTarget{served: map[string]fakeServed{goodHash(t, root): {2, "other body"}}}
	code, out, _ := runLoad(t, seedFakeDeps(t, tgt, idle, nil), "--batch", "1", root)
	want := "skip served-differs " + goodKey(t, root) + " v2\nseeded 0, skipped 1 (served-differs 1), candidates 0, errors 0\n"
	if code != 0 || out != want || len(tgt.stores) != 0 {
		t.Fatalf("exit %d out %q stores %v", code, out, tgt.stores)
	}
}

func TestSeedStoresAndReports(t *testing.T) {
	root := seedRoot(t)
	key := goodKey(t, root)
	tgt := &fakeTarget{}
	code, out, errs := runLoad(t, seedFakeDeps(t, tgt, idle, nil), "--batch", "1", root)
	want := "verified " + key + " v1 behavior abcdef012345 embedded true\nseeded 1, skipped 0 (served-differs 0), candidates 0, errors 0\n"
	if code != 0 || out != want || len(tgt.stores) != 1 {
		t.Fatalf("exit %d out %q err %q", code, out, errs)
	}
	dl, ok := tgt.storeCtx[0].Deadline()
	if !ok || time.Until(dl) > 3*time.Minute || time.Until(dl) < 2*time.Minute {
		t.Fatalf("store deadline %v ok %v, want about 3 minutes", time.Until(dl), ok)
	}

	long := strings.Repeat("x", 500)
	cand := &fakeTarget{storeFn: func(c contract.Contract, body []byte) (server.StoreResult, error) {
		k, _ := c.Key()
		return server.StoreResult{Key: k.String(), Status: "candidate", Version: 2, Failures: []server.FailureInfo{
			{Vector: "v1", Expected: "1", Actual: "2"},
			{Vector: "v2", Expected: long, Actual: "3"},
			{Vector: "v3", Expected: "a", Actual: "b"},
			{Vector: "v4", Expected: "c", Actual: "d"},
		}}, nil
	}}
	code, out, _ = runLoad(t, seedFakeDeps(t, cand, idle, nil), "--batch", "1", root)
	lines := strings.Split(strings.TrimSuffix(out, "\n"), "\n")
	if code != 1 || len(lines) != 5 || lines[0] != "candidate "+key+" v2" ||
		lines[4] != "seeded 0, skipped 0 (served-differs 0), candidates 1, errors 0" {
		t.Fatalf("candidate: exit %d out %q", code, out)
	}
	for _, l := range lines[1:4] {
		if len(l) > 200 || !strings.HasPrefix(l, "  ") {
			t.Fatalf("failure line %q", l)
		}
	}
	if strings.Contains(out, "v4") {
		t.Fatalf("more than 3 failures printed: %q", out)
	}

	// A store error prints its class only, never the error text.
	bad := &fakeTarget{storeFn: func(contract.Contract, []byte) (server.StoreResult, error) {
		return server.StoreResult{}, fmt.Errorf("verify: %w: secret-text", errors.New("boom"))
	}}
	code, out, errs = runLoad(t, seedFakeDeps(t, bad, idle, nil), "--batch", "1", root)
	if code != 1 || !strings.HasPrefix(out, "error "+seedPath+": internal error\n") ||
		strings.Contains(out+errs, "secret-text") || !strings.Contains(out, "errors 1") {
		t.Fatalf("error: exit %d out %q err %q", code, out, errs)
	}
	busy := &fakeTarget{storeFn: func(contract.Contract, []byte) (server.StoreResult, error) {
		return server.StoreResult{}, server.ErrBusy
	}}
	if _, out, _ = runLoad(t, seedFakeDeps(t, busy, idle, nil), "--batch", "1", root); !strings.HasPrefix(out, "error "+seedPath+": busy\n") {
		t.Fatalf("busy: %q", out)
	}
	// A verified result that is not served is an error, not a seed.
	unserved := &fakeTarget{storeFn: func(c contract.Contract, b []byte) (server.StoreResult, error) {
		return server.StoreResult{Status: "verified", Version: 1, Behavior: "abcdef012345"}, nil
	}}
	if code, out, _ = runLoad(t, seedFakeDeps(t, unserved, idle, nil), "--batch", "1", root); code != 1 || !strings.HasPrefix(out, "error "+seedPath+": not served\n") {
		t.Fatalf("unserved: exit %d out %q", code, out)
	}
}

func TestSeedVectorsDiffer(t *testing.T) {
	root := seedRoot(t)
	tgt := &fakeTarget{storeFn: func(contract.Contract, []byte) (server.StoreResult, error) {
		return server.StoreResult{}, fmt.Errorf("store vectors: %w", catalog.ErrVectorsExist)
	}}
	code, out, _ := runLoad(t, seedFakeDeps(t, tgt, idle, nil), "--batch", "1", root)
	want := "vectors-differ " + goodKey(t, root) + "\nseeded 0, skipped 0 (served-differs 0), candidates 0, errors 1\n"
	if code != 1 || out != want {
		t.Fatalf("exit %d out %q", code, out)
	}
}

func TestSeedLoadGuard(t *testing.T) {
	root := seedRoot(t)
	// Busy for 3 reads, then free: two waits of 30 s, then the store happens.
	n := 0
	la := func() (float64, error) {
		n++
		if n <= 3 {
			return 1.5, nil
		}
		return 1.49, nil
	}
	var sleeps []time.Duration
	tgt := &fakeTarget{}
	code, out, _ := runLoad(t, seedFakeDeps(t, tgt, la, &sleeps), "--batch", "1", root)
	if code != 0 || len(tgt.stores) != 1 || len(sleeps) != 3 || sleeps[0] != 30*time.Second {
		t.Fatalf("free after wait: exit %d stores %d sleeps %v out %q", code, len(tgt.stores), sleeps, out)
	}

	// Never free: 20 waits of 30 s, then deferred with exit 4 and no store.
	sleeps, tgt = nil, &fakeTarget{}
	busy := func() (float64, error) { return 9, nil }
	code, out, _ = runLoad(t, seedFakeDeps(t, tgt, busy, &sleeps), "--batch", "1", root)
	if code != 4 || len(tgt.stores) != 0 || len(sleeps) != 20 {
		t.Fatalf("deferred: exit %d stores %d sleeps %d out %q", code, len(tgt.stores), len(sleeps), out)
	}
	if !strings.HasPrefix(out, "deferred "+seedPath+"\n") {
		t.Fatalf("out %q", out)
	}
	// --max-load raises the limit.
	sleeps, tgt = nil, &fakeTarget{}
	if code, _, _ = runLoad(t, seedFakeDeps(t, tgt, busy, &sleeps), "--batch", "1", "--max-load", "10", root); code != 0 || len(sleeps) != 0 {
		t.Fatalf("max-load: exit %d sleeps %d", code, len(sleeps))
	}
	// A served function never waits for load.
	body, _ := os.ReadFile(filepath.Join(root, filepath.FromSlash(seedPath), "body.go.txt"))
	sleeps = nil
	tgt = &fakeTarget{served: map[string]fakeServed{goodHash(t, root): {1, string(body)}}}
	if code, _, _ = runLoad(t, seedFakeDeps(t, tgt, busy, &sleeps), "--batch", "1", root); code != 0 || len(sleeps) != 0 {
		t.Fatalf("served with busy box: exit %d sleeps %d", code, len(sleeps))
	}
	// An unreadable load average is an error for the entry, not a store.
	tgt = &fakeTarget{}
	bad := func() (float64, error) { return 0, errors.New("garbled") }
	code, out, _ = runLoad(t, seedFakeDeps(t, tgt, bad, nil), "--batch", "1", root)
	if code != 1 || len(tgt.stores) != 0 || !strings.HasPrefix(out, "error "+seedPath+": loadavg\n") {
		t.Fatalf("loadavg error: exit %d out %q", code, out)
	}
}

func TestReadLoadavg(t *testing.T) {
	p := filepath.Join(t.TempDir(), "loadavg")
	writeSeedFile(t, p, []byte("0.42 0.30 0.20 1/100 999\n"))
	if v, err := readLoadavg(p); err != nil || v != 0.42 {
		t.Fatalf("%v %v", v, err)
	}
	writeSeedFile(t, p, []byte("nan 0 0\n"))
	if _, err := readLoadavg(p); err == nil {
		t.Fatal("NaN accepted")
	}
	writeSeedFile(t, p, []byte(""))
	if _, err := readLoadavg(p); err == nil {
		t.Fatal("empty accepted")
	}
	// Absent file (not Linux): no guard.
	if v, err := readLoadavg(filepath.Join(t.TempDir(), "missing")); err != nil || v != 0 {
		t.Fatalf("missing: %v %v", v, err)
	}
}

func TestSeedIdempotentRerun(t *testing.T) {
	root := seedRoot(t)
	tgt := &fakeTarget{}
	deps := seedFakeDeps(t, tgt, idle, nil)
	if code, _, _ := runLoad(t, deps, "--batch", "1", root); code != 0 || len(tgt.stores) != 1 {
		t.Fatalf("first run: exit %d stores %d", code, len(tgt.stores))
	}
	deps = seedFakeDeps(t, tgt, idle, nil)
	code, out, _ := runLoad(t, deps, "--batch", "1", root)
	want := "skip served " + goodKey(t, root) + " v1\nseeded 0, skipped 1 (served-differs 0), candidates 0, errors 0\n"
	if code != 0 || out != want || len(tgt.stores) != 1 {
		t.Fatalf("rerun: exit %d out %q stores %d", code, out, len(tgt.stores))
	}
}

func TestSeedStopsAfterCurrentEntry(t *testing.T) {
	root := seedRoot(t)
	// Two selected entries: copy the one function under a second path is not
	// possible (key path must equal the directory), so stop before the first.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	tgt := &fakeTarget{}
	var out, errb bytes.Buffer
	code := seedRun(ctx, mustSeedOpts(t, "--batch", "1", root), seedFakeDeps(t, tgt, idle, nil), &out, &errb)
	if code != 130 || len(tgt.stores) != 0 || !strings.Contains(out.String(), "interrupted") {
		t.Fatalf("exit %d stores %d out %q", code, len(tgt.stores), out.String())
	}
}

func TestSeedOutputHasNoDSN(t *testing.T) {
	t.Setenv("BURROW_DSN", "postgres://u:hunter2secret@127.0.0.1:1/x?sslmode=disable")
	t.Setenv("BURROW_EMBED_URL", "http://127.0.0.1:1")
	root := seedRoot(t)
	code, out, errs := runSeed("--batch", "1", root)
	if code != 1 || strings.Contains(out+errs, "hunter2secret") || strings.Contains(out+errs, "127.0.0.1:1/x") {
		t.Fatalf("exit %d out %q err %q", code, out, errs)
	}
}

// fakeLookup answers by candidate canonical form.
type fakeLookup struct {
	answers map[string]server.LookupResult // by candidate key hash
	err     error
	calls   []string
	// unserved lists want hashes that are not served.
	unserved   map[string]bool
	servedHook func() error
}

func (f *fakeLookup) Served(ctx context.Context, hash string) (int, string, bool, error) {
	if f.servedHook != nil {
		return 0, "", false, f.servedHook()
	}
	return 1, "", !f.unserved[hash], nil
}

func (f *fakeLookup) Lookup(ctx context.Context, c contract.Contract, lang string) (server.LookupResult, error) {
	k, _ := c.Key()
	f.calls = append(f.calls, lang)
	if f.err != nil {
		return server.LookupResult{}, f.err
	}
	if r, ok := f.answers[k.Hash]; ok {
		return r, nil
	}
	return server.LookupResult{Outcome: "none"}, nil
}

func evalContract(verb string) contract.Contract {
	return contract.Contract{Verb: verb, Object: "Text.Words", Inputs: []contract.Param{{Name: "text", Type: "string"}},
		Outputs: []string{"int64"}, Effects: []string{}, Traits: []string{}, Failures: []string{}}
}

func evalKey(c contract.Contract) string { k, _ := c.Key(); return k.String() }

func writePairs(t *testing.T, pairs []map[string]any) string {
	t.Helper()
	b, err := json.Marshal(pairs)
	if err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(t.TempDir(), "pairs.json")
	writeSeedFile(t, p, b)
	return p
}

func TestSeedEvalScoring(t *testing.T) {
	want := evalContract("Count")
	wantKey := evalKey(want)
	other := evalContract("Tally")
	otherKey := evalKey(other)
	cand := func(v string) contract.Contract { return evalContract(v) }
	hit := func(key string) server.LookupResult { return server.LookupResult{Outcome: "similar", Key: key} }
	exact := func(key string) server.LookupResult { return server.LookupResult{Outcome: "exact", Key: key} }
	pair := func(id string, exp bool, cd contract.Contract) map[string]any {
		return map[string]any{"id": id, "expected": exp, "want": want, "candidate": cd}
	}
	hash := func(c contract.Contract) string { k, _ := c.Key(); return k.Hash }

	type tc struct {
		name    string
		pairs   []map[string]any
		answers map[string]server.LookupResult
		args    []string
		code    int
		totals  string
		lines   []string
	}
	for _, c := range []tc{
		{
			name:    "all pass",
			pairs:   []map[string]any{pair("s01", true, cand("Aaa")), pair("s02", true, cand("Bbb")), pair("s03", false, cand("Ccc")), pair("t99", false, cand("Ddd"))},
			answers: map[string]server.LookupResult{hash(cand("Aaa")): hit(wantKey), hash(cand("Bbb")): exact(wantKey)},
			code:    0, totals: "TOTALS TP=2 FP=0 TN=1 FN=0 recall=100%",
			lines: []string{"s01 expected=true match=similar key=" + wantKey, "s02 expected=true match=exact key=" + wantKey, "s03 expected=false match=none key=-"},
		},
		{
			name:    "false positive on a false pair",
			pairs:   []map[string]any{pair("s01", true, cand("Aaa")), pair("s02", false, cand("Bbb"))},
			answers: map[string]server.LookupResult{hash(cand("Aaa")): hit(wantKey), hash(cand("Bbb")): hit(otherKey)},
			code:    1, totals: "TOTALS TP=1 FP=1 TN=0 FN=0 recall=100%",
		},
		{
			name:    "false positive on a wrong key",
			pairs:   []map[string]any{pair("s01", true, cand("Aaa")), pair("s02", true, cand("Bbb"))},
			answers: map[string]server.LookupResult{hash(cand("Aaa")): hit(wantKey), hash(cand("Bbb")): hit(otherKey)},
			code:    1, totals: "TOTALS TP=1 FP=1 TN=0 FN=0 recall=50%",
		},
		{
			name:    "recall at 75 passes",
			pairs:   []map[string]any{pair("s01", true, cand("A1")), pair("s02", true, cand("A2")), pair("s03", true, cand("A3")), pair("s04", true, cand("A4"))},
			answers: map[string]server.LookupResult{hash(cand("A1")): hit(wantKey), hash(cand("A2")): hit(wantKey), hash(cand("A3")): hit(wantKey)},
			code:    0, totals: "TOTALS TP=3 FP=0 TN=0 FN=1 recall=75%",
		},
		{
			name:    "recall below 75 fails",
			pairs:   []map[string]any{pair("s01", true, cand("A1")), pair("s02", true, cand("A2")), pair("s03", true, cand("A3")), pair("s04", true, cand("A4")), pair("s05", false, cand("N1"))},
			answers: map[string]server.LookupResult{hash(cand("A1")): hit(wantKey), hash(cand("A2")): hit(wantKey)},
			code:    1, totals: "TOTALS TP=2 FP=0 TN=1 FN=2 recall=50%",
		},
		{
			name:    "ids prefix",
			pairs:   []map[string]any{pair("s01", true, cand("A1")), pair("t01", true, cand("A2")), pair("t02", false, cand("A3"))},
			answers: map[string]server.LookupResult{hash(cand("A2")): hit(wantKey)},
			args:    []string{"--ids", "t0"},
			code:    0, totals: "TOTALS TP=1 FP=0 TN=1 FN=0 recall=100%",
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			fl := &fakeLookup{answers: c.answers}
			args := append([]string{"--eval", writePairs(t, c.pairs)}, c.args...)
			var out, errb bytes.Buffer
			deps := seedDeps{openLookup: func(ctx context.Context, _ io.Writer) (seedLookup, func(), error) { return fl, func() {}, nil }}
			code := seedRun(context.Background(), mustSeedOpts(t, args...), deps, &out, &errb)
			if code != c.code {
				t.Fatalf("exit %d, want %d; out %q err %q", code, c.code, out.String(), errb.String())
			}
			lines := strings.Split(strings.TrimSuffix(out.String(), "\n"), "\n")
			if lines[len(lines)-1] != c.totals {
				t.Fatalf("totals %q, want %q (out %q)", lines[len(lines)-1], c.totals, out.String())
			}
			for i, l := range c.lines {
				if !strings.HasPrefix(lines[i], l+" ") || !strings.HasSuffix(lines[i], "s") {
					t.Errorf("line %d %q, want prefix %q", i, lines[i], l)
				}
			}
			for _, l := range fl.calls {
				if l != "go" {
					t.Errorf("lookup lang %q", l)
				}
			}
			if strings.Contains(out.String(), "Aaa") || strings.Contains(out.String(), "Text.Words") {
				t.Errorf("contract text in output: %q", out.String())
			}
		})
	}
}

func TestSeedEvalErrors(t *testing.T) {
	want := evalContract("Count")
	good := writePairs(t, []map[string]any{{"id": "s01", "expected": true, "want": want, "candidate": evalContract("Aaa")}})
	deps := func(fl *fakeLookup) seedDeps {
		return seedDeps{openLookup: func(ctx context.Context, _ io.Writer) (seedLookup, func(), error) { return fl, func() {}, nil }}
	}
	run1 := func(d seedDeps, args ...string) (int, string, string) {
		var out, errb bytes.Buffer
		code := seedRun(context.Background(), mustSeedOpts(t, args...), d, &out, &errb)
		return code, out.String(), errb.String()
	}
	// A lookup error stops the run with exit 1 and a class, not the error text.
	code, out, errs := run1(deps(&fakeLookup{err: errors.New("embedder secret-text")}), "--eval", good)
	if code != 1 || strings.Contains(out+errs, "secret-text") || !strings.Contains(out, "error s01: ") || !strings.Contains(out, "TOTALS TP=0 FP=0 TN=0 FN=0") {
		t.Fatalf("lookup error: exit %d out %q err %q", code, out, errs)
	}
	// No selected id, unknown field, duplicate ids, and a missing file are all rejected before the database.
	opened := false
	d := seedDeps{openLookup: func(ctx context.Context, _ io.Writer) (seedLookup, func(), error) {
		opened = true
		return &fakeLookup{}, func() {}, nil
	}}
	for name, path := range map[string]string{
		"no match": good,
		"unknown": func() string {
			p := filepath.Join(t.TempDir(), "p.json")
			writeSeedFile(t, p, []byte(`[{"id":"s1","bogus":1}]`))
			return p
		}(),
		"duplicate": writePairs(t, []map[string]any{{"id": "s1", "expected": true, "want": want, "candidate": want}, {"id": "s1", "expected": false, "want": want, "candidate": want}}),
		"missing":   filepath.Join(t.TempDir(), "none.json"),
	} {
		args := []string{"--eval", path}
		if name == "no match" {
			args = append(args, "--ids", "zzz")
		}
		if code, _, _ := run1(d, args...); code != 1 || opened {
			t.Errorf("%s: exit %d opened %v", name, code, opened)
		}
	}
}

func TestSeedEvalRealPairsFileLoads(t *testing.T) {
	ps, err := loadEvalPairs(filepath.Join("..", "..", "llm", "testdata", "pairs.json"))
	if err != nil || len(ps) < 24 {
		t.Fatalf("%d pairs, err %v", len(ps), err)
	}
}

// TestSeedServedAdapter runs the real adapter against a throwaway schema: a
// function with a served rendering reports its version and body; one with
// only a candidate, or none, reports not served.
func TestSeedServedAdapter(t *testing.T) {
	st := newCmdStore(t)
	ctx := context.Background()
	c, err := loadContract("../../examples/hmac/contract.json")
	if err != nil {
		t.Fatal(err)
	}
	key, _, err := st.Put(ctx, c)
	if err != nil {
		t.Fatal(err)
	}
	ad := catalogTarget{store: st}
	if _, _, ok, err := ad.Served(ctx, key.Hash); err != nil || ok {
		t.Fatalf("unknown rendering: ok %v err %v", ok, err)
	}
	f, err := os.Open("../../examples/hmac/vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	suite, err := vector.Load(f)
	f.Close()
	if err != nil {
		t.Fatal(err)
	}
	if err := st.PutVectors(ctx, key.Hash, suite); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	sj, _ := json.Marshal(suite)
	if _, err := st.PutRendering(ctx, catalog.Rendering{IntentHash: key.Hash, Lang: "go", Body: "candidate body", BehaviorHash: strings.Repeat("a", 64), Status: "candidate"}); err != nil {
		t.Fatal(err)
	}
	if _, _, ok, err := ad.Served(ctx, key.Hash); err != nil || ok {
		t.Fatalf("candidate only: ok %v err %v", ok, err)
	}
	if _, err := st.PutRendering(ctx, catalog.Rendering{IntentHash: key.Hash, Lang: "go", Body: "gobody", BehaviorHash: strings.Repeat("a", 64), Status: "verified", VerifiedAt: &now, SuiteJSON: sj}); err != nil {
		t.Fatal(err)
	}
	v, body, ok, err := ad.Served(ctx, key.Hash)
	if err != nil || !ok || body != "gobody" || v != 2 {
		t.Fatalf("served: v %d body %q ok %v err %v", v, body, ok, err)
	}
}

func TestSeedStoreSurvivesInterrupt(t *testing.T) {
	root := seedRoot(t)
	items, probs, _ := seedGate(mustSeedOpts(t, "--batch", "1", root))
	if len(probs) != 0 {
		t.Fatal(probs)
	}
	second := items[0]
	second.path = "text/words/second"
	second.key.Path = second.path
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var storeErr error
	tgt := &fakeTarget{}
	tgt.storeFn = func(c contract.Contract, body []byte) (server.StoreResult, error) {
		cancel() // the interrupt arrives mid-store
		time.Sleep(20 * time.Millisecond)
		storeErr = tgt.storeCtx[0].Err()
		return server.StoreResult{Key: "k", Status: "verified", Version: 1, Behavior: "abcdef012345", Embedded: true, Served: true}, nil
	}
	var out, errb bytes.Buffer
	o := mustSeedOpts(t, "--batch", "1", root)
	code := seedStoreLoop(ctx, o, seedFakeDeps(t, tgt, idle, nil), tgt, []seedItem{items[0], second}, &out, &errb)
	if storeErr != nil {
		t.Fatalf("store context was cancelled by the interrupt: %v", storeErr)
	}
	if code != 130 || len(tgt.stores) != 1 || !strings.Contains(out.String(), "verified ") ||
		!strings.Contains(out.String(), "interrupted\n") || !strings.Contains(out.String(), "seeded 1,") {
		t.Fatalf("exit %d stores %d out %q", code, len(tgt.stores), out.String())
	}
	if !strings.Contains(errb.String(), "stopped (exit 130): candidates 0, errors 0") {
		t.Fatalf("stderr %q", errb.String())
	}
}

func TestSeedStopCountsOnStderr(t *testing.T) {
	root := seedRoot(t)
	tgt := &fakeTarget{storeFn: func(contract.Contract, []byte) (server.StoreResult, error) {
		return server.StoreResult{}, server.ErrBusy
	}}
	items, _, _ := seedGate(mustSeedOpts(t, "--batch", "1", root))
	second := items[0]
	second.path = "text/words/second"
	busy := func() (float64, error) { return 9, nil }
	n := 0
	la := func() (float64, error) {
		n++
		if n == 1 {
			return 0, nil
		}
		return busy()
	}
	var out, errb bytes.Buffer
	code := seedStoreLoop(context.Background(), mustSeedOpts(t, "--batch", "1", root), seedFakeDeps(t, tgt, la, nil), tgt, []seedItem{items[0], second}, &out, &errb)
	if code != 4 || !strings.Contains(errb.String(), "stopped (exit 4): candidates 0, errors 1") {
		t.Fatalf("exit %d err %q out %q", code, errb.String(), out.String())
	}
}

func TestSeedSignals(t *testing.T) {
	sigs := make(chan os.Signal, 2)
	cancelled := make(chan struct{})
	exited := make(chan int, 1)
	killed := make(chan bool, 1)
	var errb bytes.Buffer
	done := make(chan struct{})
	go func() {
		seedSignals(sigs, func() { close(cancelled) }, &errb, func() { killed <- true }, func(c int) { exited <- c })
		close(done)
	}()
	sigs <- os.Interrupt
	select {
	case <-cancelled:
	case <-time.After(5 * time.Second):
		t.Fatal("first signal did not cancel")
	}
	select {
	case c := <-exited:
		t.Fatalf("exited %d on the first signal", c)
	case <-killed:
		t.Fatal("killed sandbox on the first signal")
	case <-time.After(100 * time.Millisecond):
	}
	sigs <- os.Interrupt
	select {
	case c := <-exited:
		if len(killed) != 1 {
			t.Fatal("sandbox not killed before exit")
		}
		if c != 130 {
			t.Fatalf("exit %d", c)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("second signal did not force exit")
	}
	<-done
	if !strings.Contains(errb.String(), "interrupted twice, exiting") {
		t.Fatalf("stderr %q", errb.String())
	}
}

func TestSeedEvalUnseededAndAdvice(t *testing.T) {
	want := evalContract("Count")
	other := evalContract("Tally")
	wk, _ := want.Key()
	ok, _ := other.Key()
	hit := server.LookupResult{Outcome: "similar", Key: wk.String()}
	pairs := writePairs(t, []map[string]any{
		{"id": "s01", "expected": true, "want": want, "candidate": evalContract("Aaa")},
		{"id": "s02", "expected": false, "want": other, "candidate": evalContract("Bbb")},
		{"id": "s03", "expected": false, "want": want, "candidate": evalContract("Ccc")},
	})
	candHash := func(v string) string { k, _ := evalContract(v).Key(); return k.Hash }
	fl := &fakeLookup{
		unserved: map[string]bool{ok.Hash: true},
		answers:  map[string]server.LookupResult{candHash("Aaa"): hit, candHash("Ccc"): hit},
	}
	var out, errb bytes.Buffer
	deps := seedDeps{openLookup: func(context.Context, io.Writer) (seedLookup, func(), error) { return fl, func() {}, nil }}
	code := seedRun(context.Background(), mustSeedOpts(t, "--eval", pairs), deps, &out, &errb)
	if code != 1 || !strings.Contains(out.String(), "s02 unseeded\n") || len(fl.calls) != 2 {
		t.Fatalf("exit %d calls %d out %q", code, len(fl.calls), out.String())
	}
	if !strings.Contains(out.String(), "TOTALS TP=1 FP=1 TN=0 FN=0 recall=100% unseeded=1") {
		t.Fatalf("totals: %q", out.String())
	}
	e := errb.String()
	for _, w := range []string{"not served: " + ok.String(), "false positive: s03", "cached under model/prompt version", "WHOLE cache", "cannot delete single rows"} {
		if !strings.Contains(e, w) {
			t.Errorf("stderr lacks %q: %q", w, e)
		}
	}
	if strings.Contains(e, "false positive: s01") {
		t.Errorf("true positive listed as false positive")
	}
}

func TestLookupPartsMatchServe(t *testing.T) {
	t.Setenv("BURROW_LLM_MODEL", "m-1")
	t.Setenv("BURROW_LLM_URL", "http://127.0.0.1:9")
	t.Setenv("BURROW_EMBED_URL", "http://127.0.0.1:9")
	lp, err := newLookupParts()
	if err != nil || lp.name != cacheName("m-1") || lp.chat == nil || lp.embedder == nil {
		t.Fatalf("%+v %v", lp, err)
	}
	svc := lp.service(nil, func(string) {})
	if svc.CacheName != lp.name || svc.CacheLog == nil {
		t.Fatalf("service cache config: %q", svc.CacheName)
	}
	t.Setenv("BURROW_LLM_URL", "not a url")
	if _, err := newLookupParts(); err == nil {
		t.Fatal("bad llm url accepted")
	}
}

func TestSeedEvalInterruptedDuringServedCheck(t *testing.T) {
	want := evalContract("Count")
	pairs := writePairs(t, []map[string]any{{"id": "s01", "expected": true, "want": want, "candidate": evalContract("Aaa")}})
	ctx, cancel := context.WithCancel(context.Background())
	fl := &fakeLookup{servedHook: func() error { cancel(); return context.Canceled }}
	deps := seedDeps{openLookup: func(context.Context, io.Writer) (seedLookup, func(), error) { return fl, func() {}, nil }}
	var out, errb bytes.Buffer
	code := seedRun(ctx, mustSeedOpts(t, "--eval", pairs), deps, &out, &errb)
	if code != 130 || !strings.Contains(out.String(), "interrupted\n") || len(fl.calls) != 0 {
		t.Fatalf("exit %d out %q", code, out.String())
	}
}

func TestSeedOnlyCalibrationExit2(t *testing.T) {
	root := seedRoot(t)
	p := filepath.Join(root, "catalog.json")
	b, _ := os.ReadFile(p)
	writeSeedFile(t, p, bytes.Replace(b, []byte(`"calibration": false`), []byte(`"calibration": true`), 1))
	tgt := &fakeTarget{}
	code, out, errs := runLoad(t, seedFakeDeps(t, tgt, idle, nil), "--only", seedPath, root)
	if code != 2 || len(tgt.stores) != 0 || out != "" || !strings.Contains(errs, "calibration") {
		t.Fatalf("exit %d out %q err %q", code, out, errs)
	}
	if code, _, _ := runLoad(t, seedFakeDeps(t, tgt, idle, nil), "--only", seedPath, "--include-calibration", root); code != 0 {
		t.Fatalf("with the flag: exit %d", code)
	}
}

func TestSeedProofGate(t *testing.T) {
	cases := []struct {
		name string
		prep func(t *testing.T, root string)
		want string
	}{
		{"missing", func(t *testing.T, root string) { writeSeedFile(t, filepath.Join(root, "ledger.jsonl"), nil) }, "no local_pass line"},
		{"only local_pass", func(t *testing.T, root string) {
			l := proofLines(t, root, seedPath, "")
			writeSeedFile(t, filepath.Join(root, "ledger.jsonl"), []byte(strings.Join(strings.Split(l, "\n")[:2], "\n")+"\n"))
		}, "no mutant_killed line"},
		{"stale hash", func(t *testing.T, root string) {
			p := filepath.Join(root, filepath.FromSlash(seedPath), "body.go.txt")
			b, _ := os.ReadFile(p)
			writeSeedFile(t, p, append(b, '\n'))
		}, "stale"},
		{"older than implemented", func(t *testing.T, root string) {
			f, err := os.OpenFile(filepath.Join(root, "ledger.jsonl"), os.O_APPEND|os.O_WRONLY, 0o644)
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			fmt.Fprintln(f, `{"time":"2026-10-25T12:00:00Z","path":"`+seedPath+`","batch":1,"event":"implemented","role":"implementer","model":"sonnet","verdict":"","reason":""}`)
		}, "no local_pass line"},
		{"older than adjudicated", func(t *testing.T, root string) {
			f, err := os.OpenFile(filepath.Join(root, "ledger.jsonl"), os.O_APPEND|os.O_WRONLY, 0o644)
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			fmt.Fprintln(f, `{"time":"2026-10-25T12:00:00Z","path":"`+seedPath+`","batch":1,"event":"adjudicated","role":"adjudicator","model":"opus","verdict":"vector_wrong","reason":"r"}`)
		}, "no local_pass line"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := seedRoot(t)
			tc.prep(t, root)
			tgt := &fakeTarget{}
			deps := seedFakeDeps(t, tgt, idle, nil)
			opened := false
			inner := deps.open
			deps.open = func(ctx context.Context) (seedTarget, func(), error) { opened = true; return inner(ctx) }
			code, out, errs := runLoad(t, deps, "--batch", "1", root)
			if code != 1 || opened || len(tgt.stores) != 0 || out != "" || !strings.Contains(errs, tc.want) || !strings.Contains(errs, seedPath) {
				t.Fatalf("exit %d opened %v out %q err %q, want %q", code, opened, out, errs, tc.want)
			}
			// A dry run still reports the selection and names the problem.
			code, out, errs = runLoad(t, deps, "--batch", "1", "--dry-run", root)
			if code != 1 || !strings.HasPrefix(out, "select "+seedPath+" ") || !strings.Contains(out, "unproven "+seedPath+": ") {
				t.Fatalf("dry run: exit %d out %q err %q", code, out, errs)
			}
		})
	}
	root := seedRoot(t)
	if code, out, _ := runLoad(t, seedFakeDeps(t, &fakeTarget{}, idle, nil), "--batch", "1", "--dry-run", root); code != 0 || strings.Contains(out, "unproven") {
		t.Fatalf("proven dry run: exit %d out %q", code, out)
	}
}

func TestSeedServedSuiteDiffers(t *testing.T) {
	root := seedRoot(t)
	body, _ := os.ReadFile(filepath.Join(root, filepath.FromSlash(seedPath), "body.go.txt"))
	h := goodHash(t, root)
	for _, served := range []string{string(body), "other body"} {
		tgt := &fakeTarget{served: map[string]fakeServed{h: {1, served}}, suiteDiffers: map[string]bool{h: true}}
		code, out, _ := runLoad(t, seedFakeDeps(t, tgt, idle, nil), "--batch", "1", root)
		want := "served-suite-differs " + goodKey(t, root) + " v1\nseeded 0, skipped 0 (served-differs 0), candidates 0, errors 1\n"
		if code != 1 || out != want || len(tgt.stores) != 0 {
			t.Fatalf("exit %d out %q", code, out)
		}
	}
}

func TestSeedLedgerLocal(t *testing.T) {
	if bin, skip := seed.LocalGo(); bin == "" || testing.Short() {
		t.Skipf("no local go: %s", skip)
	}
	root := seedRoot(t)
	writeSeedFile(t, filepath.Join(root, "ledger.jsonl"), nil)
	code, out, errs := runSeed("--ledger-local", root, seedPath)
	if code != 0 || !strings.Contains(out, "local_pass "+seedPath) {
		t.Fatalf("exit %d out %q err %q", code, out, errs)
	}
	lines, err := seed.ReadLedger(filepath.Join(root, "ledger.jsonl"))
	if err != nil || len(lines) != 2 || lines[0].Event != "local_pass" || lines[1].Event != "mutant_killed" {
		t.Fatalf("ledger %v %v", lines, err)
	}
	if code, _, e := runSeed("--check", root); code != 0 {
		t.Fatalf("check after append: %d %q", code, e)
	}
	// The appended proof satisfies the store gate.
	if code, out, errs := runLoad(t, seedFakeDeps(t, &fakeTarget{}, idle, nil), "--batch", "1", root); code != 0 {
		t.Fatalf("gate: exit %d out %q err %q", code, out, errs)
	}
	// A surviving mutant (mutant == body) appends nothing and fails.
	root = seedRoot(t)
	writeSeedFile(t, filepath.Join(root, "ledger.jsonl"), nil)
	bp := filepath.Join(root, filepath.FromSlash(seedPath), "body.go.txt")
	b, _ := os.ReadFile(bp)
	writeSeedFile(t, filepath.Join(root, filepath.FromSlash(seedPath), "mutant.go.txt"), append(b, []byte("\n")...))
	code, out, _ = runSeed("--ledger-local", root, seedPath)
	if data, _ := os.ReadFile(filepath.Join(root, "ledger.jsonl")); code != 1 || len(data) != 0 {
		t.Fatalf("surviving mutant: exit %d ledger %q out %q", code, data, out)
	}
	if code, _, _ := runSeed("--ledger-local", root, "no/such/path"); code != 1 {
		t.Fatalf("unknown path: exit %d", code)
	}
}

func TestSeedLedgerLocalArgs(t *testing.T) {
	for args, ok := range map[string]bool{"seed --ledger-local r p": true, "seed --ledger-local r p q": true, "seed --ledger-local r": false, "seed --ledger-local": false, "seed --ledger-local r -x": false} {
		if got := validArgs(strings.Fields(args)); got != ok {
			t.Errorf("%s: %v", args, got)
		}
	}
}

func TestSeedImplementerBriefForbidsPackageVars(t *testing.T) {
	root := seedRoot(t)
	code, out, errs := runSeed("--brief", "implementer", root, seedPath)
	if code != 0 || !strings.Contains(out, "No package-level var declarations") {
		t.Fatalf("exit %d err %q", code, errs)
	}
}
