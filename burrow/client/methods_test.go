package client

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"reflect"
	"sync"
	"testing"

	"github.com/TeamGopher/burrow/contract"
	"github.com/TeamGopher/burrow/vector"
)

type captured struct {
	method, uri, ctype, accept string
	body                       string
}

func capture(t *testing.T, fixture string) (*Client, func() []captured) {
	t.Helper()
	var mu sync.Mutex
	var got []captured
	c, _, _ := newTest(t, func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		got = append(got, captured{r.Method, r.RequestURI, r.Header.Get("Content-Type"), r.Header.Get("Accept"), string(b)})
		mu.Unlock()
		writeJSON(w, 200, fixture)
	})
	return c, func() []captured { mu.Lock(); defer mu.Unlock(); return append([]captured(nil), got...) }
}

func decodeBody(t *testing.T, s string) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(s), &m); err != nil {
		t.Fatalf("body %q: %v", s, err)
	}
	return m
}

func wantBody(t *testing.T, got captured, want string) {
	t.Helper()
	var w any
	if err := json.Unmarshal([]byte(want), &w); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(decodeBody(t, got.body), w) {
		t.Errorf("body\n got %s\nwant %s", got.body, want)
	}
	if got.method != "POST" || got.ctype != "application/json" || got.accept != "application/json" {
		t.Errorf("headers: %+v", got)
	}
}

const emptyContract = `{"verb":"v","object":"o","inputs":[],"outputs":[],"effects":[],"traits":[],"failures":[]}`
const testContractJSON = `{"verb":"parse","object":"url","inputs":[{"name":"s","type":"string"}],"outputs":["string"],"effects":[],"traits":[],"failures":[]}`

