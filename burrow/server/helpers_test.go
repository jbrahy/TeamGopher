package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/TeamGopher/burrow/catalog"
	"github.com/TeamGopher/burrow/contract"
	"github.com/TeamGopher/burrow/gate"
	"github.com/TeamGopher/burrow/internal/localrun"
	"github.com/TeamGopher/burrow/plugin"
	"github.com/TeamGopher/burrow/sandbox"
	"github.com/TeamGopher/burrow/vector"
	"github.com/TeamGopher/burrow/verify"
)

func sha(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func readText(t *testing.T, parts ...string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(parts...))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func loadSuiteAt(t *testing.T, path string) vector.Suite {
	t.Helper()
	s, err := vector.Load(strings.NewReader(readText(t, path)))
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func loadContractAt(t *testing.T, path string) contract.Contract {
	t.Helper()
	c, err := contract.Load(strings.NewReader(readText(t, path)))
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// bundleEnv is a service over a throwaway schema whose verify runs bodies with the local Go toolchain, with the
// library snakecase function stored (the helper of the screaming example).
type bundleEnv struct {
	svc        *Service
	st         *catalog.Store
	pool       *pgxpool.Pool
	helperKey  contract.IntentKey
	helperID   string
	helperPin  string // its served bundle version
	rootC      contract.Contract
	rootSuite  vector.Suite
	rootBody   string
	rootKey    contract.IntentKey
	snakeBody  string
	snakeSuite vector.Suite
}

func newBundleEnv(t *testing.T) *bundleEnv {
	t.Helper()
	needLocalGo(t)
	st, pool := newTestStorePool(t)
	lr := &localrun.Runner{}
	t.Cleanup(lr.Close)
	svc := New(st, nil, nil, sandbox.Runner{})
	svc.gateRunner = lr
	svc.verifyFn = func(ctx context.Context, st *catalog.Store, _ sandbox.Runner, l plugin.Language, hash string, body []byte, opt verify.Options) (verify.Outcome, error) {
		return verify.VerifyLangWith(ctx, st, lr, l, hash, body, opt)
	}
	lib := filepath.Join("..", "library", "string", "snakecase", "convert")
	e := &bundleEnv{svc: svc, st: st, pool: pool}
	hc := loadContractAt(t, filepath.Join(lib, "contract.json"))
	e.snakeSuite = loadSuiteAt(t, filepath.Join(lib, "vectors.json"))
	e.snakeBody = readText(t, lib, "body.go.txt")
	res, err := svc.Store(context.Background(), StoreInput{Contract: hc, Vectors: e.snakeSuite, Body: []byte(e.snakeBody), Lang: "go"})
	if err != nil || res.Status != "verified" || !res.Served {
		t.Fatalf("store the helper: %+v %v", res, err)
	}
	if e.helperKey, err = hc.Key(); err != nil {
		t.Fatal(err)
	}
	e.helperID = gate.BundleID(e.helperKey)
	if e.helperPin, err = gate.BundleVersion(sha(e.snakeBody)); err != nil {
		t.Fatal(err)
	}
	ex := filepath.Join("..", "examples", "bundle", "screaming")
	e.rootC = loadContractAt(t, filepath.Join(ex, "contract.json"))
	e.rootSuite = loadSuiteAt(t, filepath.Join(ex, "vectors.json"))
	e.rootBody = readText(t, ex, "body.go.txt")
	if e.rootKey, err = e.rootC.Key(); err != nil {
		t.Fatal(err)
	}
	return e
}

func (e *bundleEnv) input() StoreInput {
	return StoreInput{Contract: e.rootC, Vectors: e.rootSuite, Body: []byte(e.rootBody), Lang: "go",
		Helpers: []HelperRef{{Burrow: e.helperID, Pin: e.helperPin}}}
}

func rows(t *testing.T, pool *pgxpool.Pool, query string, args ...any) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(context.Background(), query, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// nothingWritten fails when the root function, its vectors or any rendering of it exists.
func (e *bundleEnv) nothingWritten(t *testing.T, name string) {
	t.Helper()
	h := e.rootKey.Hash
	if n := rows(t, e.pool, `select count(*) from functions where intent_hash = $1`, h); n != 0 {
		t.Errorf("%s: %d functions rows written", name, n)
	}
	if n := rows(t, e.pool, `select count(*) from test_vectors where intent_hash = $1`, h); n != 0 {
		t.Errorf("%s: %d test_vectors rows written", name, n)
	}
	if n := rows(t, e.pool, `select count(*) from renderings where intent_hash = $1`, h); n != 0 {
		t.Errorf("%s: %d renderings written", name, n)
	}
}

// importing returns a Go body for a root that imports (and uses) the given helper hashes.
func importing(hashes ...string) string {
	var imps, uses strings.Builder
	for i, h := range hashes {
		a := string(rune('a' + i))
		imps.WriteString("\t" + a + " \"burrowfn/h/" + h + "\"\n")
		uses.WriteString("\t_ = " + a + ".Run\n")
	}
	return "package main\n\nimport (\n" + imps.String() + ")\n\nfunc Run(in In) (Out, error) {\n" + uses.String() + "\treturn Out{R0: in.Text}, nil\n}\n"
}

func TestStoreHelpersValidatedBeforeWrite(t *testing.T) {
	e := newBundleEnv(t)
	other := strings.Repeat("e", 64)
	var nine []HelperRef
	for i := 0; i < 9; i++ {
		nine = append(nine, HelperRef{Burrow: "string/other" + string(rune('a'+i)) + "/convert@" + sha(string(rune('a'+i))), Pin: e.helperPin})
	}
	good := HelperRef{Burrow: e.helperID, Pin: e.helperPin}
	selfID := gate.BundleID(e.rootKey)
	cases := []struct {
		name    string
		mod     func(in *StoreInput)
		stale   bool
		message string
	}{
		{"malformed burrow", func(in *StoreInput) { in.Helpers[0].Burrow = "nope" }, false, "helpers[0].burrow is malformed"},
		{"malformed pin", func(in *StoreInput) { in.Helpers[0].Pin = "bv2-" + strings.Repeat("0", 64) }, false, "helpers[0].pin is malformed"},
		{"nine helpers", func(in *StoreInput) { in.Helpers = nine }, false, "more than 8"},
		{"repeated helper", func(in *StoreInput) { in.Helpers = []HelperRef{good, good} }, false, "helpers[1] is repeated"},
		{"non-go lang", func(in *StoreInput) { in.Lang = "python" }, false, "require lang"},
		{"self pin", func(in *StoreInput) {
			in.Helpers = []HelperRef{{Burrow: selfID, Pin: e.helperPin}}
			in.Body = []byte(importing(e.rootKey.Hash))
		}, false, "cannot be its own helper"},
		{"undeclared import", func(in *StoreInput) { in.Body = []byte(importing(e.helperKey.Hash, other)) }, false, other[:12]},
		{"declared not imported", func(in *StoreInput) {
			in.Body = []byte("package main\n\nfunc Run(in In) (Out, error) { return Out{R0: in.Text}, nil }\n")
		}, false, "declared but not imported"},
		{"import without alias", func(in *StoreInput) {
			in.Body = []byte("package main\n\nimport \"burrowfn/h/" + e.helperKey.Hash + "\"\n\nfunc Run(in In) (Out, error) { return Out{}, nil }\n")
		}, false, "must have an alias"},
		{"stale pin", func(in *StoreInput) { in.Helpers[0].Pin = "bv1-" + strings.Repeat("0", 64) }, true, "not the served version"},
		{"unknown helper", func(in *StoreInput) {
			in.Helpers = []HelperRef{{Burrow: "string/other/convert@" + other, Pin: e.helperPin}}
			in.Body = []byte(importing(other))
		}, true, "not the served version"},
	}
	for _, tc := range cases {
		in := e.input()
		in.Helpers = append([]HelperRef(nil), in.Helpers...)
		tc.mod(&in)
		_, err := e.svc.Store(context.Background(), in)
		switch {
		case err == nil:
			t.Errorf("%s: accepted", tc.name)
		case tc.stale && !errors.Is(err, ErrHelperPinStale), !tc.stale && !errors.Is(err, ErrInvalid), tc.stale && errors.Is(err, ErrInvalid):
			t.Errorf("%s: err = %v (stale expected %v)", tc.name, err, tc.stale)
		case !strings.Contains(err.Error(), tc.message):
			t.Errorf("%s: err %q lacks %q", tc.name, err, tc.message)
		}
		e.nothingWritten(t, tc.name)
	}
}

// putFn stores a function with a verified body and pins directly in the catalog (no sandbox), returning its hash,
// the pin a parent would store for it and its bundle id.
func putFn(t *testing.T, st *catalog.Store, object, body string, pins ...catalog.HelperPin) (string, catalog.HelperPin, string) {
	t.Helper()
	c := contract.Contract{Verb: "Convert", Object: object, Inputs: []contract.Param{{Name: "text", Type: "string"}}, Outputs: []string{"string"}}
	suite := vector.Suite{{Name: "v", Category: "happy", Input: rawList(`"x"`), Expect: vector.Expect{Output: rawList(`"x"`)}}}
	return putFnC(t, st, c, suite, body, pins...)
}

// putFnC is putFn for a given contract and suite.
func putFnC(t *testing.T, st *catalog.Store, c contract.Contract, suite vector.Suite, body string, pins ...catalog.HelperPin) (string, catalog.HelperPin, string) {
	t.Helper()
	ctx := context.Background()
	key, _, err := st.Put(ctx, c)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.Vectors(ctx, key.Hash); errors.Is(err, catalog.ErrNotFound) {
		if err := st.PutVectors(ctx, key.Hash, suite); err != nil {
			t.Fatal(err)
		}
	}
	stored, err := st.Vectors(ctx, key.Hash)
	if err != nil {
		t.Fatal(err)
	}
	var deps []gate.BundleDep
	for _, p := range pins {
		deps = append(deps, gate.BundleDep{Hash: p.Hash, Version: p.BundleVersion})
	}
	bv, err := gate.BundleVersionOf(sha(body), deps)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	v, err := st.PutRendering(ctx, catalog.Rendering{IntentHash: key.Hash, Lang: "go", Body: body, BehaviorHash: strings.Repeat("a", 64),
		Status: "verified", VerifiedAt: &now, SuiteJSON: mustJSON(t, stored), Helpers: pins})
	if err != nil {
		t.Fatal(err)
	}
	return key.Hash, catalog.HelperPin{Hash: key.Hash, Version: v, ContentHash: sha(body), BundleVersion: bv}, gate.BundleID(key)
}

func TestStoreHelpersCycle400(t *testing.T) {
	e := newBundleEnv(t)
	// H pins the root function's v1, then the root stores a new body that pins H
	_, rootPin, _ := putFnC(t, e.st, e.rootC, e.rootSuite, "package main // v1\n")
	hHash, hPin, hID := putFn(t, e.st, "String.CycleHelper", "package main // h\n", rootPin)
	in := e.input()
	in.Body = []byte(importing(hHash))
	in.Helpers = []HelperRef{{Burrow: hID, Pin: hPin.BundleVersion}}
	before := rows(t, e.pool, `select count(*) from renderings where intent_hash = $1`, e.rootKey.Hash)
	_, err := e.svc.Store(context.Background(), in)
	if !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "helper cycle") {
		t.Fatalf("err = %v, want a 400 helper cycle", err)
	}
	if n := rows(t, e.pool, `select count(*) from renderings where intent_hash = $1`, e.rootKey.Hash); n != before {
		t.Fatalf("%d renderings, want %d", n, before)
	}
}

func TestStoreHelpersCaps400(t *testing.T) {
	e := newBundleEnv(t)
	// a chain of five: root -> f0 -> f1 -> f2 -> f3 -> f4
	var pin *catalog.HelperPin
	var hash, id string
	for i := 4; i >= 0; i-- {
		var pins []catalog.HelperPin
		if pin != nil {
			pins = []catalog.HelperPin{*pin}
		}
		h, p, bid := putFn(t, e.st, "String.Chain"+string(rune('A'+i)), "package main // chain "+string(rune('a'+i))+"\n", pins...)
		pin, hash, id = &p, h, bid
	}
	in := e.input()
	in.Body = []byte(importing(hash))
	in.Helpers = []HelperRef{{Burrow: id, Pin: pin.BundleVersion}}
	_, err := e.svc.Store(context.Background(), in)
	if !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "too deep") {
		t.Fatalf("err = %v, want bundle too deep", err)
	}
	e.nothingWritten(t, "too deep")
}

func TestStoreHelpersVersionConflict400(t *testing.T) {
	e := newBundleEnv(t)
	ctx := context.Background()
	dHash, dPin, _ := putFn(t, e.st, "String.DiamondD", "package main // d1\n")
	// a second verified D, so a skewed edge can point at version 2
	d2 := "package main // d2\n"
	now := time.Now().UTC()
	suite, err := e.st.Vectors(ctx, dHash)
	if err != nil {
		t.Fatal(err)
	}
	v2, err := e.st.PutRendering(ctx, catalog.Rendering{IntentHash: dHash, Lang: "go", Body: d2, BehaviorHash: strings.Repeat("a", 64),
		Status: "verified", VerifiedAt: &now, SuiteJSON: mustJSON(t, suite)})
	if err != nil || v2 != 2 {
		t.Fatalf("second D: %d %v", v2, err)
	}
	aHash, aPin, aID := putFn(t, e.st, "String.DiamondA", "package main // a\n", dPin)
	bHash, bPin, bID := putFn(t, e.st, "String.DiamondB", "package main // b\n", dPin)
	d2v, err := gate.BundleVersion(sha(d2))
	if err != nil {
		t.Fatal(err)
	}
	// skew B's edge to D version 2, as a corrupt or hand-edited catalog could
	if _, err := e.pool.Exec(ctx, `update rendering_helpers set helper_version = 2, helper_content_hash = $2, helper_bundle_version = $3
		where intent_hash = $1`, bHash, sha(d2), d2v); err != nil {
		t.Fatal(err)
	}
	in := e.input()
	in.Body = []byte(importing(aHash, bHash))
	in.Helpers = []HelperRef{{Burrow: aID, Pin: aPin.BundleVersion}, {Burrow: bID, Pin: bPin.BundleVersion}}
	_, err = e.svc.Store(ctx, in)
	if !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "version conflict") || !strings.Contains(err.Error(), dHash[:12]) {
		t.Fatalf("err = %v, want a 400 version conflict naming D", err)
	}
	e.nothingWritten(t, "conflict")
}

func TestStoreBundleVerified(t *testing.T) {
	e := newBundleEnv(t)
	res, err := e.svc.Store(context.Background(), e.input())
	if err != nil || res.Status != "verified" || !res.Served || res.Reused {
		t.Fatalf("store: %+v %v", res, err)
	}
	want, err := gate.BundleVersionOf(sha(e.rootBody), []gate.BundleDep{{Hash: e.helperKey.Hash, Version: e.helperPin}})
	if err != nil || res.BundleVersion != want {
		t.Fatalf("bundle version %q, want %q (%v)", res.BundleVersion, want, err)
	}
	if len(res.Helpers) != 1 || res.Helpers[0] != (HelperRef{Burrow: e.helperID, Pin: e.helperPin}) {
		t.Fatalf("helpers %+v", res.Helpers)
	}
	if n := rows(t, e.pool, `select count(*) from rendering_helpers where intent_hash = $1`, e.rootKey.Hash); n != 1 {
		t.Fatalf("%d edges, want 1", n)
	}
	r, err := e.st.VerifiedBody(context.Background(), e.rootKey.Hash, "go")
	if err != nil || len(r.Helpers) != 1 || r.Helpers[0].Hash != e.helperKey.Hash || r.Helpers[0].BundleVersion != e.helperPin {
		t.Fatalf("served rendering %+v %v", r, err)
	}
}

func TestStoreBundleCandidate(t *testing.T) {
	e := newBundleEnv(t)
	in := e.input()
	bad := append(vector.Suite(nil), in.Vectors...)
	bad[0].Expect = vector.Expect{Output: rawList(`"WRONG"`)}
	in.Vectors = bad
	res, err := e.svc.Store(context.Background(), in)
	if err != nil || res.Status != "candidate" || len(res.Failures) == 0 {
		t.Fatalf("store: %+v %v", res, err)
	}
	if n := rows(t, e.pool, `select count(*) from rendering_helpers where intent_hash = $1`, e.rootKey.Hash); n != 1 {
		t.Fatalf("%d edges on the candidate, want 1", n)
	}
	if res.BundleVersion == "" || len(res.Helpers) != 1 {
		t.Fatalf("candidate response lacks the bundle fields: %+v", res)
	}
}

func TestStoreBundleReuseNeedsSamePins(t *testing.T) {
	e := newBundleEnv(t)
	ctx := context.Background()
	first, err := e.svc.Store(ctx, e.input())
	if err != nil || first.Status != "verified" {
		t.Fatalf("first: %+v %v", first, err)
	}
	again, err := e.svc.Store(ctx, e.input())
	if err != nil || !again.Reused || again.Version != first.Version || again.BundleVersion != first.BundleVersion {
		t.Fatalf("same body and pins: %+v %v", again, err)
	}
	// the same body with no declared helper is not a reuse; it fails the lint
	in := e.input()
	in.Helpers = nil
	_, err = e.svc.Store(ctx, in)
	if !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "not declared in helpers") {
		t.Fatalf("body without helpers: %v", err)
	}
	if n := rows(t, e.pool, `select count(*) from renderings where intent_hash = $1`, e.rootKey.Hash); n != 1 {
		t.Fatalf("%d renderings, want 1", n)
	}
}

