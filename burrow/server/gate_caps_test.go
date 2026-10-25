package server

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/TeamGopher/burrow/contract"
	"github.com/TeamGopher/burrow/gate"
	"github.com/TeamGopher/burrow/sandbox"
)

// capsContract has a string, a float64 list and a string map input and no failures, so one happy vector is a suite.
const capsContract = `{"verb":"Sum","object":"Caps.Probe","inputs":[{"name":"s","type":"string"},` +
	`{"name":"f","type":"list<float64>"},{"name":"m","type":"map<string,string>"}],"outputs":["int64"],` +
	`"effects":[],"traits":[],"failures":[]}`

// realGateHandler is the real handler over a real service on a throwaway catalog with no functions and no embedder:
// every gate lookup runs the engine, misses with no_candidate and stores the request in lookup_trails.
func realGateHandler(t *testing.T) (http.Handler, *pgxpool.Pool) {
	t.Helper()
	st, pool := newTestStorePool(t)
	svc := New(st, nil, nil, sandbox.Runner{})
	return NewHandler(svc, testToken, log.New(&syncBuf{}, "", 0)), pool
}

// capsVector is one vector of capsContract with the given raw inputs.
func capsVector(s, f, m string) string {
	return `{"input":[` + s + `,` + f + `,` + m + `],"expect":{"output":[1]}}`
}

// floats is a json list of n copies of the number literal lit.
func floats(lit string, n int) string {
	return "[" + strings.TrimSuffix(strings.Repeat(lit+",", n), ",") + "]"
}

// Requests that pass validation but that the database would refuse when it stores the trail are 400s at validation,
// never a 500 after the engine ran: jsonb expands 1e300 to 301 digits, refuses an unpaired surrogate escape, and the
// trail caps the intent path and the stored contract. No trail row is written for any of them.
func TestLookupGateStorageRefusalsAre400(t *testing.T) {
	h, pool := realGateHandler(t)
	manySegments := strings.Replace(capsContract, `"object":"Caps.Probe"`,
		`"object":"`+strings.TrimSuffix(strings.Repeat("Ab.", 300), ".")+`"`, 1)
	bigContract := strings.Replace(capsContract, `"traits":[]`, `"traits":["`+strings.Repeat("t", 40<<10)+`"]`, 1)
	ok := capsVector(`"x"`, `[1.5]`, `{}`)
	cases := []struct{ name, body, want string }{
		{"number expansion", `{"contract":` + capsContract + `,"vectors":[` + capsVector(`"x"`, floats("1e300", 2600), `{}`) + `]}`, "stored"},
		{"unpaired high surrogate", `{"contract":` + capsContract + `,"vectors":[` + capsVector(`"\ud800"`, `[]`, `{}`) + `]}`, "surrogate"},
		{"unpaired low surrogate", `{"contract":` + capsContract + `,"vectors":[` + capsVector(`"a\udc00b"`, `[]`, `{}`) + `]}`, "surrogate"},
		{"high surrogate then letter", `{"contract":` + capsContract + `,"vectors":[` + capsVector(`"\ud800A"`, `[]`, `{}`) + `]}`, "surrogate"},
		{"surrogate in map key", `{"contract":` + capsContract + `,"vectors":[` + capsVector(`"x"`, `[]`, `{"\udbff":"v"}`) + `]}`, "surrogate"},
		{"surrogate in name", `{"contract":` + capsContract + `,"vectors":[{"name":"\ud800","input":["x",[],{}],"expect":{"output":[1]}}]}`, "surrogate"},
		{"number beyond numeric", `{"contract":` + capsContract + `,"vectors":[` + capsVector(`"x"`, `[1e-16384]`, `{}`) + `]}`, "number"},
		{"invalid utf-8", `{"contract":` + capsContract + `,"vectors":[` + capsVector("\"\xff\"", `[]`, `{}`) + `]}`, "UTF-8"},
		{"intent path over 512", `{"contract":` + manySegments + `,"vectors":[` + ok + `]}`, "intent path"},
		{"contract over 16 KiB", `{"contract":` + bigContract + `,"vectors":[` + ok + `]}`, "contract"},
		{"pin path over 512", `{"contract":` + capsContract + `,"vectors":[` + ok + `],"burrow":"a/` + strings.Repeat("b", 511) +
			`@` + strings.Repeat("0", 64) + `","pin":"bv1-` + strings.Repeat("0", 64) + `"}`, "pin id path"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			msg := wantError(t, do(h, "POST", "/v1/lookup", tc.body, nil), 400, "invalid_request")
			if !strings.Contains(msg, tc.want) {
				t.Errorf("msg %q, want it to contain %q", msg, tc.want)
			}
		})
	}
	if n := count(t, pool, "lookup_trails"); n != 0 {
		t.Fatalf("%d trail rows", n)
	}
	// the plain request is stored, so the refusals above are not the catalog failing
	if rec := do(h, "POST", "/v1/lookup", `{"contract":`+capsContract+`,"vectors":[`+ok+`]}`, nil); rec.Code != 200 {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	if n := count(t, pool, "lookup_trails"); n != 1 {
		t.Fatalf("%d trail rows, want 1", n)
	}
}

