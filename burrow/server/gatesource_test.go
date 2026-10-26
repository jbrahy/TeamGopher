package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/TeamGopher/burrow/catalog"
	"github.com/TeamGopher/burrow/contract"
	"github.com/TeamGopher/burrow/gate"
	"github.com/TeamGopher/burrow/vector"
)

// placeholderSuite is a one-vector suite; the catalog does not check it against the contract.
func placeholderSuite() vector.Suite {
	return vector.Suite{{Name: "placeholder", Category: "happy", Input: []json.RawMessage{json.RawMessage(`"x"`)},
		Expect: vector.Expect{Output: []json.RawMessage{json.RawMessage(`true`)}}}}
}

// putModelVerified stores c with an unconfirmed model suite and a verified go rendering of body against it.
func putModelVerified(t *testing.T, st *catalog.Store, c contract.Contract, body string) string {
	t.Helper()
	ctx := context.Background()
	key, _, err := st.Put(ctx, c)
	if err != nil {
		t.Fatal(err)
	}
	if ins, err := st.PutModelVectors(ctx, key.Hash, placeholderSuite(), "fake/p1"); err != nil || !ins {
		t.Fatalf("put model vectors: %v %v", ins, err)
	}
	ver := time.Now().UTC()
	if _, err := st.PutRendering(ctx, catalog.Rendering{
		IntentHash: key.Hash, Lang: "go", Body: body, BehaviorHash: strings.Repeat("a", 64),
		Status: "verified", VerifiedAt: &ver, SuiteJSON: storedSuiteJSON(t, st, key.Hash),
	}); err != nil {
		t.Fatal(err)
	}
	return key.Hash
}

// putUnserved stores c with one go rendering of the given status (candidate or retired).
func putUnserved(t *testing.T, st *catalog.Store, c contract.Contract, status string) string {
	t.Helper()
	ctx := context.Background()
	key, _, err := st.Put(ctx, c)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.PutRendering(ctx, catalog.Rendering{
		IntentHash: key.Hash, Lang: "go", Body: "package main", BehaviorHash: strings.Repeat("a", 64), Status: status,
	}); err != nil {
		t.Fatal(err)
	}
	return key.Hash
}

// roleEmbedder returns one fixed vector and records the roles it was asked for.
type roleEmbedder struct {
	mu    sync.Mutex
	vec   []float32
	err   error
	roles []catalog.Role
	texts []string
}

func (e *roleEmbedder) Model() string { return "fake-model" }

func (e *roleEmbedder) Embed(_ context.Context, text string, role catalog.Role) ([]float32, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.roles = append(e.roles, role)
	e.texts = append(e.texts, text)
	return e.vec, e.err
}

var _ gate.Source = GateSource{}

func TestGateSourceServedHidesUnconfirmed(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	c := otherContract("Slugify")
	hash := putModelVerified(t, st, c, "package main // pending")
	g := GateSource{Store: st}

	cand, err := g.Exact(ctx, hash)
	if err != nil || cand == nil {
		t.Fatalf("exact: %+v %v", cand, err)
	}
	k, _ := c.Key()
	if cand.Key != k || cand.Contract.Verb != "Slugify" {
		t.Fatalf("exact candidate: %+v", cand)
	}
	s, err := g.Served(ctx, hash)
	if err != nil || s != nil {
		t.Fatalf("unconfirmed served: %+v %v", s, err)
	}
	aw, err := g.AwaitingConfirmation(ctx, hash)
	if err != nil || !aw {
		t.Fatalf("awaiting: %v %v", aw, err)
	}

	// A caller-suite function is served and not awaiting.
	body := "package main // served"
	h2 := putVerified(t, st, otherContract("Slug"), body)
	s, err = g.Served(ctx, h2)
	if err != nil || s == nil {
		t.Fatalf("served: %+v %v", s, err)
	}
	sum := sha256.Sum256([]byte(body))
	if s.Version != 1 || s.Body != body || s.ContentHash != hex.EncodeToString(sum[:]) ||
		s.BehaviorHash != strings.Repeat("a", 64) || s.VerifiedAt.IsZero() {
		t.Fatalf("served rendering: %+v", s)
	}
	if aw, err := g.AwaitingConfirmation(ctx, h2); err != nil || aw {
		t.Fatalf("caller awaiting: %v %v", aw, err)
	}

	// Unknown function: no candidate, nothing served, nothing awaiting.
	unknown := strings.Repeat("f", 64)
	if cand, err := g.Exact(ctx, unknown); err != nil || cand != nil {
		t.Fatalf("unknown exact: %+v %v", cand, err)
	}
	if s, err := g.Served(ctx, unknown); err != nil || s != nil {
		t.Fatalf("unknown served: %+v %v", s, err)
	}
	if aw, err := g.AwaitingConfirmation(ctx, unknown); err != nil || aw {
		t.Fatalf("unknown awaiting: %v %v", aw, err)
	}
}