func TestStoreHelperChangedDuringVerify409(t *testing.T) {
	e := newBundleEnv(t)
	inner := e.svc.verifyFn
	e.svc.verifyFn = func(ctx context.Context, st *catalog.Store, r sandbox.Runner, l plugin.Language, hash string, body []byte, opt verify.Options) (verify.Outcome, error) {
		if _, err := e.pool.Exec(ctx, `update renderings set status = 'retired' where intent_hash = $1`, e.helperKey.Hash); err != nil {
			t.Error(err)
		}
		return inner(ctx, st, r, l, hash, body, opt)
	}
	_, err := e.svc.Store(context.Background(), e.input())
	if !errors.Is(err, catalog.ErrHelperChanged) || errors.Is(err, ErrInvalid) {
		t.Fatalf("err = %v, want ErrHelperChanged (409)", err)
	}
	if n := rows(t, e.pool, `select count(*) from renderings where intent_hash = $1`, e.rootKey.Hash); n != 0 {
		t.Fatalf("%d root renderings stored", n)
	}
}

func TestStoreWithoutHelpersUnchanged(t *testing.T) {
	st := newTestStore(t)
	svc := New(st, nil, nil, sandbox.Runner{})
	svc.verifyFn = stubVerify(verify.Outcome{Version: 1, Status: "verified", BehaviorHash: strings.Repeat("a", 64)}, nil)
	c, suite := hmacFixture(t)
	res, err := svc.Store(context.Background(), StoreInput{Contract: c, Vectors: suite, Body: []byte(hmacBody(t)), Lang: "go"})
	if err != nil || res.Status != "verified" {
		t.Fatalf("store: %+v %v", res, err)
	}
	if res.Helpers != nil || res.BundleVersion != "" {
		t.Fatalf("bundle fields on a plain store: %+v", res)
	}
}

