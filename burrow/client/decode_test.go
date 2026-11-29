package client

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/TeamGopher/burrow/contract"
	"github.com/TeamGopher/burrow/vector"
)

const (
	h64a   = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	h64b   = "fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210"
	id32v  = "0123456789abcdef0123456789abcdef"
	keyVal = "parse url@0123456789ab"
)

const renderingJSON = `{"lang":"go","version":1,"body":"package f","behavior_hash":"` + h64a + `","content_hash":"` + h64b + `","verified_at":"2026-10-25T10:00:00Z"}`
const contractJSON = `{"verb":"parse","object":"url","inputs":[{"name":"s","type":"string"}],"outputs":["string"],"effects":[],"traits":[],"failures":["bad"]}`

func resp(ct, body string) *http.Response {
	h := http.Header{}
	if ct != "" {
		h.Set("Content-Type", ct)
	}
	h.Set("X-Request-Id", "0123456789abcdef")
	return &http.Response{StatusCode: 200, Header: h, Body: io.NopCloser(strings.NewReader(body))}
}

func jsonResp(body string) *http.Response { return resp("application/json; charset=utf-8", body) }

type fixture struct {
	name string
	doc  string
	mk   func() validator
	// optional lists the dotted paths whose absence is allowed (omitempty fields).
	optional map[string]bool
}

var fixtures = []fixture{
	{"Rendering", renderingJSON, func() validator { return new(Rendering) }, nil},
	{"LookupResult", `{"gate":"legacy","result":null,"reason":null,"bundle":null,"trail":null,"outcome":"exact","key":"` + keyVal + `","contract":` + contractJSON + `,"rendering":` + renderingJSON + `,"considered":[],"eligible":true,"awaiting_confirmation":false}`,
		func() validator { return new(legacyLookup) }, nil},
	{"GateResult", wireExample("lookup_hit.json"), func() validator { return &gateReply{want: wordsContract} }, nil},
	{"StoreResult", `{"key":"` + keyVal + `","created":true,"status":"candidate","version":1,"behavior":"x","embedded":false,"reused":false,"served":false,"failures":[{"vector":"v","expected":"e","actual":"a"}],"provenance":null}`,
		func() validator { return new(StoreResult) }, nil},
	{"FunctionResult", `{"key":"` + keyVal + `","rendering":` + renderingJSON + `,"provenance":[]}`, func() validator { return new(FunctionResult) }, nil},
	{"VectorsResult", `{"key":"` + keyVal + `","vectors":[{"name":"n","category":"c","input":["a"],"expect":{"output":["b"]}}],"source":"caller","confirmed":true,"suite_sha256":"` + h64a + `"}`,
		func() validator { return new(VectorsResult) }, map[string]bool{"$.vectors[0].expect.output": true, "$.vectors[0].expect.failure": true}},
	{"ConfirmResult", `{"key":"` + keyVal + `","source":"model","confirmed":true,"served":true,"embedded":false}`, func() validator { return new(ConfirmResult) }, nil},
	{"BuildStart", `{"id":"` + id32v + `","key":"` + keyVal + `","lang":"go","status":"queued","rendering":null}`, func() validator { return new(BuildStart) }, nil},
	{"GenerateStart", `{"id":"` + id32v + `","key":"` + keyVal + `","lang":"go","kind":"generate","status":"queued","vectors_source":null,"rendering":null,"correlation":null,"provenance":null}`,
		func() validator { return new(GenerateStart) }, nil},
	{"BuildStatus", `{"id":"` + id32v + `","key":"` + keyVal + `","lang":"go","status":"verified","attempts":1,"error":null,"rendering":` + renderingJSON + `,"created_at":"2026-10-25T10:00:00Z","finished_at":"2026-10-25T10:01:00Z","kind":"generate","vectors_source":"model","vectors_proposed":3,"vectors_accepted":2,"correlation":"c","history":[{"attempt":1,"status":"verified","duration_ms":12}],"provenance":null}`,
		func() validator { return new(BuildStatus) }, nil},
}

