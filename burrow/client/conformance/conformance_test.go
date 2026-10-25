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