func rawList(vals ...string) []json.RawMessage {
	out := make([]json.RawMessage, len(vals))
	for i, v := range vals {
		out[i] = json.RawMessage(v)
	}
	return out
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// fnWritten counts the functions rows for c.
func fnWritten(t *testing.T, e *bundleEnv, c contract.Contract) int {
	t.Helper()
	k, err := c.Key()
	if err != nil {
		t.Fatal(err)
	}
	return rows(t, e.pool, `select count(*) from functions where intent_hash = $1`, k.Hash)
}

func TestStoreUndeclaredHelperNoHelpersField(t *testing.T) {
	e := newBundleEnv(t)
	c := e.rootC
	c.Object = "String.BrandNew"
	for name, imp := range map[string]string{
		"helper import": "burrowfn/h/" + e.helperKey.Hash, "other burrowfn": "burrowfn/x",
	} {
		in := e.input()
		in.Contract, in.Helpers = c, nil
		in.Body = []byte("package main\n\nimport h \"" + imp + "\"\n\nfunc Run(in In) (Out, error) { return Out{}, nil }\n")
		_, err := e.svc.Store(context.Background(), in)
		if !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: err = %v, want ErrInvalid", name, err)
		}
		if n := fnWritten(t, e, c); n != 0 {
			t.Errorf("%s: %d functions rows written before the lint", name, n)
		}
	}
}