func TestGateSourceServedSkipsRetired(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	g := GateSource{Store: st}
	for _, status := range []string{"retired", "candidate"} {
		hash := putUnserved(t, st, otherContract("Slug"+status), status)
		if s, err := g.Served(ctx, hash); err != nil || s != nil {
			t.Fatalf("%s served: %+v %v", status, s, err)
		}
		if aw, err := g.AwaitingConfirmation(ctx, hash); err != nil || aw {
			t.Fatalf("%s awaiting: %v %v", status, aw, err)
		}
	}
	// A superseded model suite retires the verified body: it stops being served.
	hash := putModelVerified(t, st, otherContract("Slugger"), "package main // old")
	other := placeholderSuite()
	other[0].Name = "replacement"
	if err := st.PutVectors(ctx, hash, other); err != nil {
		t.Fatal(err)
	}
	if s, err := g.Served(ctx, hash); err != nil || s != nil {
		t.Fatalf("retired served: %+v %v", s, err)
	}
	if aw, err := g.AwaitingConfirmation(ctx, hash); err != nil || aw {
		t.Fatalf("retired awaiting: %v %v", aw, err)
	}
}

func TestGateSourceNearestServedOnly(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	served := otherContract("Slugify")
	hServed := putVerified(t, st, served, "package main")
	hModel := putModelVerified(t, st, otherContract("Slugize"), "package main")
	hCand := putUnserved(t, st, otherContract("Slugate"), "candidate")
	for _, h := range []string{hServed, hModel, hCand} {
		embedStored(t, st, h, 3)
	}
	e := &roleEmbedder{vec: unitVec(3)}
	g := GateSource{Store: st, Embed: e}
	want := otherContract("Slug")
	got, err := g.Nearest(ctx, want, 4)
	if err != nil {
		t.Fatal(err)
	}
	k, _ := served.Key()
	if len(got) != 1 || got[0].Key != k || got[0].Contract.Verb != "Slugify" {
		t.Fatalf("nearest: %+v", got)
	}
	canon, _ := want.Canonical()
	if len(e.roles) != 1 || e.roles[0] != catalog.RoleQuery || e.texts[0] != canon {
		t.Fatalf("embed calls: roles %v texts %q", e.roles, e.texts)
	}
}

func TestGateSourceNoEmbedder(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	if _, err := (GateSource{Store: st}).Nearest(ctx, otherContract("Slug"), 4); !errors.Is(err, gate.ErrNoEmbedder) {
		t.Fatalf("nil embedder: %v", err)
	}
	boom := errors.New("embedder down")
	_, err := (GateSource{Store: st, Embed: &roleEmbedder{err: boom}}).Nearest(ctx, otherContract("Slug"), 4)
	if !errors.Is(err, boom) || errors.Is(err, gate.ErrNoEmbedder) {
		t.Fatalf("embedder error: %v", err)
	}
}

// Nearest nominates Go-served functions only: a function verified only in Python is never returned, and closer
// Python-only neighbours do not push the Go twin out of the k nearest.
func TestGateSourceNearestGoOnly(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	var py []string
	for _, verb := range []string{"Slugify", "Slugize"} {
		key, _, err := st.Put(ctx, otherContract(verb))
		if err != nil {
			t.Fatal(err)
		}
		putVerifiedLangBody(t, st, key.Hash, "python", "pybody")
		embedStored(t, st, key.Hash, 3)
		py = append(py, key.Hash)
	}
	twin := otherContract("Slugate")
	hGo := putVerified(t, st, twin, "package main")
	farther := unitVec(3)
	farther[4] = 0.5 // farther from the query than both python-only functions
	if err := st.SetEmbedding(ctx, hGo, farther, "fake-model"); err != nil {
		t.Fatal(err)
	}
	g := GateSource{Store: st, Embed: &roleEmbedder{vec: unitVec(3)}}
	for _, k := range []int{1, 2, 4} {
		got, err := g.Nearest(ctx, otherContract("Slug"), k)
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 1 || got[0].Key.Hash != hGo {
			t.Fatalf("k=%d: nearest %+v, want only the Go twin %s (python-only %v)", k, got, hGo, py)
		}
	}
}