func TestFixturesDecode(t *testing.T) {
	for _, f := range fixtures {
		if err := decodeStrict(jsonResp(f.doc), "GET /x", f.mk()); err != nil {
			t.Errorf("%s: %v", f.name, err)
		}
	}
}

func TestDecodeStrictRejectsUnknownField(t *testing.T) {
	for _, f := range fixtures {
		var m map[string]any
		if err := json.Unmarshal([]byte(f.doc), &m); err != nil {
			t.Fatal(err)
		}
		m["surprise_field"] = 1
		b, _ := json.Marshal(m)
		err := decodeStrict(jsonResp(string(b)), "GET /x", f.mk())
		if err == nil || !strings.Contains(err.Error(), "unknown field") {
			t.Errorf("%s: top level unknown field: %v", f.name, err)
		}
	}
	// nested
	doc := strings.Replace(renderingJSON, `"lang":"go"`, `"lang":"go","extra":1`, 1)
	err := decodeStrict(jsonResp(doc), "GET /x", new(Rendering))
	if err == nil || !strings.Contains(err.Error(), "unknown field") {
		t.Errorf("nested unknown field: %v", err)
	}
	// case-different key is not the field
	doc = strings.Replace(renderingJSON, `"lang"`, `"Lang"`, 1)
	if err := decodeStrict(jsonResp(doc), "GET /x", new(Rendering)); err == nil {
		t.Error("case-insensitive key accepted")
	}
}

// dropEach calls fn with every document obtained by deleting exactly one key (at any depth) from doc, and the path
// of the deleted key.
func dropEach(doc any, path string, root any, fn func(path string, mutated []byte)) {
	switch d := doc.(type) {
	case map[string]any:
		for k := range d {
			saved := d[k]
			delete(d, k)
			b, _ := json.Marshal(root)
			fn(path+"."+k, b)
			d[k] = saved
			dropEach(saved, path+"."+k, root, fn)
		}
	case []any:
		for i, el := range d {
			dropEach(el, fmt.Sprintf("%s[%d]", path, i), root, fn)
		}
	}
}