func TestStoreHelpersStalePinInDiamond409(t *testing.T) {
	e := newBundleEnv(t)
	xHash, xPin, xID := putFn(t, e.st, "String.DiamondX", "package main // x\n")
	yHash, yPin, yID := putFn(t, e.st, "String.DiamondY", "package main // y\n", xPin)
	in := e.input()
	in.Body = []byte(importing(xHash, yHash))
	stale := []byte(xPin.BundleVersion)
	if stale[len(stale)-1] == '0' {
		stale[len(stale)-1] = '1'
	} else {
		stale[len(stale)-1] = '0'
	}
	in.Helpers = []HelperRef{{Burrow: xID, Pin: string(stale)}, {Burrow: yID, Pin: yPin.BundleVersion}}
	_, err := e.svc.Store(context.Background(), in)
	if !errors.Is(err, ErrHelperPinStale) || errors.Is(err, ErrInvalid) {
		t.Fatalf("err = %v, want the 409 class", err)
	}
	e.nothingWritten(t, "stale diamond")
}

func TestStoreHelpersWrongIDPath(t *testing.T) {
	e := newBundleEnv(t)
	in := e.input()
	in.Helpers = []HelperRef{{Burrow: "string/fake/path@" + e.helperKey.Hash, Pin: e.helperPin}}
	_, err := e.svc.Store(context.Background(), in)
	if !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "helpers[0].burrow is malformed") {
		t.Fatalf("err = %v", err)
	}
	e.nothingWritten(t, "wrong path")
}