// Nearest ranks functions with the requester's verb and object first (ruling R-crowd): a same verb and object twin
// farther from the query than three unrelated same-signature functions still takes the first of the k places, the
// rest follow by distance, and k caps the list.
func TestGateSourceNearestRanksVerbObject(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	for _, verb := range []string{"Slugify", "Slugize", "Slugate"} {
		embedStored(t, st, putVerified(t, st, otherContract(verb), "package main"), 3) // distance 0 from the query
	}
	twin := otherContract("slug")
	twin.Failures = []string{"too_long"}
	hTwin := putVerified(t, st, twin, "package main")
	embedStored(t, st, hTwin, 5) // distance 1
	g := GateSource{Store: st, Embed: &roleEmbedder{vec: unitVec(3)}}
	for _, k := range []int{1, 2, 4} {
		got, err := g.Nearest(ctx, otherContract("Slug"), k)
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != k || got[0].Key.Hash != hTwin {
			t.Fatalf("k=%d: nearest %+v, want %d with the verb and object twin %s first", k, got, k, hTwin)
		}
		for _, c := range got[1:] {
			if c.Key.Hash == hTwin {
				t.Fatalf("k=%d: twin nominated twice", k)
			}
		}
	}
}

// A stored contract whose key is not the hash it is stored under (a corrupt row) is refused by Exact and Nearest,
// never nominated as a candidate under the wrong key.
func TestGateSourceRejectsCorruptStoredContract(t *testing.T) {
	st, pool := newTestStorePool(t)
	ctx := context.Background()
	h := putVerified(t, st, otherContract("Slugify"), "package main")
	embedStored(t, st, h, 3)
	other, err := json.Marshal(otherContract("Slugize"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `update functions set contract = $1 where intent_hash = $2`, other, h); err != nil {
		t.Fatal(err)
	}
	g := GateSource{Store: st, Embed: &roleEmbedder{vec: unitVec(3)}}
	if c, err := g.Exact(ctx, h); err == nil || !strings.Contains(err.Error(), "has key hash") {
		t.Fatalf("exact: %+v %v", c, err)
	}
	if c, err := g.Nearest(ctx, otherContract("Slug"), 4); err == nil || !strings.Contains(err.Error(), "has key hash") {
		t.Fatalf("nearest: %+v %v", c, err)
	}
}

func TestGateSourceServedLoadsClosure(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	dHash, dPin, _ := putFn(t, st, "String.GsD", "package main // d\n")
	bHash, bPin, _ := putFn(t, st, "String.GsB", "package main // b\n", dPin)
	cHash, cPin, _ := putFn(t, st, "String.GsC", "package main // c\n", dPin)
	rootBody := "package main // root\n"
	rHash, rPin, _ := putFn(t, st, "String.GsRoot", rootBody, bPin, cPin)
	got, err := GateSource{Store: st}.Served(ctx, rHash)
	if err != nil || got == nil {
		t.Fatalf("served: %+v %v", got, err)
	}
	if len(got.Helpers) != 3 {
		t.Fatalf("%d helpers, want 3 (each once)", len(got.Helpers))
	}
	by := map[string]gate.Helper{}
	var direct []string
	for _, h := range got.Helpers {
		by[h.Key.Hash] = h
		if h.Direct {
			direct = append(direct, h.Key.Hash)
		}
	}
	if !by[bHash].Direct || !by[cHash].Direct || by[dHash].Direct {
		t.Fatalf("direct flags: %+v", by)
	}
	if len(by[bHash].Requires) != 1 || by[bHash].Requires[0] != dHash || by[dHash].Pin != dPin.BundleVersion || by[bHash].Pin != bPin.BundleVersion {
		t.Fatalf("requires or pins: %+v", by)
	}
	v, err := gate.CheckClosure(rHash, got.Body, got.ContentHash, direct, got.Helpers)
	if err != nil || v != rPin.BundleVersion {
		t.Fatalf("closure check: %q %v, want %q", v, err, rPin.BundleVersion)
	}
	// a self-contained function has no helpers
	if s, err := (GateSource{Store: st}).Served(ctx, dHash); err != nil || s == nil || len(s.Helpers) != 0 {
		t.Fatalf("leaf served: %+v %v", s, err)
	}
}

func TestGateSourceUnservableClosure(t *testing.T) {
	st, pool := newTestStorePool(t)
	ctx := context.Background()
	hHash, hPin, _ := putFn(t, st, "String.GsH", "package main // h\n")
	rHash, _, _ := putFn(t, st, "String.GsR", "package main // r\n", hPin)
	if s, err := (GateSource{Store: st}).Served(ctx, rHash); err != nil || s == nil {
		t.Fatalf("before: %+v %v", s, err)
	}
	// the helper's function gets an unconfirmed model suite
	if _, err := pool.Exec(ctx, `update test_vectors set source = 'model', proposer = 'x', confirmed_at = null, confirmed_by = null
		where intent_hash = $1`, hHash); err != nil {
		t.Fatal(err)
	}
	if s, err := (GateSource{Store: st}).Served(ctx, rHash); err != nil || s != nil {
		t.Fatalf("unservable closure served: %+v %v", s, err)
	}
}

func TestGateSourceRejectsCorruptHelperContract(t *testing.T) {
	st, pool := newTestStorePool(t)
	ctx := context.Background()
	hHash, hPin, _ := putFn(t, st, "String.GsCorruptH", "package main // h\n")
	rHash, _, _ := putFn(t, st, "String.GsCorruptR", "package main // r\n", hPin)
	if _, err := pool.Exec(ctx, `update functions set contract = jsonb_set(contract, '{failures}', '["extra"]') where intent_hash = $1`, hHash); err != nil {
		t.Fatal(err)
	}
	s, err := GateSource{Store: st}.Served(ctx, rHash)
	if !errors.Is(err, gate.ErrCorruptRendering) || s != nil {
		t.Fatalf("served %+v err %v, want ErrCorruptRendering", s, err)
	}
}

func TestGateSourceDiamondEdgeMismatch(t *testing.T) {
	st, pool := newTestStorePool(t)
	ctx := context.Background()
	h1, p1, _ := putFn(t, st, "String.GsH1", "package main // h1\n")
	_, p2, _ := putFn(t, st, "String.GsH2", "package main // h2\n", p1)
	rHash, _, _ := putFn(t, st, "String.GsDiamondR", "package main // r\n", p1, p2)
	if s, err := (GateSource{Store: st}).Served(ctx, rHash); err != nil || s == nil || len(s.Helpers) != 2 {
		t.Fatalf("before: %+v %v", s, err)
	}
	if _, err := pool.Exec(ctx, `update rendering_helpers set helper_bundle_version = $3 where intent_hash = $1 and helper_hash = $2`,
		rHash, h1, "bv1-"+strings.Repeat("7", 64)); err != nil {
		t.Fatal(err)
	}
	s, err := GateSource{Store: st}.Served(ctx, rHash)
	if !errors.Is(err, gate.ErrCorruptRendering) || s != nil {
		t.Fatalf("served %+v err %v, want ErrCorruptRendering", s, err)
	}
}

func TestGateSourceEdgeContentMismatch(t *testing.T) {
	st, pool := newTestStorePool(t)
	ctx := context.Background()
	h1, p1, _ := putFn(t, st, "String.GsEdgeH", "package main // h\n")
	rHash, _, _ := putFn(t, st, "String.GsEdgeR", "package main // r\n", p1)
	if _, err := pool.Exec(ctx, `update rendering_helpers set helper_content_hash = $3 where intent_hash = $1 and helper_hash = $2`,
		rHash, h1, strings.Repeat("7", 64)); err != nil {
		t.Fatal(err)
	}
	if s, err := (GateSource{Store: st}).Served(ctx, rHash); !errors.Is(err, gate.ErrCorruptRendering) || s != nil {
		t.Fatalf("served %+v err %v, want ErrCorruptRendering", s, err)
	}
}

func TestGateSourceUnservableKinds(t *testing.T) {
	ctx := context.Background()
	for name, mod := range map[string]string{
		"retired":   `update renderings set status = 'retired' where intent_hash = $1`,
		"candidate": `update renderings set status = 'candidate', verified_at = null where intent_hash = $1`,
	} {
		st, pool := newTestStorePool(t)
		hHash, hPin, _ := putFn(t, st, "String.GsKindH", "package main // h\n")
		rHash, _, _ := putFn(t, st, "String.GsKindR", "package main // r\n", hPin)
		if _, err := pool.Exec(ctx, mod, hHash); err != nil {
			t.Fatal(err)
		}
		if s, err := (GateSource{Store: st}).Served(ctx, rHash); err != nil || s != nil {
			t.Errorf("%s: served %+v err %v", name, s, err)
		}
	}
	// the pinned rendering is no longer the lowest verified version: the edge names version 2 of a function whose
	// version 1 is still verified
	st, pool := newTestStorePool(t)
	hHash, hPin, _ := putFn(t, st, "String.GsLowH", "package main // h1\n")
	suite, err := st.Vectors(ctx, hHash)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	if _, err := st.PutRendering(ctx, catalog.Rendering{IntentHash: hHash, Lang: "go", Body: "package main // h2\n", BehaviorHash: strings.Repeat("a", 64),
		Status: "verified", VerifiedAt: &now, SuiteJSON: mustJSON(t, suite)}); err != nil {
		t.Fatal(err)
	}
	rHash, _, _ := putFn(t, st, "String.GsLowR", "package main // r\n", hPin)
	if _, err := pool.Exec(ctx, `update rendering_helpers set helper_version = 2 where intent_hash = $1`, rHash); err != nil {
		t.Fatal(err)
	}
	if s, err := (GateSource{Store: st}).Served(ctx, rHash); err != nil || s != nil {
		t.Errorf("not lowest: served %+v err %v", s, err)
	}
}
