package conformance

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/TeamGopher/burrow/client"
	"github.com/TeamGopher/burrow/contract"
	"github.com/TeamGopher/burrow/vector"
)

// config is the whole environment of one run. Nothing in it is printed except the mode names.
type config struct {
	url       string
	tokenFile string
	mutate    bool
	qwen      bool
	qwenNote  string // set when QWEN=1 was ignored

	// stateFile is the marker a qwen run leaves when its generate job ended failed; qwenRetry (QWEN_RETRY=1) lets a
	// run start another job while it exists. A failed job costs up to 4 model calls and every repeat POST starts a
	// new one, so the marker is the only thing between a retry loop and the shared model.
	stateFile string
	qwenRetry bool

	// Test hooks; the live run leaves them zero.
	opts     []client.Option
	pollWait time.Duration // Wait interval, default 10 s
	pollCap  time.Duration // Wait cap, default 60 minutes
	// gateRunSkip is set when the in-process server cannot run a body (no local Go toolchain): the gate checks that
	// need a run skip with it.
	gateRunSkip string
}

// loadConfig reads the four variables through getenv. QWEN counts only together with MUTATE.
func loadConfig(getenv func(string) string) config {
	c := config{
		url: getenv("BURROW_URL"), tokenFile: getenv("BURROW_TOKEN_FILE"),
		mutate:    getenv("BURROW_CONFORMANCE_MUTATE") == "1",
		qwenRetry: getenv("BURROW_CONFORMANCE_QWEN_RETRY") == "1",
		stateFile: getenv("BURROW_CONFORMANCE_STATE"),
	}
	if c.stateFile == "" {
		c.stateFile = filepath.Join(os.TempDir(), "burrow-conformance-qwen.state")
	}
	if getenv("BURROW_CONFORMANCE_QWEN") == "1" {
		if c.mutate {
			c.qwen = true
		} else {
			c.qwenNote = "BURROW_CONFORMANCE_QWEN=1 ignored: it needs BURROW_CONFORMANCE_MUTATE=1"
		}
	}
	return c
}

// skipReason is "" when the read-only checks can run.
func (c config) skipReason() string {
	switch {
	case c.url == "":
		return "BURROW_URL not set"
	case c.tokenFile == "":
		return "BURROW_TOKEN_FILE not set"
	}
	return ""
}

func (c config) mode() string {
	switch {
	case c.qwen:
		return "qwen (read-only checks, mutation checks, generate check)"
	case c.mutate:
		return "mutate (read-only checks, mutation checks)"
	}
	return "read-only"
}

var envCfg config

func TestMain(m *testing.M) {
	envCfg = loadConfig(os.Getenv)
	if envCfg.skipReason() == "" {
		fmt.Println("conformance mode:", envCfg.mode())
		if envCfg.qwenNote != "" {
			fmt.Println(envCfg.qwenNote)
		}
	}
	os.Exit(m.Run())
}

func TestConfigModes(t *testing.T) {
	env := func(kv ...string) func(string) string {
		m := map[string]string{}
		for i := 0; i+1 < len(kv); i += 2 {
			m[kv[i]] = kv[i+1]
		}
		return func(k string) string { return m[k] }
	}
	t.Run("nothing set", func(t *testing.T) {
		c := loadConfig(env())
		if c.mutate || c.qwen || c.skipReason() != "BURROW_URL not set" {
			t.Fatalf("%+v %q", c, c.skipReason())
		}
	})
	t.Run("url without token file", func(t *testing.T) {
		if r := loadConfig(env("BURROW_URL", "http://127.0.0.1:1")).skipReason(); r != "BURROW_TOKEN_FILE not set" {
			t.Fatal(r)
		}
	})
	t.Run("read only", func(t *testing.T) {
		c := loadConfig(env("BURROW_URL", "http://127.0.0.1:1", "BURROW_TOKEN_FILE", "/x"))
		if c.skipReason() != "" || c.mutate || c.qwen || c.mode() != "read-only" {
			t.Fatalf("%+v", c)
		}
	})
	t.Run("qwen without mutate is off", func(t *testing.T) {
		c := loadConfig(env("BURROW_URL", "u", "BURROW_TOKEN_FILE", "f", "BURROW_CONFORMANCE_QWEN", "1"))
		if c.qwen || c.mutate || c.qwenNote == "" {
			t.Fatalf("%+v", c)
		}
	})
	t.Run("mutate", func(t *testing.T) {
		c := loadConfig(env("BURROW_URL", "u", "BURROW_TOKEN_FILE", "f", "BURROW_CONFORMANCE_MUTATE", "1"))
		if !c.mutate || c.qwen || c.qwenNote != "" {
			t.Fatalf("%+v", c)
		}
	})
	t.Run("mutate and qwen", func(t *testing.T) {
		c := loadConfig(env("BURROW_URL", "u", "BURROW_TOKEN_FILE", "f", "BURROW_CONFORMANCE_MUTATE", "1", "BURROW_CONFORMANCE_QWEN", "1"))
		if !c.mutate || !c.qwen {
			t.Fatalf("%+v", c)
		}
	})
	t.Run("only the value 1 turns a mode on", func(t *testing.T) {
		c := loadConfig(env("BURROW_URL", "u", "BURROW_TOKEN_FILE", "f", "BURROW_CONFORMANCE_MUTATE", "true", "BURROW_CONFORMANCE_QWEN", "yes"))
		if c.mutate || c.qwen {
			t.Fatalf("%+v", c)
		}
	})
}

// live returns the environment config, or skips the test.
func live(t *testing.T) config {
	t.Helper()
	if r := envCfg.skipReason(); r != "" {
		t.Skip(r)
	}
	return envCfg
}

func liveMutate(t *testing.T) config {
	t.Helper()
	c := live(t)
	if !c.mutate {
		t.Skip("BURROW_CONFORMANCE_MUTATE not 1")
	}
	return c
}

func liveQwen(t *testing.T) config {
	t.Helper()
	c := liveMutate(t)
	if !c.qwen {
		t.Skip("BURROW_CONFORMANCE_QWEN not 1")
	}
	return c
}

func (c config) client(t *testing.T) *client.Client {
	t.Helper()
	cl, err := client.NewFromTokenFile(c.url, c.tokenFile, c.opts...)
	if err != nil {
		t.Fatalf("client: %v", err)
	}
	return cl
}