func TestStoreHelpersCorruptClosure500(t *testing.T) {
	for name, corrupt := range map[string]func(t *testing.T, e *bundleEnv, cHash string){
		"body": func(t *testing.T, e *bundleEnv, cHash string) {
			if _, err := e.pool.Exec(context.Background(), `update renderings set body = 'package main // tampered' where intent_hash = $1`, cHash); err != nil {
				t.Fatal(err)
			}
		},
		"edge bundle version": func(t *testing.T, e *bundleEnv, cHash string) {
			if _, err := e.pool.Exec(context.Background(), `update rendering_helpers set helper_bundle_version = $2 where helper_hash = $1`,
				cHash, "bv1-"+strings.Repeat("7", 64)); err != nil {
				t.Fatal(err)
			}
		},
	} {
		e := newBundleEnv(t)
		cHash, cPin, _ := putFn(t, e.st, "String.DeepC", "package main // c\n")
		bHash, bPin, _ := putFn(t, e.st, "String.DeepB", "package main // b\n", cPin)
		aHash, aPin, aID := putFn(t, e.st, "String.DeepA", "package main // a\n", bPin)
		_ = bHash
		corrupt(t, e, cHash)
		in := e.input()
		in.Body = []byte(importing(aHash))
		in.Helpers = []HelperRef{{Burrow: aID, Pin: aPin.BundleVersion}}
		_, err := e.svc.Store(context.Background(), in)
		if !errors.Is(err, gate.ErrCorruptRendering) || errors.Is(err, ErrInvalid) {
			t.Errorf("%s: err = %v, want ErrCorruptRendering and not ErrInvalid", name, err)
		}
		e.nothingWritten(t, name)
	}
}