// postLookup posts a gate lookup of the contract c with the raw vectors.
func postLookup(t *testing.T, h http.Handler, c contract.Contract, vectors string) *httptest.ResponseRecorder {
	t.Helper()
	cb, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	return do(h, "POST", "/v1/lookup", `{"contract":`+string(cb)+`,"vectors":`+vectors+`}`, nil)
}

func loadCaps(t *testing.T) contract.Contract {
	t.Helper()
	c, err := contract.Load(strings.NewReader(capsContract))
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// lastStored returns the stored sizes of the newest trail row: intent_path characters and the jsonb text of the
// request contract and vectors.
func lastStored(t *testing.T, pool *pgxpool.Pool) (path, contractBytes, vectorBytes int) {
	t.Helper()
	err := pool.QueryRow(context.Background(), `select length(intent_path), octet_length(request_contract::text),
		octet_length(request_vectors::text) from lookup_trails order by id desc limit 1`).Scan(&path, &contractBytes, &vectorBytes)
	if err != nil {
		t.Fatal(err)
	}
	return
}

// A request exactly at each new limit is stored (the database measures exactly the limit); one byte over is a 400.
func TestLookupGateStorageLimitsExact(t *testing.T) {
	h, pool := realGateHandler(t)
	ok := `[` + capsVector(`"x"`, `[1.5]`, `{}`) + `]`

	t.Run("intent path", func(t *testing.T) {
		c := loadCaps(t)
		c.Object = "P.Probe"
		k, _ := c.Key()
		c.Object = "P" + strings.Repeat("a", gate.MaxIntentPathBytes-len(k.Path)) + ".Probe"
		if k, _ := c.Key(); len(k.Path) != gate.MaxIntentPathBytes {
			t.Fatalf("path %d", len(k.Path))
		}
		if rec := postLookup(t, h, c, ok); rec.Code != 200 {
			t.Fatalf("%d %s", rec.Code, rec.Body)
		}
		if p, _, _ := lastStored(t, pool); p != gate.MaxIntentPathBytes {
			t.Fatalf("stored path %d", p)
		}
		c.Object = "Pa" + c.Object[1:]
		wantError(t, postLookup(t, h, c, ok), 400, "invalid_request")
	})

	t.Run("contract", func(t *testing.T) {
		c := loadCaps(t)
		c.Traits = []string{"t"}
		b, _ := json.Marshal(c)
		n, err := gate.StoredSize(b)
		if err != nil {
			t.Fatal(err)
		}
		c.Traits[0] += strings.Repeat("t", gate.MaxContractBytes-n)
		if rec := postLookup(t, h, c, ok); rec.Code != 200 {
			t.Fatalf("%d %s", rec.Code, rec.Body)
		}
		if _, cb, _ := lastStored(t, pool); cb != gate.MaxContractBytes {
			t.Fatalf("stored contract %d bytes", cb)
		}
		c.Traits[0] += "t"
		msg := wantError(t, postLookup(t, h, c, ok), 400, "invalid_request")
		if !strings.HasPrefix(msg, "contract is 16385 bytes") {
			t.Fatalf("msg %q", msg)
		}
	})

	t.Run("vectors", func(t *testing.T) {
		c := loadCaps(t)
		size := func(pad, k int) (string, int) {
			raw := `[` + capsVector(`"`+strings.Repeat("x", pad)+`"`, floats("1e300", k), `{}`) + `]`
			s, err := gate.PrepareVectors(c, json.RawMessage(raw))
			if err != nil {
				return raw, -1
			}
			b, _ := json.Marshal(s)
			n, err := gate.StoredSize(b)
			if err != nil {
				t.Fatal(err)
			}
			return raw, n
		}
		k := 1
		for _, n := size(1, k+1); n >= 0 && n <= gate.MaxStoredVectorsBytes; _, n = size(1, k+1) {
			k++
		}
		_, n := size(1, k)
		raw, got := size(1+gate.MaxStoredVectorsBytes-n, k)
		if got != gate.MaxStoredVectorsBytes || len(raw) > gate.MaxVectorBytes {
			t.Fatalf("built %d stored bytes from %d raw bytes", got, len(raw))
		}
		if rec := postLookup(t, h, c, raw); rec.Code != 200 {
			t.Fatalf("%d %s", rec.Code, rec.Body)
		}
		if _, _, vb := lastStored(t, pool); vb != gate.MaxStoredVectorsBytes {
			t.Fatalf("stored vectors %d bytes", vb)
		}
		raw, _ = size(2+gate.MaxStoredVectorsBytes-n, k)
		msg := wantError(t, postLookup(t, h, c, raw), 400, "invalid_request")
		if !strings.HasPrefix(msg, "vectors are 524289 bytes as stored json") {
			t.Fatalf("msg %q", msg)
		}
	})
}

// Every request PrepareVectors accepts is stored by PutTrail as a miss, and StoredSize is the size the database
// measures. The samples mix the escapes, numbers and keys jsonb treats specially; some are refused by design.
func TestPrepareVectorsAcceptedAlwaysStores(t *testing.T) {
	st, pool := newTestStorePool(t)
	strs := []string{`\ud800`, `\udc00`, `😀`, `\ud83d`, `\u0000`, `\u001f`, `\u007f`, `\n`, `\t`, `\b`, `\f`,
		`\r`, `\"`, `\\`, `\/`, `é`, "é", "\xff", "\xc3", `<>&`, ` `, " ", "\U0001F600", `￿`,
		`￾`, `A`, `a`, ` `, `\\u0000`, `\\ud800`}
	nums := []string{`0`, `-0`, `-0.0`, `0e5`, `0.000e-3`, `1e308`, `1.7976931348623157e308`, `4.9e-324`, `1e-324`,
		`1e400`, `1e-1001`, `5e-500`, `1e-16384`, `1E+2`, `-7.25E-10`, `100e-2`, `1.50e2`, `0.10`, `-1.0e-1`,
		`123456789012345678901234567890`, `1e1000`, `2.5E-0`, `1e0000000000001`, `9.999e99`}
	traits := []string{"plain", "café", "\U0001F600", "tab\there", `x"y`, `back\slash`, " "}
	rnd := rand.New(rand.NewPCG(4, 7))
	pick := func(xs []string) string { return xs[rnd.IntN(len(xs))] }
	str := func() string {
		var b strings.Builder
		for range rnd.IntN(4) {
			b.WriteString(pick(strs))
		}
		return `"` + b.String() + `"`
	}
	accepted, refused := 0, 0
	for i := range 1000 {
		c := loadCaps(t)
		if i%3 == 0 {
			c.Traits = []string{pick(traits) + pick(traits)}
		}
		var vecs []string
		for range 1 + rnd.IntN(3) {
			fs := make([]string, rnd.IntN(5))
			for j := range fs {
				fs[j] = pick(nums)
			}
			m := map[string]bool{}
			var kv []string
			for range rnd.IntN(3) {
				k := str()
				if !m[k] {
					m[k] = true
					kv = append(kv, k+`:`+str())
				}
			}
			name := ""
			if rnd.IntN(4) == 0 {
				name = `"name":` + str() + `,`
			}
			vecs = append(vecs, `{`+name+`"input":[`+str()+`,[`+strings.Join(fs, ",")+`],{`+strings.Join(kv, ",")+`}],"expect":{"output":[1]}}`)
		}
		raw := "[" + strings.Join(vecs, ",") + "]"
		suite, err := gate.PrepareVectors(c, json.RawMessage(raw))
		if err != nil {
			if !errors.Is(err, gate.ErrInvalid) {
				t.Fatalf("sample %d: %v", i, err)
			}
			refused++
			continue
		}
		accepted++
		in := GateInput{Contract: c, Vectors: suite}
		out := missResult(t, c, "no_candidate", "0123456789abcdef").Outcome
		rec, err := trailRecord(in, out, 0)
		if err != nil {
			t.Fatalf("sample %d: trail record: %v", i, err)
		}
		id, err := st.PutTrail(context.Background(), rec)
		if err != nil {
			t.Fatalf("sample %d: PutTrail refused an accepted request: %v\n%s", i, err, raw)
		}
		var cb, vb int
		if err := pool.QueryRow(context.Background(), `select octet_length(request_contract::text),
			octet_length(request_vectors::text) from lookup_trails where id = $1`, id).Scan(&cb, &vb); err != nil {
			t.Fatal(err)
		}
		wantC, _ := gate.StoredSize(rec.RequestContract)
		wantV, _ := gate.StoredSize(rec.RequestVectors)
		if cb != wantC || vb != wantV {
			t.Fatalf("sample %d: stored %d/%d bytes, StoredSize %d/%d\n%s", i, cb, vb, wantC, wantV, raw)
		}
	}
	if accepted < 50 || refused < 50 {
		t.Fatalf("accepted %d refused %d: the samples do not cover both", accepted, refused)
	}
	t.Logf("accepted %d refused %d", accepted, refused)
}