func (c config) token(t *testing.T) string {
	t.Helper()
	tok, err := client.ReadTokenFile(c.tokenFile)
	if err != nil {
		t.Fatalf("token file: %v", err)
	}
	return tok
}

// callTimeout bounds one ordinary call (the client has its own per-attempt timeouts below it). Tests shrink it.
var callTimeout = 5 * time.Minute

// waitMargin is added to the Wait cap for the context of Wait, so the cap (ErrWaitCapped) ends the wait, not the
// context.
const waitMargin = 5 * time.Minute

func ctx(t *testing.T) context.Context {
	t.Helper()
	cx, cancel := context.WithTimeout(context.Background(), callTimeout)
	t.Cleanup(cancel)
	return cx
}

// waitCtx is the context of a Wait: its own deadline, the cap plus a margin. It must not be ctx(t): that one ends
// after callTimeout, far before a 60 minute cap.
func waitCtx(t *testing.T, limit time.Duration) context.Context {
	t.Helper()
	cx, cancel := context.WithTimeout(context.Background(), limit+waitMargin)
	t.Cleanup(cancel)
	return cx
}

// rawClient follows no redirect and uses no proxy.
var rawClient = &http.Client{
	Timeout:       2 * time.Minute,
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	Transport:     &http.Transport{Proxy: nil},
}

type rawResp struct {
	status int
	header http.Header
	body   []byte
}