func TestStoreHelpersPinNotServedKinds(t *testing.T) {
	e := newBundleEnv(t)
	ctx := context.Background()
	suite := vector.Suite{{Name: "v", Category: "happy", Input: rawList(`"x"`), Expect: vector.Expect{Output: rawList(`"x"`)}}}
	mk := func(object string) (contract.Contract, string) {
		c := contract.Contract{Verb: "Convert", Object: object, Inputs: []contract.Param{{Name: "text", Type: "string"}}, Outputs: []string{"string"}}
		k, _, err := e.st.Put(ctx, c)
		if err != nil {
			t.Fatal(err)
		}
		return c, k.Hash
	}
	put := func(h, body, status string, verifiedAt *time.Time, suiteJSON []byte) {
		t.Helper()
		if _, err := e.st.PutRendering(ctx, catalog.Rendering{IntentHash: h, Lang: "go", Body: body, BehaviorHash: strings.Repeat("a", 64),
			Status: status, VerifiedAt: verifiedAt, SuiteJSON: suiteJSON}); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now().UTC()
	cases := map[string]func() (string, string){
		"candidate": func() (string, string) {
			_, h := mk("String.PinCandidate")
			if err := e.st.PutVectors(ctx, h, suite); err != nil {
				t.Fatal(err)
			}
			put(h, "package main // cand\n", "candidate", nil, nil)
			return h, "package main // cand\n"
		},
		"retired": func() (string, string) {
			h, _, _ := putFn(t, e.st, "String.PinRetired", "package main // ret\n")
			if _, err := e.pool.Exec(ctx, `update renderings set status = 'retired' where intent_hash = $1`, h); err != nil {
				t.Fatal(err)
			}
			return h, "package main // ret\n"
		},
		"unconfirmed suite": func() (string, string) {
			_, h := mk("String.PinUnconfirmed")
			if _, err := e.st.PutModelVectors(ctx, h, suite, "m"); err != nil {
				t.Fatal(err)
			}
			stored, err := e.st.Vectors(ctx, h)
			if err != nil {
				t.Fatal(err)
			}
			put(h, "package main // unc\n", "verified", &now, mustJSON(t, stored))
			return h, "package main // unc\n"
		},
		"superseded": func() (string, string) {
			h, _, _ := putFn(t, e.st, "String.PinSuperseded", "package main // first\n")
			stored, err := e.st.Vectors(ctx, h)
			if err != nil {
				t.Fatal(err)
			}
			put(h, "package main // second\n", "verified", &now, mustJSON(t, stored))
			return h, "package main // second\n"
		},
	}
	for name, mkHelper := range cases {
		h, body := mkHelper()
		bv, err := gate.BundleVersion(sha(body))
		if err != nil {
			t.Fatal(err)
		}
		hc, err := e.st.Get(ctx, h)
		if err != nil {
			t.Fatal(err)
		}
		k, err := hc.Key()
		if err != nil {
			t.Fatal(err)
		}
		in := e.input()
		in.Body = []byte(importing(h))
		in.Helpers = []HelperRef{{Burrow: gate.BundleID(k), Pin: bv}}
		_, err = e.svc.Store(ctx, in)
		if !errors.Is(err, ErrHelperPinStale) || errors.Is(err, ErrInvalid) {
			t.Errorf("%s: err = %v, want the 409 class", name, err)
		}
		e.nothingWritten(t, name)
	}
}

func TestStoreHelpersClosureCaps400(t *testing.T) {
	e := newBundleEnv(t)
	// 17 functions: top pins 8 leaves, top2 pins 7 others, and the root pins both
	leaf := func(i int) catalog.HelperPin {
		_, p, _ := putFn(t, e.st, "String.Leaf"+string(rune('A'+i)), "package main // leaf "+string(rune('a'+i))+"\n")
		return p
	}
	var l1, l2 []catalog.HelperPin
	for i := 0; i < 8; i++ {
		l1 = append(l1, leaf(i))
	}
	for i := 8; i < 15; i++ {
		l2 = append(l2, leaf(i))
	}
	topHash, topPin, topID := putFn(t, e.st, "String.TopOne", "package main // top\n", l1...)
	top2Hash, top2Pin, top2ID := putFn(t, e.st, "String.TopTwo", "package main // top2\n", l2...)
	in := e.input()
	in.Body = []byte(importing(topHash, top2Hash))
	in.Helpers = []HelperRef{{Burrow: topID, Pin: topPin.BundleVersion}, {Burrow: top2ID, Pin: top2Pin.BundleVersion}}
	_, err := e.svc.Store(context.Background(), in)
	if !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "more than 16") {
		t.Fatalf("17 functions: %v", err)
	}
	e.nothingWritten(t, "17 functions")
}

