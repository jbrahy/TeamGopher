package server

import (
	"context"
	"io"
	"log"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/TeamGopher/burrow/catalog"
	"github.com/TeamGopher/burrow/client"
	"github.com/TeamGopher/burrow/contract"
	"github.com/TeamGopher/burrow/gate"
	"github.com/TeamGopher/burrow/internal/localrun"
	"github.com/TeamGopher/burrow/plugin"
	"github.com/TeamGopher/burrow/sandbox"
	"github.com/TeamGopher/burrow/vector"
	"github.com/TeamGopher/burrow/verify"
)

// A function whose output is the empty record record{} (examples/logline, a Go leaf) goes store, verify, lookup hit
// end to end with the local runner, through the real HTTP handler and the Go client: the client validates the hit,
// including its glue, which it rebuilds for the empty record and compares with the server's.
func TestEmptyRecordStoreVerifyLookup(t *testing.T) {
	needLocalGo(t)
	st, pool := newTestStorePool(t)
	lr := &localrun.Runner{}
	t.Cleanup(lr.Close)
	svc := New(st, nil, nil, sandbox.Runner{})
	svc.gateRunner = lr
	svc.verifyFn = func(ctx context.Context, st *catalog.Store, _ sandbox.Runner, l plugin.Language, hash string, body []byte, opt verify.Options) (verify.Outcome, error) {
		return verify.VerifyLangWith(ctx, st, lr, l, hash, body, opt)
	}
	ex := filepath.Join("..", "examples", "logline")
	c := loadContractAt(t, filepath.Join(ex, "contract.json"))
	suite := loadSuiteAt(t, filepath.Join(ex, "vectors.json"))
	body := readText(t, ex, "body.go.txt")

	token := strings.Repeat("t", 40)
	srv := httptest.NewServer(NewHandler(svc, token, log.New(io.Discard, "", 0)))
	defer srv.Close()
	cl, err := client.New(srv.URL, token)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	stored, err := cl.Store(ctx, client.StoreRequest{Contract: c, Vectors: suite, Body: body, Lang: "go"})
	if err != nil {
		t.Fatal(err)
	}
	if stored.Status != "verified" || !stored.Served {
		t.Fatalf("store: %+v", stored)
	}
	if n := rows(t, pool, `select count(*) from renderings where status = 'verified'`); n != 1 {
		t.Fatalf("%d verified renderings", n)
	}

	res, err := cl.LookupWithVectors(ctx, client.LookupRequest{Contract: c, Vectors: suite})
	if err != nil {
		t.Fatalf("lookup through the client: %v", err)
	}
	if res.Result == nil || *res.Result != "hit" || res.Bundle == nil || res.Trail == nil || res.Trail.Candidates[0].VectorGate.Passed != len(suite) {
		t.Fatalf("lookup: %+v", res)
	}
	var glue string
	for _, f := range res.Bundle.Files {
		if f.Role == "glue" {
			glue = f.Content
		}
	}
	if !strings.Contains(glue, "R0 struct{}") {
		t.Errorf("glue does not spell the empty record:\n%s", glue)
	}

	// The same function asked for with the output spelled differently is the same function.
	spelled := c
	spelled.Outputs = []string{" Record{ } "}
	again, err := cl.LookupWithVectors(ctx, client.LookupRequest{Contract: spelled, Vectors: suite})
	if err != nil || again.Result == nil || *again.Result != "hit" {
		t.Fatalf("lookup with another spelling: %+v %v", again, err)
	}

	// A requester that wants a record with a field gets no hit, and for the right reason: pinned to the record{}
	// function (the only way to make a function of another signature a candidate without an embedder), the type gate
	// compares the signatures and refuses.
	other := c
	other.Outputs = []string{"record{a:int64}"}
	otherSuite := mustSuite(t, other, `[{"input":["x"],"expect":{"output":[{"a":1}]}}]`)
	miss, err := cl.LookupWithVectors(ctx, client.LookupRequest{Contract: other, Vectors: otherSuite, Burrow: res.Bundle.ID, Pin: res.Bundle.Version})
	if err != nil {
		t.Fatalf("pinned lookup of another signature: %v", err)
	}
	if miss.Result == nil || *miss.Result != "miss" || miss.Reason == nil || *miss.Reason != "no_candidate" {
		t.Fatalf("a record{a:int64} request: %+v", miss)
	}
	if miss.Trail == nil || miss.Trail.Pinned == nil || !miss.Trail.Pinned.Resolved || len(miss.Trail.Candidates) != 1 ||
		miss.Trail.Candidates[0].TypeGate != "signature" || miss.Trail.Candidates[0].VectorGate.Status != "skipped" {
		t.Fatalf("trail %+v", miss.Trail)
	}
}