func TestDecodeStrictRejectsMissingField(t *testing.T) {
	for _, f := range fixtures {
		var root any
		if err := json.Unmarshal([]byte(f.doc), &root); err != nil {
			t.Fatal(err)
		}
		n := 0
		dropEach(root, "$", root, func(path string, b []byte) {
			n++
			err := decodeStrict(jsonResp(string(b)), "GET /x", f.mk())
			if f.optional[path] {
				if err != nil {
					t.Errorf("%s: dropping optional %s failed: %v", f.name, path, err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), path+" missing") {
				t.Errorf("%s: dropping %s: %v", f.name, path, err)
			}
		})
		if n == 0 {
			t.Errorf("%s: nothing dropped", f.name)
		}
	}
}

func TestDecodeStrictRejectsTrailingData(t *testing.T) {
	for _, tail := range []string{" {}", "x", "\n[]"} {
		err := decodeStrict(jsonResp(renderingJSON+tail), "GET /x", new(Rendering))
		if err == nil || !strings.Contains(err.Error(), "exactly one json value") {
			t.Errorf("tail %q: %v", tail, err)
		}
	}
	if err := decodeStrict(jsonResp(renderingJSON+"\n"), "GET /x", new(Rendering)); err != nil {
		t.Errorf("trailing newline: %v", err)
	}
}

func TestDecodeStrictRejectsWrongContentType(t *testing.T) {
	for _, ct := range []string{"text/plain", "", "application/jsonp", "text/html; charset=utf-8"} {
		err := decodeStrict(resp(ct, renderingJSON), "GET /x", new(Rendering))
		if err == nil || !strings.Contains(err.Error(), "content type") {
			t.Errorf("content type %q: %v", ct, err)
		}
	}
	if err := decodeStrict(resp("application/json", renderingJSON), "GET /x", new(Rendering)); err != nil {
		t.Errorf("plain application/json: %v", err)
	}
}

func TestDecodeStrictRejectsOversize(t *testing.T) {
	pad := func(n int) string { return `{"x":"` + strings.Repeat("a", n-8) + `"}` }
	err := decodeStrict(jsonResp(pad(maxResponseBytes+1)), "GET /x", new(Rendering))
	if err == nil || !strings.Contains(err.Error(), "larger than") {
		t.Errorf("oversize: %v", err)
	}
	// exactly the limit passes the size check and fails later for another reason
	err = decodeStrict(jsonResp(pad(maxResponseBytes)), "GET /x", new(Rendering))
	if err == nil || strings.Contains(err.Error(), "larger than") {
		t.Errorf("at the limit: %v", err)
	}
}

func TestDecodeStrictAllowsNullPointers(t *testing.T) {
	doc := `{"id":null,"key":"` + keyVal + `","lang":"go","status":"verified","rendering":` + renderingJSON + `}`
	if err := decodeStrict(jsonResp(doc), "POST /v1/build", new(BuildStart)); err != nil {
		t.Errorf("null id: %v", err)
	}
	doc = `{"gate":"legacy","result":null,"reason":null,"bundle":null,"trail":null,"outcome":"none","key":null,"contract":null,"rendering":null,"considered":[],"eligible":true,"awaiting_confirmation":false}`
	if err := decodeStrict(jsonResp(doc), "POST /v1/lookup", new(legacyLookup)); err != nil {
		t.Errorf("none lookup: %v", err)
	}
	// a null for a non-pointer scalar or struct is rejected
	doc = strings.Replace(renderingJSON, `"version":1`, `"version":null`, 1)
	if err := decodeStrict(jsonResp(doc), "GET /x", new(Rendering)); err == nil {
		t.Error("null version accepted")
	}
}

func TestDecodeStrictNullArray(t *testing.T) {
	cases := []struct {
		name string
		old  string
		new  string
		mk   func() validator
	}{
		{"considered", `"considered":[]`, `"considered":null`, func() validator { return new(legacyLookup) }},
		{"history", `"history":[{"attempt":1,"status":"verified","duration_ms":12}]`, `"history":null`, func() validator { return new(BuildStatus) }},
		{"failures", `"failures":[{"vector":"v","expected":"e","actual":"a"}]`, `"failures":null`, func() validator { return new(StoreResult) }},
	}
	for _, c := range cases {
		var doc string
		for _, f := range fixtures {
			if strings.Contains(f.doc, c.old) {
				doc = strings.Replace(f.doc, c.old, c.new, 1)
			}
		}
		if doc == "" {
			t.Fatalf("%s: fixture not found", c.name)
		}
		err := decodeStrict(jsonResp(doc), "GET /x", c.mk())
		if err == nil || !strings.Contains(err.Error(), c.name+" is null") {
			t.Errorf("%s: %v", c.name, err)
		}
	}
}

func TestVectorExpectOmitemptyOptional(t *testing.T) {
	doc := `{"key":"` + keyVal + `","vectors":[` +
		`{"name":"ok","category":"basic","input":["a"],"expect":{"output":["b"]}},` +
		`{"name":"bad","category":"error","input":["z"],"expect":{"failure":"bad"}}],` +
		`"source":"model","confirmed":false,"suite_sha256":"` + h64a + `"}`
	var v VectorsResult
	if err := decodeStrict(jsonResp(doc), "GET /x", &v); err != nil {
		t.Fatal(err)
	}
	if len(v.Vectors) != 2 || v.Vectors[1].Expect.Failure != "bad" || len(v.Vectors[0].Expect.Output) != 1 {
		t.Errorf("decoded %+v", v.Vectors)
	}
}

func TestProtocolErrorHasNoBody(t *testing.T) {
	const marker = "HOSTILE-MARKER-7f3a"
	bodies := []string{
		`{"` + marker + `":1}`,
		`{"lang":"` + marker + `","version":"` + marker + `"}`,
		marker + `{`,
		renderingJSON + marker,
		strings.Replace(renderingJSON, `"version":1`, `"version":"`+marker+`"`, 1),
		strings.Replace(renderingJSON, `"body":"package f"`, `"body":"`+marker+`","`+marker+`":1`, 1),
		`{"lang":{"` + marker + `":1}}`,
	}
	for _, b := range bodies {
		err := decodeStrict(jsonResp(b), "GET /x", new(Rendering))
		if err == nil {
			t.Errorf("accepted %.30q", b)
			continue
		}
		if strings.Contains(err.Error(), marker) {
			t.Errorf("error repeats the body: %v", err)
		}
	}
	// wrong content type with a hostile body
	err := decodeStrict(resp("text/plain", marker), "GET /x", new(Rendering))
	if err == nil || strings.Contains(err.Error(), marker) {
		t.Errorf("content type error: %v", err)
	}
}

func TestDecodeStrictErrorCarriesRequestID(t *testing.T) {
	err := decodeStrict(jsonResp(`{}`), "GET /x", new(Rendering))
	pe, ok := err.(*ProtocolError)
	if !ok || pe.RequestID != "0123456789abcdef" || pe.Op != "GET /x" || pe.StatusCode != 200 {
		t.Errorf("got %#v", err)
	}
}

func TestReadBodyClosesBody(t *testing.T) {
	c := &closeSpy{Reader: bytes.NewReader([]byte(renderingJSON))}
	r := jsonResp("")
	r.Body = c
	if err := decodeStrict(r, "GET /x", new(Rendering)); err != nil {
		t.Fatal(err)
	}
	if !c.closed {
		t.Error("body not closed")
	}
}

type closeSpy struct {
	io.Reader
	closed bool
}

func (c *closeSpy) Close() error { c.closed = true; return nil }

func rend(mut func(*Rendering)) *Rendering {
	r := &Rendering{Lang: "go", Version: 1, Body: "b", BehaviorHash: h64a, ContentHash: h64b}
	r.VerifiedAt = r.VerifiedAt.AddDate(2026, 1, 1)
	if mut != nil {
		mut(r)
	}
	return r
}

func TestDecodeStrictRejectsNullNonPointer(t *testing.T) {
	doc := strings.Replace(fixtureDoc("StoreResult"), `"created":true`, `"created":null`, 1)
	err := decodeStrict(jsonResp(doc), "POST /v1/store", new(StoreResult))
	if err == nil || !strings.Contains(err.Error(), "$.created is null") {
		t.Errorf("null bool: %v", err)
	}
}

func TestZeroInputVector(t *testing.T) {
	for _, in := range []string{`[]`, `null`} {
		doc := `{"key":"` + keyVal + `","vectors":[{"name":"now","category":"happy","input":` + in + `,"expect":{"output":["x"]}}],"source":"caller","confirmed":true,"suite_sha256":"` + h64a + `"}`
		var v VectorsResult
		if err := decodeStrict(jsonResp(doc), "GET /x", &v); err != nil {
			t.Fatalf("input %s: %v", in, err)
		}
		if v.Vectors[0].Input == nil {
			t.Errorf("input %s decoded to nil, want empty", in)
		}
	}
	// a missing input key is still an error
	doc := `{"key":"` + keyVal + `","vectors":[{"name":"now","category":"happy","expect":{"output":["x"]}}],"source":"caller","confirmed":true,"suite_sha256":"` + h64a + `"}`
	if err := decodeStrict(jsonResp(doc), "GET /x", new(VectorsResult)); err == nil || !strings.Contains(err.Error(), "input missing") {
		t.Errorf("missing input: %v", err)
	}
	// other null arrays in a vector stay rejected
	doc = `{"key":"` + keyVal + `","vectors":[{"name":"n","category":"c","input":[],"expect":{"output":null}}],"source":"caller","confirmed":true,"suite_sha256":"` + h64a + `"}`
	if err := decodeStrict(jsonResp(doc), "GET /x", new(VectorsResult)); err == nil {
		t.Error("null expect.output accepted")
	}
}

func TestWireSuiteAndContractEncodeArrays(t *testing.T) {
	s := vector.Suite{{Name: "n", Category: "c", Expect: vector.Expect{Output: []json.RawMessage{json.RawMessage(`1`)}}}}
	b, _ := json.Marshal(wireSuite(s))
	if !strings.Contains(string(b), `"input":[]`) || s[0].Input != nil {
		t.Errorf("suite %s, caller copy mutated: %v", b, s[0].Input != nil)
	}
	b, _ = json.Marshal(wireContract(contract.Contract{Verb: "v", Object: "o"}))
	for _, k := range []string{"inputs", "outputs", "effects", "traits", "failures"} {
		if !strings.Contains(string(b), `"`+k+`":[]`) {
			t.Errorf("contract %s lacks empty %s", b, k)
		}
	}
	if wireSuite(nil) != nil {
		t.Error("nil suite became non-nil")
	}
}

func TestRequestIDOnlyWhenWellFormed(t *testing.T) {
	for id, keep := range map[string]bool{"0123456789abcdef": true, "0123456789ABCDEF": false, "short": false,
		"0123456789abcdef0": false, "abc\ndef012345678": false, "": false} {
		r := errResp(409, env("conflict", "m"))
		r.Header.Set("X-Request-Id", id)
		var e *Error
		errors.As(decodeError(r, "GET /x", nil), &e)
		if (keep && e.RequestID != id) || (!keep && e.RequestID != "") {
			t.Errorf("id %q kept as %q", id, e.RequestID)
		}
		r = jsonResp(`{}`)
		r.Header.Set("X-Request-Id", id)
		var pe *ProtocolError
		errors.As(decodeStrict(r, "GET /x", new(Rendering)), &pe)
		if !keep && pe.RequestID != "" {
			t.Errorf("protocol id %q kept as %q", id, pe.RequestID)
		}
	}
}

func TestRetryAfterCapped(t *testing.T) {
	for in, want := range map[string]time.Duration{"7": 7 * time.Second, "3600": time.Hour, "3601": time.Hour,
		"99999999999999999999": 0, "9223372036854775807": time.Hour} {
		r := errResp(429, env("busy", "m"))
		r.Header.Set("Retry-After", in)
		var e *Error
		errors.As(decodeError(r, "GET /x", nil), &e)
		if e.RetryAfter != want {
			t.Errorf("Retry-After %s gave %v, want %v", in, e.RetryAfter, want)
		}
	}
}

func TestErrorStringEmptyMessage(t *testing.T) {
	e := &Error{Op: "GET /x", StatusCode: 500, Code: "internal", RequestID: "abc"}
	if got, want := e.Error(), "burrow: GET /x: 500 internal (request abc)"; got != want {
		t.Errorf("got %q want %q", got, want)
	}
	e.RequestID = ""
	if got, want := e.Error(), "burrow: GET /x: 500 internal"; got != want {
		t.Errorf("got %q want %q", got, want)
	}
}

func TestWalkRejectsUnknownFieldWithoutTypedDecode(t *testing.T) {
	var doc any
	if err := json.Unmarshal([]byte(strings.Replace(renderingJSON, `"lang":"go"`, `"lang":"go","extra":1`, 1)), &doc); err != nil {
		t.Fatal(err)
	}
	if reason := walk("$", doc, reflect.TypeOf(Rendering{})); !strings.Contains(reason, "unknown field") {
		t.Errorf("walk reason %q", reason)
	}
}