func TestStoreHelpersBodyBytesCap400(t *testing.T) {
	e := newBundleEnv(t)
	var hashes []string
	var refs []HelperRef
	for i := 0; i < 3; i++ {
		body := "package main // " + strings.Repeat("x", 700<<10) + string(rune('a'+i)) + "\n"
		h, p, id := putFn(t, e.st, "String.Big"+string(rune('A'+i)), body)
		hashes, refs = append(hashes, h), append(refs, HelperRef{Burrow: id, Pin: p.BundleVersion})
	}
	in := e.input()
	in.Body = []byte(importing(hashes...))
	in.Helpers = refs
	_, err := e.svc.Store(context.Background(), in)
	if !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "2 MiB") {
		t.Fatalf("err = %v", err)
	}
	e.nothingWritten(t, "2 MiB")
}

// A cycle that appears between the read-only pre-check and the write is caught by PutRendering's transaction.
func TestStoreHelpersCycleInTransaction400(t *testing.T) {
	e := newBundleEnv(t)
	ctx := context.Background()
	_, rootPin, _ := putFnC(t, e.st, e.rootC, e.rootSuite, "package main // v1\n")
	inner := e.svc.verifyFn
	e.svc.verifyFn = func(ctx context.Context, st *catalog.Store, r sandbox.Runner, l plugin.Language, hash string, body []byte, opt verify.Options) (verify.Outcome, error) {
		// a candidate of the helper that pins the root closes the loop
		now := time.Now().UTC()
		_ = now
		if _, err := e.st.PutRendering(ctx, catalog.Rendering{IntentHash: e.helperKey.Hash, Lang: "go", Body: "package main // closes the loop\n",
			BehaviorHash: strings.Repeat("a", 64), Status: "candidate", Helpers: []catalog.HelperPin{rootPin}}); err != nil {
			t.Error(err)
		}
		return inner(ctx, st, r, l, hash, body, opt)
	}
	_, err := e.svc.Store(ctx, e.input())
	if !errors.Is(err, ErrInvalid) || !errors.Is(err, catalog.ErrHelperCycle) {
		t.Fatalf("err = %v, want a 400 wrapping ErrHelperCycle", err)
	}
}