func TestRequestBodies(t *testing.T) {
	ctx := context.Background()
	nilContract := contract.Contract{Verb: "v", Object: "o"}
	suite := vector.Suite{{Name: "n", Category: "happy", Input: []json.RawMessage{json.RawMessage(`1`)}, Expect: vector.Expect{Output: []json.RawMessage{json.RawMessage(`2`)}}}}
	suiteJSON := `[{"name":"n","category":"happy","input":[1],"expect":{"output":[2]}}]`

	c, got := capture(t, fixtureDoc("LookupResult"))
	if _, err := c.Lookup(ctx, nilContract, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Lookup(ctx, testContract, "python"); err != nil {
		t.Fatal(err)
	}
	g := got()
	if g[0].uri != "/v1/lookup" {
		t.Errorf("uri %s", g[0].uri)
	}
	wantBody(t, g[0], `{"contract":`+emptyContract+`}`)
	wantBody(t, g[1], `{"contract":`+testContractJSON+`,"lang":"python"}`)
	if nilContract.Inputs != nil || nilContract.Outputs != nil {
		t.Error("the caller's contract was modified")
	}

	c, got = capture(t, fixtureDoc("StoreResult"))
	if _, err := c.Store(ctx, StoreRequest{Contract: nilContract, Vectors: suite, Body: "package main\n<&>"}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Store(ctx, StoreRequest{Contract: testContract, Vectors: suite, Body: "b", Lang: "python"}); err != nil {
		t.Fatal(err)
	}
	g = got()
	if g[0].uri != "/v1/store" {
		t.Errorf("uri %s", g[0].uri)
	}
	wantBody(t, g[0], `{"contract":`+emptyContract+`,"vectors":`+suiteJSON+`,"body":"package main\n<&>"}`)
	wantBody(t, g[1], `{"contract":`+testContractJSON+`,"vectors":`+suiteJSON+`,"body":"b","lang":"python"}`)

	c, got = capture(t, fixtureDoc("BuildStart"))
	if _, err := c.Build(ctx, "k/a@0123456789ab", "python"); err != nil {
		t.Fatal(err)
	}
	g = got()
	if g[0].uri != "/v1/build" {
		t.Errorf("uri %s", g[0].uri)
	}
	wantBody(t, g[0], `{"key":"k/a@0123456789ab","lang":"python"}`)

	c, got = capture(t, fixtureDoc("ConfirmResult"))
	if _, err := c.ConfirmVectors(ctx, keyVal, h64a); err != nil {
		t.Fatal(err)
	}
	g = got()
	wantBody(t, g[0], `{"suite_sha256":"`+h64a+`"}`)

	c, got = capture(t, fixtureDoc("GenerateStart"))
	for _, req := range []GenerateRequest{
		{Contract: nilContract},
		{Contract: testContract, Lang: "go", Vectors: vector.Suite{}, Correlation: "gm-1"},
		{Contract: testContract, Lang: "go", Vectors: suite},
	} {
		if _, err := c.Generate(ctx, req); err != nil {
			t.Fatal(err)
		}
	}
	g = got()
	if g[0].uri != "/v1/generate" {
		t.Errorf("uri %s", g[0].uri)
	}
	wantBody(t, g[0], `{"contract":`+emptyContract+`,"lang":"go"}`)
	wantBody(t, g[1], `{"contract":`+testContractJSON+`,"lang":"go","vectors":[],"correlation":"gm-1"}`)
	wantBody(t, g[2], `{"contract":`+testContractJSON+`,"lang":"go","vectors":`+suiteJSON+`}`)
}

func TestNilVectorInputSentAsEmptyArray(t *testing.T) {
	c, got := capture(t, fixtureDoc("StoreResult"))
	_, err := c.Store(context.Background(), StoreRequest{Contract: testContract, Vectors: vector.Suite{{Name: "n", Category: "happy"}}, Body: "b"})
	if err != nil {
		t.Fatal(err)
	}
	wantBody(t, got()[0], `{"contract":`+testContractJSON+`,"vectors":[{"name":"n","category":"happy","input":[],"expect":{}}],"body":"b"}`)
}

func TestGetRequestsHaveNoBody(t *testing.T) {
	ctx := context.Background()
	c, got := capture(t, fixtureDoc("FunctionResult"))
	c.GetFunction(ctx, keyVal, "go")
	g := got()
	if g[0].method != "GET" || g[0].body != "" || g[0].ctype != "" || g[0].accept != "application/json" {
		t.Errorf("%+v", g[0])
	}
}

func TestMethodsDecode(t *testing.T) {
	ctx := context.Background()
	c, _ := capture(t, fixtureDoc("LookupResult"))
	if r, err := c.Lookup(ctx, testContract, ""); err != nil || r.Outcome != "exact" || r.Rendering == nil || r.Rendering.Lang != "go" {
		t.Errorf("lookup %+v %v", r, err)
	}
	c, _ = capture(t, fixtureDoc("StoreResult"))
	if r, err := c.Store(ctx, StoreRequest{Contract: testContract, Body: "b"}); err != nil || r.Status != "candidate" {
		t.Errorf("store %+v %v", r, err)
	}
	c, _ = capture(t, fixtureDoc("FunctionResult"))
	if r, err := c.GetFunction(ctx, keyVal, "go"); err != nil || r.Key != keyVal {
		t.Errorf("get %+v %v", r, err)
	}
	c, _ = capture(t, fixtureDoc("VectorsResult"))
	if r, err := c.Vectors(ctx, keyVal); err != nil || r.SuiteSHA256 != h64a {
		t.Errorf("vectors %+v %v", r, err)
	}
	c, _ = capture(t, fixtureDoc("ConfirmResult"))
	if r, err := c.ConfirmVectors(ctx, keyVal, h64a); err != nil || !r.Confirmed {
		t.Errorf("confirm %+v %v", r, err)
	}
	c, _ = capture(t, fixtureDoc("BuildStart"))
	if r, err := c.Build(ctx, keyVal, "python"); err != nil || r.Status != "queued" {
		t.Errorf("build %+v %v", r, err)
	}
	c, _ = capture(t, fixtureDoc("GenerateStart"))
	if r, err := c.Generate(ctx, GenerateRequest{Contract: testContract}); err != nil || r.Kind != "generate" {
		t.Errorf("generate %+v %v", r, err)
	}
	c, _ = capture(t, fixtureDoc("BuildStatus"))
	if r, err := c.BuildStatus(ctx, id32v); err != nil || r.Status != "verified" {
		t.Errorf("status %+v %v", r, err)
	}
	// A response that breaks the strict rules is an error, not a half-filled result.
	c, _ = capture(t, `{"outcome":"none"}`)
	if r, err := c.Lookup(ctx, testContract, ""); err == nil || r != nil {
		t.Errorf("incomplete response accepted: %+v %v", r, err)
	}
}