// Another function with the same signature and the empty record as its only result does not win a lookup for
// examples/logline, although the embedder nominates it: the contract has no observable result, so the gate considers the
// exact key only (the trail says so) and the lookalike is never run. The test first proves that the lookalike IS
// nominated (GateSource.Nearest returns it), so with the exact-only rule mutated off it would win and this test fails.
func TestEmptyRecordLookalikeDoesNotWin(t *testing.T) {
	needLocalGo(t)
	st, _ := newTestStorePool(t)
	lr := &localrun.Runner{}
	t.Cleanup(lr.Close)
	emb := vecEmbedder{vec: unitVec(0)} // every function gets the same vector: the lookalike is always the nearest
	svc := New(st, emb, nil, sandbox.Runner{})
	svc.gateRunner = lr
	svc.verifyFn = func(ctx context.Context, st *catalog.Store, _ sandbox.Runner, l plugin.Language, hash string, body []byte, opt verify.Options) (verify.Outcome, error) {
		return verify.VerifyLangWith(ctx, st, lr, l, hash, body, opt)
	}
	token := strings.Repeat("t", 40)
	srv := httptest.NewServer(NewHandler(svc, token, log.New(io.Discard, "", 0)))
	defer srv.Close()
	cl, err := client.New(srv.URL, token)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	ex := filepath.Join("..", "examples", "logline")
	c := loadContractAt(t, filepath.Join(ex, "contract.json"))
	suite := loadSuiteAt(t, filepath.Join(ex, "vectors.json"))
	body := readText(t, ex, "body.go.txt")

	metric := c
	metric.Verb, metric.Object = "Emit", "Metric.Emit"
	metric.Inputs = []contract.Param{{Name: "name", Type: "string"}}
	stored, err := cl.Store(ctx, client.StoreRequest{Contract: metric, Vectors: suite, Body: "package main\n\nfunc Run(in In) (Out, error) { return Out{}, nil }\n", Lang: "go"})
	if err != nil || stored.Status != "verified" {
		t.Fatalf("store the lookalike: %+v %v", stored, err)
	}
	mk, err := metric.Key()
	if err != nil {
		t.Fatal(err)
	}
	if err := catalog.EmbedFunction(ctx, st, emb, mk.Hash); err != nil {
		t.Fatal(err)
	}
	near, err := GateSource{Store: st, Embed: emb}.Nearest(ctx, c, 4)
	if err != nil || len(near) != 1 || near[0].Key != mk {
		t.Fatalf("the embedder does not nominate the lookalike (%v, %v): the test would prove nothing", near, err)
	}
	res, err := cl.LookupWithVectors(ctx, client.LookupRequest{Contract: c, Vectors: suite})
	if err != nil {
		t.Fatal(err)
	}
	if res.Result == nil || *res.Result != "miss" || res.Reason == nil || *res.Reason != "no_candidate" {
		t.Fatalf("the lookalike won or the miss has another reason: %+v", res)
	}
	if res.Trail == nil || res.Trail.Note == "" || res.Trail.Embedding != "skipped" || len(res.Trail.Candidates) != 0 {
		t.Fatalf("trail %+v", res.Trail)
	}
	// Storing the real function makes the exact lookup hit.
	if stored, err = cl.Store(ctx, client.StoreRequest{Contract: c, Vectors: suite, Body: body, Lang: "go"}); err != nil || stored.Status != "verified" {
		t.Fatalf("store logline: %+v %v", stored, err)
	}
	hit, err := cl.LookupWithVectors(ctx, client.LookupRequest{Contract: c, Vectors: suite})
	if err != nil || hit.Result == nil || *hit.Result != "hit" || hit.Trail.Note == "" {
		t.Fatalf("exact lookup: %+v %v", hit, err)
	}
}

func mustSuite(t *testing.T, c contract.Contract, raw string) vector.Suite {
	t.Helper()
	s, err := gate.PrepareVectors(c, []byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	return s
}