// An import path written with an escape is the same path to the compiler, and to the lint: with no helpers declared
// the store refuses it before anything is written.
func TestStoreEscapedHelperImportWritesNothing(t *testing.T) {
	e := newBundleEnv(t)
	c := e.rootC
	c.Object = "String.EscapedImport"
	for name, imp := range map[string]string{
		"escaped helper import":  `"\x62urrowfn/h/` + e.helperKey.Hash + `"`,
		"escaped other burrowfn": `"\x62urrowfn/x"`,
		"raw string path":        "`burrowfn/h/" + e.helperKey.Hash + "`",
	} {
		c := c
		c.Traits = []string{name} // one function per case, so a row left by one is not seen by the next
		in := e.input()
		in.Contract, in.Helpers = c, nil
		in.Body = []byte("package main\n\nimport h " + imp + "\n\nfunc Run(in In) (Out, error) { return Out{}, nil }\n")
		_, err := e.svc.Store(context.Background(), in)
		if !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: err = %v, want ErrInvalid", name, err)
		}
		if n := fnWritten(t, e, c); n != 0 {
			t.Errorf("%s: %d functions rows written before the lint", name, n)
		}
	}
	// a body that does not parse takes the 4g path: stored, then refused by the compile
	c.Traits = []string{"unparseable"}
	in := e.input()
	in.Contract, in.Helpers, in.Body = c, nil, []byte("not go at all")
	if _, err := e.svc.Store(context.Background(), in); err == nil {
		t.Error("an unparseable body was accepted")
	}
	if n := fnWritten(t, e, c); n != 1 {
		t.Errorf("unparseable body: %d functions rows, want 1 (the 4g path writes the contract first)", n)
	}
}