// raw sends one request outside the client, which refuses hostile input. path is already encoded. A nil token sends
// no Authorization header.
func (c config) raw(t *testing.T, method, path, contentType string, body []byte, token *string) rawResp {
	t.Helper()
	u, err := url.Parse(strings.TrimRight(c.url, "/") + path)
	if err != nil {
		t.Fatalf("raw url: %v", err)
	}
	req, err := http.NewRequestWithContext(ctx(t), method, u.String(), bytes.NewReader(body))
	if err != nil {
		t.Fatalf("raw request: %v", err)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if token != nil {
		req.Header.Set("Authorization", "Bearer "+*token)
	}
	resp, err := rawClient.Do(req)
	if err != nil {
		t.Fatalf("raw %s %s: transport error", method, path)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	return rawResp{resp.StatusCode, resp.Header, b}
}

func (r rawResp) errorCode() string {
	var env struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	_ = json.Unmarshal(r.body, &env)
	return env.Error.Code
}

func randomHex(t *testing.T, n int) string {
	t.Helper()
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(b)
}

var (
	hex12 = regexp.MustCompile(`^[0-9a-f]{12}$`)
	hex16 = regexp.MustCompile(`^[0-9a-f]{16}$`)
	hex64 = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

func inputNames(c *contract.Contract) []string {
	var out []string
	for _, p := range c.Inputs {
		out = append(out, p.Name)
	}
	return out
}

func lookupExactHMAC(t *testing.T, cl *client.Client, ct contract.Contract) *client.LookupResult {
	t.Helper()
	res, err := cl.Lookup(ctx(t), ct, "")
	if err != nil {
		t.Fatalf("lookup: %v", err)
	}
	return res
}

// ---- read-only checks ----

func checkHealth(t *testing.T, cfg config) {
	if err := cfg.client(t).Health(ctx(t)); err != nil {
		t.Fatalf("health: %v", err)
	}
}

func checkUnauthorized(t *testing.T, cfg config) {
	bad, err := client.New(cfg.url, randomHex(t, 32), cfg.opts...)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := bad.Lookup(ctx(t), hmacContract(), ""); !errors.Is(err, client.ErrUnauthorized) {
		t.Fatalf("lookup with a wrong token: %v", err)
	}
	r := cfg.raw(t, http.MethodGet, "/v1/builds/"+zeroID, "", nil, nil)
	if r.status != 401 || r.header.Get("WWW-Authenticate") != "Bearer" || r.errorCode() != "unauthorized" {
		t.Fatalf("no token: status %d www-authenticate %q code %q", r.status, r.header.Get("WWW-Authenticate"), r.errorCode())
	}
}

func checkLookupExactHMAC(t *testing.T, cfg config) {
	res := lookupExactHMAC(t, cfg.client(t), hmacContract())
	if res.Outcome != "exact" || res.Key == nil || *res.Key != hmacKey {
		t.Fatalf("outcome %q key %v", res.Outcome, res.Key)
	}
	if res.Rendering == nil || res.Rendering.Lang != "go" {
		t.Fatalf("rendering %+v", res.Rendering)
	}
	if !res.Eligible || res.AwaitingConfirmation {
		t.Fatalf("eligible %v awaiting_confirmation %v", res.Eligible, res.AwaitingConfirmation)
	}
	if o := res.Origin(); o != client.OriginReused {
		t.Fatalf("origin %q", o)
	}
}

func checkLookupStoredOrder(t *testing.T, cfg config) {
	res := lookupExactHMAC(t, cfg.client(t), hmacPermuted())
	if res.Outcome != "exact" || res.Key == nil || *res.Key != hmacKey {
		t.Fatalf("outcome %q key %v", res.Outcome, res.Key)
	}
	if res.Contract == nil {
		t.Fatal("contract is nil")
	}
	if got := strings.Join(inputNames(res.Contract), ","); got != "key,message,signature" {
		t.Fatalf("stored input order %q", got)
	}
}

func checkLookupMiss(t *testing.T, cfg config) {
	res := lookupExactHMAC(t, cfg.client(t), missContract())
	if res.Outcome != "none" {
		t.Fatalf("outcome %q", res.Outcome)
	}
	if res.Key != nil || res.Contract != nil || res.Rendering != nil {
		t.Fatalf("a miss carries key %v contract %v rendering %v", res.Key, res.Contract, res.Rendering)
	}
	if res.Considered == nil {
		t.Fatal("considered is nil")
	}
	if o := res.Origin(); o != client.OriginLookupMissed {
		t.Fatalf("origin %q", o)
	}
}

func checkGetFunctionHMAC(t *testing.T, cfg config) {
	cl := cfg.client(t)
	look := lookupExactHMAC(t, cl, hmacContract())
	got, err := cl.GetFunction(ctx(t), hmacKey, "go")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if look.Rendering == nil || got.Rendering == nil {
		t.Fatal("rendering is nil")
	}
	if got.Rendering.BehaviorHash != look.Rendering.BehaviorHash || got.Rendering.ContentHash != look.Rendering.ContentHash {
		t.Fatal("get and lookup disagree on the rendering hashes")
	}
	if _, err := cl.GetFunction(ctx(t), missingKey, "go"); !errors.Is(err, client.ErrNotFound) {
		t.Fatalf("unknown key: %v", err)
	}
}

func checkVectorsHMAC(t *testing.T, cfg config) {
	cl := cfg.client(t)
	v, err := cl.Vectors(ctx(t), hmacKey)
	if err != nil {
		t.Fatalf("vectors: %v", err)
	}
	if v.Source != "caller" || !v.Confirmed || !hex64.MatchString(v.SuiteSHA256) || len(v.Vectors) == 0 {
		t.Fatalf("source %q confirmed %v digest ok %v vectors %d", v.Source, v.Confirmed, hex64.MatchString(v.SuiteSHA256), len(v.Vectors))
	}
	if _, err := cl.ConfirmVectors(ctx(t), hmacKey, v.SuiteSHA256); err != nil {
		t.Fatalf("confirm with the right digest: %v", err)
	}
	other := strings.Repeat("0", 64)
	if v.SuiteSHA256 == other {
		other = strings.Repeat("1", 64)
	}
	if _, err := cl.ConfirmVectors(ctx(t), hmacKey, other); !errors.Is(err, client.ErrConflict) {
		t.Fatalf("confirm with another digest: %v", err)
	}
	if _, err := cl.ConfirmVectors(ctx(t), hmacKey, "zz"); !errors.Is(err, client.ErrInvalidRequest) {
		t.Fatalf("confirm with zz: %v", err)
	}
	after, err := cl.Vectors(ctx(t), hmacKey)
	if err != nil {
		t.Fatal(err)
	}
	if after.SuiteSHA256 != v.SuiteSHA256 || after.Source != v.Source || after.Confirmed != v.Confirmed {
		t.Fatal("confirming a caller suite changed it")
	}
}

func checkBuildGoReturnsServed(t *testing.T, cfg config) {
	cl := cfg.client(t)
	b, err := cl.Build(ctx(t), hmacKey, "go")
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	if b.ID != nil || b.Rendering == nil || b.Status != "verified" || b.Lang != "go" {
		t.Fatalf("id %v status %q rendering %v", b.ID, b.Status, b.Rendering)
	}
	look := lookupExactHMAC(t, cl, hmacContract())
	if look.Rendering == nil || look.Rendering.ContentHash != b.Rendering.ContentHash {
		t.Fatal("build did not return the served rendering")
	}
}

func checkBuildStatusErrors(t *testing.T, cfg config) {
	cl := cfg.client(t)
	if _, err := cl.BuildStatus(ctx(t), zeroID); !errors.Is(err, client.ErrNotFound) {
		t.Fatalf("zero id: %v", err)
	}
	if _, err := cl.BuildStatus(ctx(t), "xyz"); !errors.Is(err, client.ErrInvalidRequest) {
		t.Fatalf("xyz: %v", err)
	}
}

// probeState is what a read-only GET shows of a probe: the content hash of its served go rendering, "" when it has
// none. It uses the probe's own key, never a lookup: a lookup of a probe-shaped contract can reach the verifier and
// so the model when the catalog holds a similar function, a GET cannot.
func probeState(t *testing.T, cl *client.Client, ct contract.Contract) string {
	t.Helper()
	k, err := ct.Key()
	if err != nil {
		t.Fatalf("probe key: %v", err)
	}
	res, err := cl.GetFunction(ctx(t), k.String(), "go")
	switch {
	case errors.Is(err, client.ErrNotFound):
		return ""
	case err != nil:
		t.Fatalf("get probe: %v", err)
	}
	if res.Rendering == nil {
		return ""
	}
	return res.Rendering.ContentHash
}

// hostileGenerate sends the Generate requests the server must reject and returns what was wrong with the answers.
func hostileGenerate(t *testing.T, cl *client.Client, vectors vector.Suite) []string {
	t.Helper()
	var problems []string
	// Every Generate here targets the SERVED hmac contract with its stored caller vectors, so that if the
	// server's validation regressed the answer would be 200 served with a null id and nothing would start.
	// The effects case cannot be served that way (effects change the key), so it also carries an input name
	// that is not an identifier: a regression of one rule alone still answers 400.
	withEffects := hmacContract()
	withEffects.Effects = []string{"network"}
	withEffects.Inputs = params("bad name", "bytes", "message", "bytes", "signature", "bytes")
	wrongArity := slices.Clone(vectors)
	wrongArity[0].Input = wrongArity[0].Input[:1]
	cases := []struct {
		name string
		req  client.GenerateRequest
	}{
		{"effects", client.GenerateRequest{Contract: withEffects, Vectors: vectors}},
		{"python", client.GenerateRequest{Contract: hmacContract(), Lang: "python", Vectors: vectors}},
		{"empty suite", client.GenerateRequest{Contract: hmacContract(), Vectors: vector.Suite{}}},
		{"correlation with a space", client.GenerateRequest{Contract: hmacContract(), Vectors: vectors, Correlation: "has space"}},
		{"wrong input count", client.GenerateRequest{Contract: hmacContract(), Vectors: wrongArity}},
	}
	for _, c := range cases {
		res, err := cl.Generate(ctx(t), c.req)
		if res != nil {
			problems = append(problems, fmt.Sprintf("generate %s was accepted: status %q", c.name, res.Status))
		}
		if !errors.Is(err, client.ErrInvalidRequest) {
			problems = append(problems, fmt.Sprintf("generate %s: %v", c.name, err))
		}
	}
	return problems
}

func checkHostileInputs(t *testing.T, cfg config) {
	cl := cfg.client(t)
	beforeStore := probeState(t, cl, storeProbeContract())
	beforeGen := probeState(t, cl, generateProbeContract())
	token := cfg.token(t)
	hv, err := cl.Vectors(ctx(t), hmacKey)
	if err != nil {
		t.Fatalf("hmac vectors: %v", err)
	}

	t.Run("client requests the server rejects", func(t *testing.T) {
		for _, p := range hostileGenerate(t, cl, hv.Vectors) {
			t.Error(p)
		}
		empty := hmacContract()
		empty.Verb = ""
		if _, err := cl.Lookup(ctx(t), empty, ""); !errors.Is(err, client.ErrInvalidRequest) {
			t.Errorf("lookup with an empty verb: %v", err)
		}
		if _, err := cl.Lookup(ctx(t), hmacContract(), "cobol"); !errors.Is(err, client.ErrInvalidRequest) {
			t.Errorf("lookup with lang cobol: %v", err)
		}
	})

	t.Run("raw requests", func(t *testing.T) {
		hmacJSON, _ := json.Marshal(hmacContract())
		unknown := []byte(`{"contract":` + string(hmacJSON) + `,"bogus":1}`)
		valid := []byte(`{"contract":` + string(hmacJSON) + `}`)
		doubleEncoded := "/v1/functions/" + strings.NewReplacer("/", "%252F", "@", "%2540").Replace(hmacKey) + "/go"
		cases := []struct {
			name         string
			method, path string
			ctype        string
			body         []byte
			status       int
			allow        string
		}{
			{"unknown field", "POST", "/v1/lookup", "application/json", unknown, 400, ""},
			{"wrong content type", "POST", "/v1/lookup", "text/plain", valid, 415, ""},
			{"body over 4 MiB", "POST", "/v1/lookup", "application/json", bytes.Repeat([]byte("a"), 4<<20+1), 413, ""},
			{"GET on lookup", "GET", "/v1/lookup", "", nil, 405, "POST"},
			{"double-encoded key", "GET", doubleEncoded, "", nil, 400, ""},
			{"key with a newline", "GET", "/v1/functions/hmac%0Asignature/go", "", nil, 400, ""},
		}
		for _, c := range cases {
			r := cfg.raw(t, c.method, c.path, c.ctype, c.body, &token)
			if r.status != c.status {
				t.Errorf("%s: status %d, want %d", c.name, r.status, c.status)
			}
			if c.allow != "" && r.header.Get("Allow") != c.allow {
				t.Errorf("%s: Allow %q, want %q", c.name, r.header.Get("Allow"), c.allow)
			}
			if r.errorCode() != "invalid_request" {
				t.Errorf("%s: error code %q", c.name, r.errorCode())
			}
		}
	})

	t.Run("probes are not created by this test", func(t *testing.T) {
		if got := probeState(t, cl, storeProbeContract()); got != beforeStore {
			t.Errorf("store probe changed: %q -> %q", beforeStore, got)
		}
		if got := probeState(t, cl, generateProbeContract()); got != beforeGen {
			t.Errorf("generate probe changed: %q -> %q", beforeGen, got)
		}
	})
}

func checkHeaders(t *testing.T, cfg config) {
	token := cfg.token(t)
	for _, c := range []struct {
		name   string
		path   string
		token  *string
		status int
	}{
		{"success", "/healthz", nil, 200},
		{"error", "/v1/builds/xyz", &token, 400},
	} {
		r := cfg.raw(t, http.MethodGet, c.path, "", nil, c.token)
		if r.status != c.status {
			t.Errorf("%s: status %d, want %d", c.name, r.status, c.status)
		}
		if !hex16.MatchString(r.header.Get("X-Request-Id")) {
			t.Errorf("%s: X-Request-Id is not 16 hex characters", c.name)
		}
		if r.header.Get("Cache-Control") != "no-store" {
			t.Errorf("%s: Cache-Control %q", c.name, r.header.Get("Cache-Control"))
		}
		if r.header.Get("X-Content-Type-Options") != "nosniff" {
			t.Errorf("%s: X-Content-Type-Options %q", c.name, r.header.Get("X-Content-Type-Options"))
		}
	}
}

// ---- gate checks (read-only on functions; every gate lookup adds one trail row, a 400 adds none) ----

// idRecorder keeps the X-Request-Id of the last response.
type idRecorder struct {
	rt   http.RoundTripper
	mu   sync.Mutex
	last string
}

func (r *idRecorder) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := r.rt.RoundTrip(req)
	if err == nil {
		r.mu.Lock()
		r.last = resp.Header.Get("X-Request-Id")
		r.mu.Unlock()
	}
	return resp, err
}

func (r *idRecorder) lastID() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.last
}

// recordingClient is cfg.client with a transport that records the response's request id.
func (c config) recordingClient(t *testing.T) (*client.Client, *idRecorder) {
	t.Helper()
	rec := &idRecorder{rt: &http.Transport{Proxy: nil}}
	opts := append(slices.Clone(c.opts), client.WithHTTPClient(&http.Client{Transport: rec}))
	cl, err := client.NewFromTokenFile(c.url, c.tokenFile, opts...)
	if err != nil {
		t.Fatalf("client: %v", err)
	}
	return cl, rec
}

func (c config) needGateRun(t *testing.T) {
	t.Helper()
	if c.gateRunSkip != "" {
		t.Skip("gate run unavailable: " + c.gateRunSkip)
	}
}

var bundleIDRe = regexp.MustCompile(`^hmac/signature/validate@[0-9a-f]{64}$`)
var bundleVersionRe = regexp.MustCompile(`^bv1-[0-9a-f]{64}$`)

// gateVectors are the requester vectors of the hmac gate checks: the first four stored vectors, renamed c0 to c3.
// The hmac contract lists a failure, and a suite for such a contract needs a failure vector, so when none of the
// first four expects one, c3 is the first stored vector that does.
func gateVectors(t *testing.T, cl *client.Client) vector.Suite {
	t.Helper()
	v, err := cl.Vectors(ctx(t), hmacKey)
	if err != nil {
		t.Fatalf("hmac vectors: %v", err)
	}
	if len(v.Vectors) < 4 {
		t.Fatalf("hmac has %d vectors, the gate checks need 4", len(v.Vectors))
	}
	out := slices.Clone(v.Vectors[:4])
	if !slices.ContainsFunc(out, func(x vector.Vector) bool { return x.Expect.Failure != "" }) {
		i := slices.IndexFunc(v.Vectors, func(x vector.Vector) bool { return x.Expect.Failure != "" })
		if i < 0 {
			t.Fatal("hmac has no failure vector")
		}
		out[3] = v.Vectors[i]
	}
	for i := range out {
		out[i].Name = fmt.Sprintf("c%d", i)
	}
	return out
}

func gateLookup(t *testing.T, cl *client.Client, req client.LookupRequest) *client.GateResult {
	t.Helper()
	res, err := cl.LookupWithVectors(ctx(t), req)
	if err != nil {
		t.Fatalf("gate lookup: %v", err)
	}
	return res
}

func resultOf(g *client.GateResult) string {
	r := *g.Result
	if g.Reason != nil {
		r += " " + *g.Reason
	}
	return r
}

// exactCandidate returns the trail entry of the exact (or pinned) hmac candidate.
func exactCandidate(t *testing.T, g *client.GateResult) client.TrailCandidate {
	t.Helper()
	for _, c := range g.Trail.Candidates {
		if c.Key == hmacKey && (c.FoundBy == "exact" || c.FoundBy == "pinned") {
			return c
		}
	}
	t.Fatalf("hmac is not an exact or pinned candidate in the trail")
	return client.TrailCandidate{}
}

func checkGateHMACHit(t *testing.T, cfg config) {
	cfg.needGateRun(t)
	cl, rec := cfg.recordingClient(t)
	res := gateLookup(t, cl, client.LookupRequest{Contract: hmacContract(), Vectors: gateVectors(t, cl)})
	if resultOf(res) != "hit" {
		t.Fatalf("result %q", resultOf(res))
	}
	id := rec.lastID()
	b := res.Bundle
	if !bundleIDRe.MatchString(b.ID) || !strings.HasPrefix(b.ID, hmacKey) || !bundleVersionRe.MatchString(b.Version) {
		t.Fatalf("bundle id or version malformed: %q %q", b.ID, b.Version)
	}
	if res.Trail.ID <= 0 || !hex16.MatchString(id) || res.Trail.RequestID != id {
		t.Fatalf("trail id %d, request id matches X-Request-Id: %v", res.Trail.ID, res.Trail.RequestID == id)
	}
	if res.Outcome != "exact" || res.Key == nil || *res.Key != hmacKey || res.Origin() != client.OriginReused {
		t.Fatalf("outcome %q key %v origin %q", res.Outcome, res.Key, res.Origin())
	}
	if c := exactCandidate(t, res); c.VectorGate.Status != "pass" || c.VectorGate.Passed != 4 || c.VectorGate.Total != 4 {
		t.Fatalf("exact candidate vector gate %+v", c.VectorGate)
	}
	got, err := cl.GetFunction(ctx(t), hmacKey, "go")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if b.Files[0].Role != "root" || b.Files[0].Content != got.Rendering.Body || b.Root.ContentHash != got.Rendering.ContentHash {
		t.Fatal("bundle root file is not the served body")
	}
}

func checkGateHMACWrongVector(t *testing.T, cfg config) {
	cfg.needGateRun(t)
	cl := cfg.client(t)
	vs := gateVectors(t, cl)
	flip := map[string]string{"true": "false", "false": "true"}
	out := vs[1].Expect.Output
	if len(out) != 1 || flip[string(out[0])] == "" {
		t.Fatalf("vector c1 does not expect one bool")
	}
	vs[1].Expect.Output = raws(flip[string(out[0])])
	res := gateLookup(t, cl, client.LookupRequest{Contract: hmacContract(), Vectors: vs})
	if resultOf(res) != "miss all_failed" || res.Bundle != nil {
		t.Fatalf("result %q", resultOf(res))
	}
	c := exactCandidate(t, res)
	if c.VectorGate.Status != "fail" || c.VectorGate.FirstFailed == nil || *c.VectorGate.FirstFailed != 1 {
		t.Fatalf("exact candidate vector gate %+v", c.VectorGate)
	}
}

func checkGatePinned(t *testing.T, cfg config) {
	cfg.needGateRun(t)
	cl := cfg.client(t)
	vs := gateVectors(t, cl)
	hit := gateLookup(t, cl, client.LookupRequest{Contract: hmacContract(), Vectors: vs})
	if resultOf(hit) != "hit" {
		t.Fatalf("result %q", resultOf(hit))
	}
	id, ver := hit.Bundle.ID, hit.Bundle.Version
	res := gateLookup(t, cl, client.LookupRequest{Contract: hmacContract(), Vectors: vs, Burrow: id, Pin: ver})
	if resultOf(res) != "hit" || res.Bundle.Version != ver || res.Trail.Pinned == nil || !res.Trail.Pinned.Resolved ||
		res.Trail.Embedding != "skipped" || len(res.Trail.Candidates) != 1 || res.Trail.Candidates[0].FoundBy != "pinned" {
		t.Fatalf("pinned: result %q trail pinned %+v candidates %d", resultOf(res), res.Trail.Pinned, len(res.Trail.Candidates))
	}
	last := ver[len(ver)-1:]
	other := "0"
	if last == "0" {
		other = "1"
	}
	wrong := ver[:len(ver)-1] + other
	res = gateLookup(t, cl, client.LookupRequest{Contract: hmacContract(), Vectors: vs, Burrow: id, Pin: wrong})
	if resultOf(res) != "miss no_candidate" || res.Trail.Pinned == nil || res.Trail.Pinned.Resolved || len(res.Trail.Candidates) != 0 {
		t.Fatalf("wrong pin: result %q trail pinned %+v", resultOf(res), res.Trail.Pinned)
	}
}

// checkGateNoCandidate looks up the miss contract, whose types match no stored function. The live embedder still
// nominates its nearest functions, so the trail can list candidates; none may reach the vector gate.
func checkGateNoCandidate(t *testing.T, cfg config) {
	cl := cfg.client(t)
	vs := vector.Suite{{Input: raws(`{}`, `{"a":[1.5,null]}`), Expect: vector.Expect{Output: raws(`null`)}}}
	res := gateLookup(t, cl, client.LookupRequest{Contract: missContract(), Vectors: vs})
	if resultOf(res) != "miss no_candidate" || !res.Eligible {
		t.Fatalf("result %q eligible %v", resultOf(res), res.Eligible)
	}
	for _, c := range res.Trail.Candidates {
		if c.FoundBy == "exact" || c.TypeGate == "pass" || c.VectorGate.Status != "skipped" {
			t.Fatalf("a candidate reached the vector gate or was exact: %+v", c)
		}
	}
}

func checkGateNotEligible(t *testing.T, cfg config) {
	cl := cfg.client(t)
	eff := hmacContract()
	eff.Effects = []string{"network"}
	res := gateLookup(t, cl, client.LookupRequest{Contract: eff, Vectors: gateVectors(t, cl)})
	if resultOf(res) != "miss not_eligible" || res.Eligible || res.Origin() != client.OriginNotEligible ||
		len(res.Trail.Candidates) != 0 || res.Trail.Embedding != "skipped" {
		t.Fatalf("result %q eligible %v candidates %d embedding %q", resultOf(res), res.Eligible, len(res.Trail.Candidates), res.Trail.Embedding)
	}
}

func checkGateInvalid(t *testing.T, cfg config) {
	cl := cfg.client(t)
	vs := gateVectors(t, cl)
	// The client refuses these before sending.
	for name, req := range map[string]client.LookupRequest{
		"empty vectors":    {Contract: hmacContract(), Vectors: vector.Suite{}},
		"python":           {Contract: hmacContract(), Vectors: vs, Lang: "python"},
		"burrow alone":     {Contract: hmacContract(), Vectors: vs, Burrow: hmacKey},
		"malformed burrow": {Contract: hmacContract(), Vectors: vs, Burrow: hmacKey, Pin: "bv1-" + strings.Repeat("0", 64)},
	} {
		var ae *client.ArgumentError
		if _, err := cl.LookupWithVectors(ctx(t), req); !errors.As(err, &ae) {
			t.Errorf("client %s: %v", name, err)
		}
	}
	// The server refuses them too.
	token := cfg.token(t)
	hmacJSON, _ := json.Marshal(hmacContract())
	oneJSON, _ := json.Marshal(vs[:1])
	pin := `"burrow":"hmac/signature/validate@` + strings.Repeat("0", 64) + `","pin":"bv1-` + strings.Repeat("0", 64) + `"`
	for name, body := range map[string]string{
		"vectors []":           `{"contract":` + string(hmacJSON) + `,"vectors":[]}`,
		"lang python":          `{"contract":` + string(hmacJSON) + `,"lang":"python","vectors":` + string(oneJSON) + `}`,
		"pin without vectors":  `{"contract":` + string(hmacJSON) + `,` + pin + `}`,
		"burrow without pin":   `{"contract":` + string(hmacJSON) + `,"vectors":` + string(oneJSON) + `,"burrow":"hmac/signature/validate@` + strings.Repeat("0", 64) + `"}`,
		"vector arity":         `{"contract":` + string(hmacJSON) + `,"vectors":[{"input":["AA=="],"expect":{"output":[true]}}]}`,
		"pin with 12 hex id":   `{"contract":` + string(hmacJSON) + `,"vectors":` + string(oneJSON) + `,"burrow":"` + hmacKey + `","pin":"bv1-` + strings.Repeat("0", 64) + `"}`,
		"pin with bv2 version": `{"contract":` + string(hmacJSON) + `,"vectors":` + string(oneJSON) + `,"burrow":"hmac/signature/validate@` + strings.Repeat("0", 64) + `","pin":"bv2-` + strings.Repeat("0", 64) + `"}`,
	} {
		r := cfg.raw(t, http.MethodPost, "/v1/lookup", "application/json", []byte(body), &token)
		if r.status != 400 || r.errorCode() != "invalid_request" {
			t.Errorf("%s: status %d code %q", name, r.status, r.errorCode())
		}
	}
}

// ---- bundle checks (Phase 4h) ----

// proofRootPath is the proof root of the helper bundles: examples/bundle/screaming, a Convert String.ScreamingSnakeCase
// over the library's string/snakecase/convert function. BURROW_EXAMPLES_DIR (the examples directory of a checkout,
// the convention of the sandbox tests) names it where the test binary runs from another directory, as on the box;
// otherwise it is found relative to this package. The checks that need it skip, with a note, when the server does
// not hold it.
func proofRootPath(getenv func(string) string) string {
	if d := getenv("BURROW_EXAMPLES_DIR"); d != "" {
		return filepath.Join(d, "bundle", "screaming")
	}
	return filepath.Join("..", "..", "examples", "bundle", "screaming")
}

// proofRootRequired reports whether an unreadable proof root must fail the run rather than skip it: the live run
// (a token file is set) with BURROW_CONFORMANCE_REQUIRE_BUNDLE=1, which scripts/run-conformance.sh sets. The local
// fake-server tests have no token file, so they skip as before.
func proofRootRequired(getenv func(string) string) bool {
	return getenv("BURROW_TOKEN_FILE") != "" && getenv("BURROW_CONFORMANCE_REQUIRE_BUNDLE") == "1"
}

var proofRootDir = proofRootPath(os.Getenv)

// proofRoot reads the proof root's contract and vectors, or skips (fails on a required live run) when it cannot.
func proofRoot(t *testing.T) (contract.Contract, vector.Suite) {
	t.Helper()
	cb, err := os.ReadFile(filepath.Join(proofRootDir, "contract.json"))
	if err != nil {
		if proofRootRequired(os.Getenv) {
			t.Fatalf("the proof root cannot be read and BURROW_CONFORMANCE_REQUIRE_BUNDLE=1: %v", err)
		}
		t.Skip("the proof root is not in this checkout: " + err.Error())
	}
	c, err := contract.Load(bytes.NewReader(cb))
	if err != nil {
		t.Fatalf("proof root contract: %v", err)
	}
	vf, err := os.Open(filepath.Join(proofRootDir, "vectors.json"))
	if err != nil {
		t.Fatalf("proof root vectors: %v", err)
	}
	defer vf.Close()
	vs, err := vector.Load(vf)
	if err != nil {
		t.Fatalf("proof root vectors: %v", err)
	}
	return c, vs
}

// proofHit gate-looks-up the proof root and returns the hit, or skips when the server holds no candidate for it.
func proofHit(t *testing.T, cl *client.Client) (contract.Contract, vector.Suite, *client.GateResult) {
	t.Helper()
	c, vs := proofRoot(t)
	res := gateLookup(t, cl, client.LookupRequest{Contract: c, Vectors: vs})
	switch resultOf(res) {
	case "hit":
		return c, vs, res
	case "miss no_candidate":
		t.Skip("the proof root is not stored on this server")
	}
	t.Fatalf("proof root lookup: %s", resultOf(res))
	return c, vs, nil
}

// checkGateBundleHit: the proof root comes back as a bundle with one direct helper. The client has already checked the
// Merkle versions, the helper files and their content hashes while decoding; here the answer is also relocated.
func checkGateBundleHit(t *testing.T, cfg config) {
	cfg.needGateRun(t)
	cl := cfg.client(t)
	_, _, res := proofHit(t, cl)
	b := res.Bundle
	direct := 0
	for _, h := range b.Helpers {
		if h.Direct {
			direct++
		}
	}
	if direct != 1 || len(b.Helpers) < 1 {
		t.Fatalf("%d helpers, %d direct", len(b.Helpers), direct)
	}
	if len(res.Rendering.Helpers) != 1 || res.Rendering.BundleVersion != b.Version {
		t.Fatalf("rendering pins %+v bundle_version %q, bundle %q", res.Rendering.Helpers, res.Rendering.BundleVersion, b.Version)
	}
	var helperFiles int
	for _, f := range b.Files {
		if f.Role == "helper" || f.Role == "helper_glue" {
			helperFiles++
		}
	}
	if helperFiles != 2*len(b.Helpers) {
		t.Fatalf("%d helper files for %d helpers", helperFiles, len(b.Helpers))
	}
	out, err := b.Relocate("example.com/app/leaves/x", "x")
	if err != nil || len(out) != len(b.Files) {
		t.Fatalf("relocate: %d files, %v", len(out), err)
	}
}

// checkGateBundlePinned: the hit's own id and version resolve; the version with one hex digit changed does not.
func checkGateBundlePinned(t *testing.T, cfg config) {
	cfg.needGateRun(t)
	cl := cfg.client(t)
	c, vs, hit := proofHit(t, cl)
	id, ver := hit.Bundle.ID, hit.Bundle.Version
	res := gateLookup(t, cl, client.LookupRequest{Contract: c, Vectors: vs, Burrow: id, Pin: ver})
	if resultOf(res) != "hit" || res.Bundle.Version != ver || res.Trail.Pinned == nil || !res.Trail.Pinned.Resolved {
		t.Fatalf("pinned: result %q", resultOf(res))
	}
	other := "0"
	if ver[len(ver)-1:] == "0" {
		other = "1"
	}
	res = gateLookup(t, cl, client.LookupRequest{Contract: c, Vectors: vs, Burrow: id, Pin: ver[:len(ver)-1] + other})
	if resultOf(res) != "miss no_candidate" || res.Trail.Pinned == nil || res.Trail.Pinned.Resolved {
		t.Fatalf("wrong pin: result %q", resultOf(res))
	}
}

// proofKey is the proof root's key, or skips when the server does not hold it.
func proofKey(t *testing.T, cl *client.Client) string {
	t.Helper()
	c, _ := proofRoot(t)
	k, err := c.Key()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cl.GetFunction(ctx(t), k.String(), "go"); errors.Is(err, client.ErrNotFound) {
		t.Skip("the proof root is not stored on this server")
	} else if err != nil {
		t.Fatalf("get proof root: %v", err)
	}
	return k.String()
}

// checkGetBundleRootHasPins: a bundle root's rendering lists its direct pins and its bundle version, never the code,
// and they are the gate hit's: the rendering's bundle_version is the hit's bundle.version and its one pin is the
// direct helper's id and version.
func checkGetBundleRootHasPins(t *testing.T, cfg config) {
	cfg.needGateRun(t)
	cl := cfg.client(t)
	_, _, hit := proofHit(t, cl)
	key := proofKey(t, cl)
	got, err := cl.GetFunction(ctx(t), key, "go")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	r := got.Rendering
	var direct []client.BundleHelper
	for _, h := range hit.Bundle.Helpers {
		if h.Direct {
			direct = append(direct, h)
		}
	}
	if len(direct) != 1 || len(r.Helpers) != 1 {
		t.Fatalf("%d direct helpers in the hit, %d pins in the rendering", len(direct), len(r.Helpers))
	}
	if r.BundleVersion != hit.Bundle.Version || r.Helpers[0].Burrow != direct[0].ID || r.Helpers[0].Pin != direct[0].Version {
		t.Fatalf("rendering pins %+v bundle_version %q differ from the hit's (bundle %q, direct helper %q at %q)",
			r.Helpers, r.BundleVersion, hit.Bundle.Version, direct[0].ID, direct[0].Version)
	}
	if r.Body != hit.Bundle.Files[0].Content {
		t.Fatal("the rendering is not the root file of the hit")
	}
	// the self-contained hmac function has no pins
	hm := lookupExactHMAC(t, cl, hmacContract())
	if hm.Rendering == nil || hm.Rendering.Helpers != nil || hm.Rendering.BundleVersion != "" {
		t.Fatalf("hmac rendering %+v", hm.Rendering)
	}
}

// checkBuildBundleRoot409: a bundle root is not translated.
func checkBuildBundleRoot409(t *testing.T, cfg config) {
	cl := cfg.client(t)
	key := proofKey(t, cl)
	_, err := cl.Build(ctx(t), key, "python")
	var e *client.Error
	if !errors.Is(err, client.ErrConflict) || !errors.As(err, &e) || e.StatusCode != 409 || !strings.Contains(e.Message, "bundles cannot be translated") {
		t.Fatalf("build of a bundle root: %v", err)
	}
}

// helperProbeContract is a function nothing ever stores: the helper stores below must be refused before any write.
func helperProbeContract() contract.Contract {
	return contract.Contract{
		Verb: "Count", Object: "BurrowConformance.HelperProbe",
		Inputs:  params("text", "string"),
		Outputs: []string{"int64"}, Effects: []string{}, Traits: []string{probeTrait}, Failures: []string{},
	}
}

// checkStoreHelpersRejectedNoWrite: a store with an undeclared helper import, and one with a malformed pin, are 400,
// and the key is still unknown afterwards: the helper checks run before any write.
func checkStoreHelpersRejectedNoWrite(t *testing.T, cfg config) {
	cl := cfg.client(t)
	ct := helperProbeContract()
	suite := vector.Suite{vec("one", "happy", `"x"`, `1`)}
	k, err := ct.Key()
	if err != nil {
		t.Fatal(err)
	}
	body := "package main\n\nimport h \"burrowfn/h/" + strings.Repeat("a", 64) + "\"\n\nfunc Run(in In) (Out, error) {\n\t_ = h.Run\n\treturn Out{R0: 1}, nil\n}\n"
	if _, err := cl.Store(ctx(t), client.StoreRequest{Contract: ct, Vectors: suite, Body: body}); !errors.Is(err, client.ErrInvalidRequest) {
		t.Fatalf("store with an undeclared helper import: %v", err)
	}
	// the client refuses a malformed pin before sending, so the malformed pin goes raw
	token := cfg.token(t)
	cj, _ := json.Marshal(ct)
	sj, _ := json.Marshal(suite)
	bj, _ := json.Marshal(body)
	raw := `{"contract":` + string(cj) + `,"vectors":` + string(sj) + `,"body":` + string(bj) +
		`,"helpers":[{"burrow":"string/x/convert@` + strings.Repeat("a", 64) + `","pin":"bv2-` + strings.Repeat("0", 64) + `"}]}`
	if r := cfg.raw(t, http.MethodPost, "/v1/store", "application/json", []byte(raw), &token); r.status != 400 || r.errorCode() != "invalid_request" {
		t.Fatalf("store with a malformed pin: status %d code %q", r.status, r.errorCode())
	}
	if _, err := cl.GetFunction(ctx(t), k.String(), "go"); !errors.Is(err, client.ErrNotFound) {
		t.Fatalf("the refused store left something behind: %v", err)
	}
}

func checkLegacyMarked(t *testing.T, cfg config) {
	cl := cfg.client(t)
	res := lookupExactHMAC(t, cl, hmacContract())
	if res.Gate != "legacy" || res.Outcome != "exact" {
		t.Fatalf("gate %q outcome %q", res.Gate, res.Outcome)
	}
	miss := lookupExactHMAC(t, cl, missContract())
	if miss.Gate != "legacy" || miss.Outcome != "none" || len(miss.Considered) != 0 {
		t.Fatalf("miss: gate %q outcome %q considered %d", miss.Gate, miss.Outcome, len(miss.Considered))
	}
}

// ---- live entry points ----

func TestHealth(t *testing.T)               { checkHealth(t, live(t)) }
func TestUnauthorized(t *testing.T)         { checkUnauthorized(t, live(t)) }
func TestLookupExactHMAC(t *testing.T)      { checkLookupExactHMAC(t, live(t)) }
func TestLookupStoredOrder(t *testing.T)    { checkLookupStoredOrder(t, live(t)) }
func TestLookupMiss(t *testing.T)           { checkLookupMiss(t, live(t)) }
func TestGetFunctionHMAC(t *testing.T)      { checkGetFunctionHMAC(t, live(t)) }
func TestVectorsHMAC(t *testing.T)          { checkVectorsHMAC(t, live(t)) }
func TestBuildGoReturnsServed(t *testing.T) { checkBuildGoReturnsServed(t, live(t)) }
func TestBuildStatusErrors(t *testing.T)    { checkBuildStatusErrors(t, live(t)) }
func TestHostileInputs(t *testing.T)        { checkHostileInputs(t, live(t)) }
func TestHeaders(t *testing.T)              { checkHeaders(t, live(t)) }
func TestGateHMACHit(t *testing.T)          { checkGateHMACHit(t, live(t)) }
func TestGateHMACWrongVector(t *testing.T)  { checkGateHMACWrongVector(t, live(t)) }
func TestGatePinned(t *testing.T)           { checkGatePinned(t, live(t)) }
func TestGateNoCandidate(t *testing.T)      { checkGateNoCandidate(t, live(t)) }
func TestGateNotEligible(t *testing.T)      { checkGateNotEligible(t, live(t)) }
func TestGateInvalid(t *testing.T)          { checkGateInvalid(t, live(t)) }
func TestLegacyMarked(t *testing.T)         { checkLegacyMarked(t, live(t)) }

func TestGateBundleHit(t *testing.T)               { checkGateBundleHit(t, live(t)) }
func TestGateBundlePinned(t *testing.T)            { checkGateBundlePinned(t, live(t)) }
func TestGetBundleRootHasPins(t *testing.T)        { checkGetBundleRootHasPins(t, live(t)) }
func TestBuildBundleRoot409(t *testing.T)          { checkBuildBundleRoot409(t, live(t)) }
func TestStoreHelpersRejectedNoWrite(t *testing.T) { checkStoreHelpersRejectedNoWrite(t, live(t)) }

func TestProofRootLocation(t *testing.T) {
	env := func(kv ...string) func(string) string {
		m := map[string]string{}
		for i := 0; i+1 < len(kv); i += 2 {
			m[kv[i]] = kv[i+1]
		}
		return func(k string) string { return m[k] }
	}
	if got, want := proofRootPath(env()), filepath.Join("..", "..", "examples", "bundle", "screaming"); got != want {
		t.Errorf("default %q, want %q", got, want)
	}
	if got, want := proofRootPath(env("BURROW_EXAMPLES_DIR", "/srv/burrow/examples")), "/srv/burrow/examples/bundle/screaming"; got != want {
		t.Errorf("with the env %q, want %q", got, want)
	}
	for name, tc := range map[string]struct {
		e    func(string) string
		want bool
	}{
		"nothing set":           {env(), false},
		"live, not required":    {env("BURROW_TOKEN_FILE", "/t"), false},
		"required without live": {env("BURROW_CONFORMANCE_REQUIRE_BUNDLE", "1"), false},
		"live and required":     {env("BURROW_TOKEN_FILE", "/t", "BURROW_CONFORMANCE_REQUIRE_BUNDLE", "1"), true},
		"live, require not 1":   {env("BURROW_TOKEN_FILE", "/t", "BURROW_CONFORMANCE_REQUIRE_BUNDLE", "yes"), false},
	} {
		if got := proofRootRequired(tc.e); got != tc.want {
			t.Errorf("%s: %v, want %v", name, got, tc.want)
		}
	}
}
