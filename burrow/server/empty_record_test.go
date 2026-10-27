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
	"github.com/TeamGopher/burrow/internal/localrun"
	"github.com/TeamGopher/burrow/plugin"
	"github.com/TeamGopher/burrow/sandbox"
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

	// A requester that wants a record with a field gets no hit: the signature differs.
	other := c
	other.Outputs = []string{"record{a:int64}"}
	miss, err := cl.LookupWithVectors(ctx, client.LookupRequest{Contract: other, Vectors: nil})
	if err == nil && miss.Result != nil && *miss.Result == "hit" {
		t.Fatalf("a record{a:int64} request hit the record{} function: %+v", miss)
	}
}
