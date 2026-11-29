package conformance

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/TeamGopher/burrow/build"
	"github.com/TeamGopher/burrow/catalog"
	"github.com/TeamGopher/burrow/client"
	"github.com/TeamGopher/burrow/contract"
	"github.com/TeamGopher/burrow/gate"
	"github.com/TeamGopher/burrow/internal/localrun"
	"github.com/TeamGopher/burrow/plugin/gocode"
	"github.com/TeamGopher/burrow/sandbox"
	"github.com/TeamGopher/burrow/seed"
	"github.com/TeamGopher/burrow/server"
	"github.com/TeamGopher/burrow/vector"
	"github.com/TeamGopher/burrow/verify"
)

// localFn is one function of the fake catalog.
type localFn struct {
	key     string
	c       contract.Contract
	suite   vector.Suite
	digest  string
	body    string
	version int
	// helpers are the functions the body imports (the proof root's bundle).
	helpers []*localFn
}

func hashOf(body string) string {
	h := sha256.Sum256([]byte(body))
	return hex.EncodeToString(h[:])
}

func (f *localFn) intentKey() contract.IntentKey {
	k, err := f.c.Key()
	if err != nil {
		panic(err)
	}
	return k
}

// bundleVersion is the function's bundle version: its content hash and its direct helpers' (hash, version).
func (f *localFn) bundleVersion() string {
	var deps []gate.BundleDep
	for _, h := range f.helpers {
		deps = append(deps, gate.BundleDep{Hash: h.intentKey().Hash, Version: h.bundleVersion()})
	}
	v, err := gate.BundleVersionOf(hashOf(f.body), deps)
	if err != nil {
		panic(err)
	}
	return v
}

// closure is every helper function below f, each once, as the gate's source serves them.
func (f *localFn) closure() []gate.Helper {
	seen := map[string]bool{}
	var out []gate.Helper
	var walk func(from *localFn, direct bool)
	walk = func(from *localFn, direct bool) {
		for _, h := range from.helpers {
			k := h.intentKey()
			if seen[k.Hash] {
				continue
			}
			seen[k.Hash] = true
			g := gate.Helper{Key: k, Contract: h.c, Version: h.version, Body: h.body, ContentHash: hashOf(h.body),
				BehaviorHash: h.rendering().BehaviorHash, Pin: h.bundleVersion(), Direct: direct}
			for _, sub := range h.helpers {
				g.Requires = append(g.Requires, sub.intentKey().Hash)
			}
			slices.Sort(g.Requires)
			out = append(out, g)
			walk(h, false)
		}
	}
	walk(f, true)
	slices.SortFunc(out, func(a, b gate.Helper) int { return strings.Compare(a.Key.Hash, b.Key.Hash) })
	return out
}

type localJob struct {
	id, key  string
	polls    int
	status   string
	finished *time.Time
}

// localAPI is a server.API that answers like the live service for the fixtures and keeps a log of every effective
// write (a store that created or changed something, a generate that started a job).
type localAPI struct {
	mu      sync.Mutex
	fns     map[string]*localFn // by signature
	jobs    map[string]*localJob
	writes  []string
	genFail string // class of a failed generate job
	slowFor int    // polls before a generate job ends (default 3)
	genErr  error  // returned by StartGenerate
	regress bool   // drop the vector and correlation rules, as a regressed Service would
	runner  verify.Runner
	trails  int64 // trail rows "stored" by gate lookups
}

func signature(c contract.Contract) string {
	var in []string
	for _, p := range c.Inputs {
		in = append(in, p.Name+":"+p.Type)
	}
	slices.Sort(in)
	return c.Verb + "|" + c.Object + "|" + strings.Join(in, ",") + "|" + strings.Join(c.Outputs, ",")
}

func digestOf(s vector.Suite) string {
	b, _ := json.Marshal(s)
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

// newLocalAPI serves the shipped hmac example (examples/hmac: its body and vectors, both in this repository, so the
// local Go runner may run the body for gate lookups).
func newLocalAPI(t *testing.T) *localAPI {
	t.Helper()
	a := &localAPI{fns: map[string]*localFn{}, jobs: map[string]*localJob{}}
	hm := hmacContract()
	body, err := os.ReadFile(filepath.Join("..", "..", "examples", "hmac", "body.go.txt"))
	if err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(filepath.Join("..", "..", "examples", "hmac", "vectors.json"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	suite, err := vector.Load(f)
	if err != nil {
		t.Fatal(err)
	}
	a.fns[signature(hm)] = &localFn{key: hmacKey, c: hm, suite: suite, digest: digestOf(suite), body: string(body), version: 1}
	// the proof root of Phase 4h: examples/bundle/screaming over the library's snakecase function
	load := func(dir string) (contract.Contract, vector.Suite, string) {
		cb, err := os.ReadFile(filepath.Join(dir, "contract.json"))
		if err != nil {
			t.Fatal(err)
		}
		c, err := contract.Load(strings.NewReader(string(cb)))
		if err != nil {
			t.Fatal(err)
		}
		vf, err := os.Open(filepath.Join(dir, "vectors.json"))
		if err != nil {
			t.Fatal(err)
		}
		defer vf.Close()
		sv, err := vector.Load(vf)
		if err != nil {
			t.Fatal(err)
		}
		bb, err := os.ReadFile(filepath.Join(dir, "body.go.txt"))
		if err != nil {
			t.Fatal(err)
		}
		return c, sv, string(bb)
	}
	hc, hs, hb := load(filepath.Join("..", "..", "library", "string", "snakecase", "convert"))
	helper := &localFn{key: keyFor(hc), c: hc, suite: hs, digest: digestOf(hs), body: hb, version: 1}
	rc, rs, rb := load(proofRootDir)
	root := &localFn{key: keyFor(rc), c: rc, suite: rs, digest: digestOf(rs), body: rb, version: 1, helpers: []*localFn{helper}}
	a.fns[signature(hc)], a.fns[signature(rc)] = helper, root
	return a
}

func (a *localAPI) writeLog() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return slices.Clone(a.writes)
}

func (f *localFn) rendering() *server.RenderingInfo {
	h := sha256.Sum256([]byte(f.body))
	b := sha256.Sum256([]byte(f.digest + f.body))
	r := &server.RenderingInfo{Lang: "go", Version: f.version, Body: f.body, BehaviorHash: hex.EncodeToString(b[:]),
		ContentHash: hex.EncodeToString(h[:]), VerifiedAt: time.Date(2026, 10, 25, 12, 0, 0, 0, time.UTC)}
	if len(f.helpers) > 0 {
		for _, hf := range f.helpers {
			r.Helpers = append(r.Helpers, server.HelperRef{Burrow: gate.BundleID(hf.intentKey()), Pin: hf.bundleVersion()})
		}
		slices.SortFunc(r.Helpers, func(a, b server.HelperRef) int { return strings.Compare(a.Burrow, b.Burrow) })
		r.BundleVersion = f.bundleVersion()
	}
	return r
}

func (a *localAPI) byHash(hash string) *localFn {
	for _, f := range a.fns {
		if f.intentKey().Hash == hash {
			return f
		}
	}
	return nil
}

func (a *localAPI) byKey(ref string) *localFn {
	for _, f := range a.fns {
		if f.key == ref {
			return f
		}
	}
	return nil
}

func keyFor(c contract.Contract) string {
	k, err := c.Key()
	if err != nil {
		panic(err)
	}
	return k.String()
}

func (a *localAPI) LangNames() []string { return []string{"go", "python"} }

// LookupExact answers the legacy mode: exact key only.
func (a *localAPI) LookupExact(_ context.Context, c contract.Contract, lang string) (server.LookupResult, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if lang != "go" && lang != "python" {
		return server.LookupResult{}, fmt.Errorf("%w: unknown lang", server.ErrInvalid)
	}
	f := a.fns[signature(c)]
	if f == nil {
		return server.LookupResult{Outcome: "none"}, nil
	}
	st := f.c
	res := server.LookupResult{Outcome: "exact", Key: f.key, Contract: &st}
	if lang == "go" {
		res.Rendering = f.rendering()
	}
	return res, nil
}

// LookupGate runs the real gate engine over the fake catalog with the local Go runner, and numbers the trail like
// the Service (the request id comes from the handler).
func (a *localAPI) LookupGate(ctx context.Context, in server.GateInput) (server.GateResult, error) {
	e := &gate.Engine{Source: localSource{a}, Runner: a.runner, RunLimit: 30 * time.Second, Budget: 200 * time.Second}
	out, err := e.Lookup(ctx, gate.Request{Contract: in.Contract, Vectors: in.Vectors, Pin: in.Pin})
	if err != nil {
		return server.GateResult{}, err
	}
	a.mu.Lock()
	a.trails++
	id := a.trails
	a.mu.Unlock()
	out.Trail.RequestID = server.RequestID(ctx)
	return server.GateResult{Outcome: out, TrailID: id, AwaitingConfirmation: out.AwaitingConfirmation}, nil
}

// localSource is gate.Source over the fake catalog: every function is served, and Nearest nominates every function
// (as a worst-case embedder would), in key order.
type localSource struct{ a *localAPI }

func (s localSource) byHash(hash string) *localFn {
	for _, f := range s.a.fns {
		if k, err := f.c.Key(); err == nil && k.Hash == hash {
			return f
		}
	}
	return nil
}

func (s localSource) Exact(_ context.Context, hash string) (*gate.Candidate, error) {
	s.a.mu.Lock()
	defer s.a.mu.Unlock()
	f := s.byHash(hash)
	if f == nil {
		return nil, nil
	}
	k, err := f.c.Key()
	if err != nil {
		return nil, err
	}
	return &gate.Candidate{Key: k, Contract: f.c}, nil
}

func (s localSource) Nearest(_ context.Context, _ contract.Contract, k int) ([]gate.Candidate, error) {
	s.a.mu.Lock()
	defer s.a.mu.Unlock()
	var out []gate.Candidate
	for _, f := range s.a.fns {
		key, err := f.c.Key()
		if err != nil {
			return nil, err
		}
		out = append(out, gate.Candidate{Key: key, Contract: f.c})
	}
	slices.SortFunc(out, func(x, y gate.Candidate) int { return strings.Compare(x.Key.String(), y.Key.String()) })
	return out[:min(k, len(out))], nil
}

func (s localSource) Served(_ context.Context, hash string) (*gate.Served, error) {
	s.a.mu.Lock()
	defer s.a.mu.Unlock()
	f := s.byHash(hash)
	if f == nil {
		return nil, nil
	}
	r := f.rendering()
	return &gate.Served{Version: r.Version, Body: r.Body, ContentHash: r.ContentHash, BehaviorHash: r.BehaviorHash, VerifiedAt: r.VerifiedAt,
		Helpers: f.closure()}, nil
}

func (s localSource) AwaitingConfirmation(context.Context, string) (bool, error) { return false, nil }

func (a *localAPI) Store(_ context.Context, in server.StoreInput) (server.StoreResult, error) {
	c, s, body := in.Contract, in.Vectors, in.Body
	a.mu.Lock()
	defer a.mu.Unlock()
	if err := s.Validate(c); err != nil {
		return server.StoreResult{}, fmt.Errorf("%w: %v", server.ErrInvalid, err)
	}
	// the helper checks run before any write, as the service's do
	var declared []string
	for i, h := range in.Helpers {
		if _, err := gate.ParsePin(h.Burrow, h.Pin); err != nil {
			return server.StoreResult{}, fmt.Errorf("%w: helpers[%d] is malformed", server.ErrInvalid, i)
		}
		declared = append(declared, h.Burrow[strings.LastIndexByte(h.Burrow, '@')+1:])
	}
	if len(in.Helpers) > 0 || strings.Contains(string(body), "burrowfn") {
		if _, err := gocode.CheckHelperImports(body, declared); err != nil {
			return server.StoreResult{}, fmt.Errorf("%w: body: %v", server.ErrInvalid, err)
		}
	}
	for _, h := range in.Helpers {
		hf := a.byHash(h.Burrow[strings.LastIndexByte(h.Burrow, '@')+1:])
		if hf == nil || gate.BundleID(hf.intentKey()) != h.Burrow || hf.bundleVersion() != h.Pin {
			return server.StoreResult{}, fmt.Errorf("%w: helper is not the served version", server.ErrHelperPinStale)
		}
	}
	f := a.fns[signature(c)]
	if f != nil && f.digest != digestOf(s) {
		return server.StoreResult{}, catalog.ErrVectorsExist
	}
	if strings.Contains(string(body), "notDefined") {
		return server.StoreResult{}, fmt.Errorf("%w: body.go:4:15: undefined: notDefined", sandbox.ErrCompile)
	}
	res := server.StoreResult{Status: "verified", Embedded: true, Served: true}
	switch {
	case f == nil:
		f = &localFn{key: keyFor(c), c: c, suite: s, digest: digestOf(s), body: string(body), version: 1}
		a.fns[signature(c)] = f
		res.Created = true
		a.writes = append(a.writes, "store "+c.Object)
	case f.body == string(body):
		res.Reused = true
	default:
		f.body, f.version = string(body), f.version+1
		a.writes = append(a.writes, "store "+c.Object)
	}
	res.Key, res.Version, res.Behavior = f.key, f.version, f.rendering().BehaviorHash[:12]
	return res, nil
}

func (a *localAPI) Get(_ context.Context, ref, lang string) (string, server.RenderingInfo, bool, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	f := a.byKey(ref)
	if f == nil || lang != "go" {
		return "", server.RenderingInfo{}, false, nil
	}
	return f.key, *f.rendering(), true, nil
}

func (a *localAPI) VectorsInfo(_ context.Context, ref string) (string, vector.Suite, catalog.SuiteInfo, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	f := a.byKey(ref)
	if f == nil {
		return "", nil, catalog.SuiteInfo{}, catalog.ErrNotFound
	}
	return f.key, f.suite, catalog.SuiteInfo{Source: "caller", Confirmed: true, Digest: f.digest}, nil
}

func (a *localAPI) StartGenerate(_ context.Context, in server.GenerateInput) (server.GenerateStartInfo, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	chk := in
	if a.regress {
		// A Service that lost its vector and correlation rules but still refuses effects. The effects case cannot be
		// made harmless (a changed contract is a new function), which is why it also carries an invalid input name.
		chk.Vectors, chk.Correlation = nil, ""
	}
	if err := server.ValidateGenerate(chk); err != nil {
		return server.GenerateStartInfo{}, err
	}
	if a.genErr != nil {
		return server.GenerateStartInfo{}, a.genErr
	}
	sig := signature(in.Contract)
	out := server.GenerateStartInfo{Key: keyFor(in.Contract), Lang: "go", VectorsSource: "caller", Correlation: in.Correlation}
	if f := a.fns[sig]; f != nil {
		out.Status, out.Rendering, out.Key = "verified", f.rendering(), f.key
		return out, nil
	}
	if j := a.jobs[sig]; j != nil {
		out.ID, out.Status = j.id, j.status
		return out, nil
	}
	id := fmt.Sprintf("%032x", len(a.jobs)+1)
	a.jobs[sig] = &localJob{id: id, key: out.Key, status: "queued"}
	a.writes = append(a.writes, "generate "+in.Contract.Object)
	out.ID, out.Status = id, "queued"
	return out, nil
}

func (a *localAPI) ConfirmVectors(_ context.Context, ref, digest, _ string) (server.ConfirmInfo, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	f := a.byKey(ref)
	if f == nil {
		return server.ConfirmInfo{}, catalog.ErrNotFound
	}
	if f.digest != digest {
		return server.ConfirmInfo{}, catalog.ErrSuiteDigest
	}
	return server.ConfirmInfo{Key: f.key, Source: "caller", Confirmed: true, Served: true, Embedded: true}, nil
}

func (a *localAPI) StartBuild(_ context.Context, ref, lang string) (server.BuildStart, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	f := a.byKey(ref)
	if f == nil {
		return server.BuildStart{}, catalog.ErrNotFound
	}
	if lang != "go" && len(f.helpers) > 0 {
		return server.BuildStart{}, build.ErrBundleNotTranslatable
	}
	if lang != "go" {
		return server.BuildStart{}, fmt.Errorf("%w: the fake builds only go", server.ErrInvalid)
	}
	return server.BuildStart{Key: f.key, Lang: "go", Status: "verified", Rendering: f.rendering()}, nil
}

func (a *localAPI) verifyAfter() int {
	if a.slowFor > 3 {
		return a.slowFor
	}
	return 3
}

// BuildStatus moves a generate job queued, running, then verified (or failed with genFail).
func (a *localAPI) BuildStatus(_ context.Context, id string) (server.BuildInfo, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for sig, j := range a.jobs {
		if j.id != id {
			continue
		}
		j.polls++
		now := time.Date(2026, 10, 25, 12, 0, j.polls, 0, time.UTC)
		info := server.BuildInfo{ID: id, Key: j.key, Lang: "go", Kind: "generate", VectorsSource: "caller", Correlation: "burrow-conformance", CreatedAt: now}
		switch {
		case j.polls < 2:
			info.Status = "queued"
		case j.polls < a.verifyAfter():
			info.Status, info.Attempts = "running", 1
		case a.genFail != "":
			info.Status, info.Attempts, info.ErrorClass, info.FinishedAt = "failed", 4, a.genFail, &now
		default:
			info.Status, info.Attempts, info.FinishedAt = "verified", 1, &now
			if a.fns[sig] == nil {
				body := "package main\n"
				suite := generateProbeVectors()
				a.fns[sig] = &localFn{key: j.key, c: generateProbeContract(), suite: suite, digest: digestOf(suite), body: body, version: 1}
			}
			info.Rendering = a.fns[sig].rendering()
		}
		j.status = info.Status
		return info, nil
	}
	return server.BuildInfo{}, catalog.ErrNotFound
}

// localRig starts the real handler over a fake API and returns a config pointing at it.
func localRig(t *testing.T, mutate, qwen bool) (config, *localAPI) {
	t.Helper()
	api := newLocalAPI(t)
	r := &localrun.Runner{}
	t.Cleanup(r.Close)
	api.runner = r
	token := strings.Repeat("ab", 32)
	srv := httptest.NewServer(server.NewHandler(api, token, log.New(io.Discard, "", 0)))
	t.Cleanup(srv.Close)
	path := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(path, []byte(token+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, noGo := seed.LocalGo()
	return config{
		url: srv.URL, tokenFile: path, mutate: mutate, qwen: qwen, stateFile: filepath.Join(t.TempDir(), "qwen.state"),
		opts: []client.Option{client.WithBackoff()}, pollWait: time.Millisecond, pollCap: 30 * time.Second,
		gateRunSkip: noGo,
	}, api
}

func runChecks(t *testing.T, cfg config) {
	t.Helper()
	read := []struct {
		name  string
		check func(*testing.T, config)
	}{
		{"Health", checkHealth}, {"Unauthorized", checkUnauthorized}, {"LookupExactHMAC", checkLookupExactHMAC},
		{"LookupStoredOrder", checkLookupStoredOrder}, {"LookupMiss", checkLookupMiss}, {"GetFunctionHMAC", checkGetFunctionHMAC},
		{"VectorsHMAC", checkVectorsHMAC}, {"BuildGoReturnsServed", checkBuildGoReturnsServed},
		{"BuildStatusErrors", checkBuildStatusErrors}, {"HostileInputs", checkHostileInputs}, {"Headers", checkHeaders},
		{"GateHMACHit", checkGateHMACHit}, {"GateHMACWrongVector", checkGateHMACWrongVector}, {"GatePinned", checkGatePinned},
		{"GateNoCandidate", checkGateNoCandidate}, {"GateNotEligible", checkGateNotEligible}, {"GateInvalid", checkGateInvalid},
		{"LegacyMarked", checkLegacyMarked}, {"StoreHelpersRejectedNoWrite", checkStoreHelpersRejectedNoWrite},
		{"GateBundleHit", checkGateBundleHit}, {"GateBundlePinned", checkGateBundlePinned},
		{"GetBundleRootHasPins", checkGetBundleRootHasPins}, {"BuildBundleRoot409", checkBuildBundleRoot409},
	}
	for _, c := range read {
		t.Run(c.name, func(t *testing.T) { c.check(t, cfg) })
	}
	if cfg.mutate {
		t.Run("MutateStoreProbe", func(t *testing.T) { checkMutateStoreProbe(t, cfg) })
		t.Run("MutateStoreConflict", func(t *testing.T) { checkMutateStoreConflict(t, cfg) })
		t.Run("MutateStoreCompileError", func(t *testing.T) { checkMutateStoreCompileError(t, cfg) })
	}
	if cfg.qwen {
		t.Run("GenerateProbe", func(t *testing.T) { checkGenerateProbe(t, cfg) })
	}
}

// skipLocalWithLiveEnv keeps the fake-backed tests out of a live run.
func skipLocalWithLiveEnv(t *testing.T) {
	t.Helper()
	if os.Getenv("BURROW_URL") != "" {
		t.Skip("BURROW_URL is set: this is a live run")
	}
}

func TestLocalAgainstRealHandler(t *testing.T) {
	skipLocalWithLiveEnv(t)
	for _, m := range []struct {
		name         string
		mutate, qwen bool
		wantWrites   []string
	}{
		{"read-only", false, false, nil},
		{"mutate", true, false, []string{"store BurrowConformance.StoreProbe"}},
		{"qwen", true, true, []string{"store BurrowConformance.StoreProbe", "generate BurrowConformance.GenerateProbe"}},
	} {
		t.Run(m.name, func(t *testing.T) {
			cfg, api := localRig(t, m.mutate, m.qwen)
			runChecks(t, cfg)
			if got := api.writeLog(); !slices.Equal(got, m.wantWrites) {
				t.Fatalf("writes after the first run = %q, want %q", got, m.wantWrites)
			}
			// A second run finds the probes in place and writes nothing more.
			runChecks(t, cfg)
			if got := api.writeLog(); !slices.Equal(got, m.wantWrites) {
				t.Fatalf("writes after the second run = %q, want %q", got, m.wantWrites)
			}
		})
	}
}

func TestLocalGenerateProbeFailed(t *testing.T) {
	skipLocalWithLiveEnv(t)
	cfg, api := localRig(t, true, true)
	api.genFail = "compile_error"
	err := generateProbe(t, cfg)
	if err == nil || err.Error() != "generate probe ended failed compile_error" {
		t.Fatalf("err = %v", err)
	}
	if got := api.writeLog(); len(got) != 1 {
		t.Fatalf("writes = %q, want one generate", got)
	}
}

func TestLocalGenerateProbeConflictStartsNothing(t *testing.T) {
	skipLocalWithLiveEnv(t)
	cfg, api := localRig(t, true, true)
	api.genErr = catalog.ErrActiveBuild
	err := generateProbe(t, cfg)
	if err == nil || !strings.Contains(err.Error(), "conflict") {
		t.Fatalf("err = %v", err)
	}
	if got := api.writeLog(); len(got) != 0 {
		t.Fatalf("writes = %q", got)
	}
}

func TestLocalHMACKeyFixture(t *testing.T) {
	skipLocalWithLiveEnv(t)
	if got := keyFor(hmacContract()); got != hmacKey {
		t.Fatalf("hmac contract key %q, fixture %q", got, hmacKey)
	}
}

// A failed job leaves the marker; the next run refuses before it POSTs anything; QWEN_RETRY=1 allows one more job,
// and a verified job clears the marker.
func TestLocalFailureMarkerBlocksRetry(t *testing.T) {
	skipLocalWithLiveEnv(t)
	cfg, api := localRig(t, true, true)
	api.genFail = "compile_error"
	if err := generateProbe(t, cfg); err == nil {
		t.Fatal("expected a failure")
	}
	b, err := os.ReadFile(cfg.stateFile)
	if err != nil || !strings.Contains(string(b), "class=compile_error") {
		t.Fatalf("marker = %q, %v", b, err)
	}
	if fi, _ := os.Stat(cfg.stateFile); fi.Mode().Perm() != 0o600 {
		t.Fatalf("marker mode %v", fi.Mode())
	}
	before := api.writeLog()
	err = generateProbe(t, cfg)
	if err == nil || !strings.Contains(err.Error(), "QWEN_RETRY") {
		t.Fatalf("second run: %v", err)
	}
	if got := api.writeLog(); !slices.Equal(got, before) {
		t.Fatalf("the refused run wrote %q", got)
	}
	// The retry starts a new job (the fake's job table is keyed by contract, so clear it like a real failed job).
	api.jobs = map[string]*localJob{}
	api.genFail = ""
	cfg.qwenRetry = true
	if err := generateProbe(t, cfg); err != nil {
		t.Fatalf("retry: %v", err)
	}
	if got := api.writeLog(); len(got) != 2 {
		t.Fatalf("writes after retry = %q", got)
	}
	if _, err := os.Lstat(cfg.stateFile); err == nil {
		t.Fatal("marker survived a verified retry")
	}
}

// A marker that is a symlink is never written through.
func TestLocalMarkerSymlinkNotFollowed(t *testing.T) {
	skipLocalWithLiveEnv(t)
	cfg, _ := localRig(t, true, true)
	target := filepath.Join(t.TempDir(), "victim")
	if err := os.Symlink(target, cfg.stateFile); err != nil {
		t.Fatal(err)
	}
	if err := writeMarker(cfg, "x"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(target); err == nil {
		t.Fatal("wrote through the symlink")
	}
}

// A served probe ends a qwen run with no POST at all, marker or not.
func TestLocalServedProbeSkipsGenerate(t *testing.T) {
	skipLocalWithLiveEnv(t)
	cfg, api := localRig(t, true, true)
	if err := generateProbe(t, cfg); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfg.stateFile, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := generateProbe(t, cfg); err != nil {
		t.Fatalf("served probe with a marker: %v", err)
	}
	if got := api.writeLog(); len(got) != 1 {
		t.Fatalf("writes = %q", got)
	}
}

// Wait must not be bound by the 5 minute call context. The call timeout is scaled to 50 ms while the job takes
// longer than that to finish.
func TestLocalWaitOutlivesCallContext(t *testing.T) {
	skipLocalWithLiveEnv(t)
	cfg, api := localRig(t, true, true)
	api.slowFor = 12
	cfg.pollWait = 20 * time.Millisecond
	old := callTimeout
	callTimeout = 50 * time.Millisecond
	t.Cleanup(func() { callTimeout = old })
	start := time.Now()
	if err := generateProbe(t, cfg); err != nil {
		t.Fatalf("slow job: %v", err)
	}
	if time.Since(start) < 100*time.Millisecond {
		t.Fatal("the job was not slower than the call context")
	}
}

// If the server's validation regressed, every hostile Generate would land on the served hmac contract and be
// answered 200 served; the check must then fail and nothing may be written.
func TestLocalHostileCatchesRegressedValidation(t *testing.T) {
	skipLocalWithLiveEnv(t)
	cfg, api := localRig(t, false, false)
	api.regress = true
	cl := cfg.client(t)
	hv, err := cl.Vectors(context.Background(), hmacKey)
	if err != nil {
		t.Fatal(err)
	}
	problems := strings.Join(hostileGenerate(t, cl, hv.Vectors), "\n")
	for _, want := range []string{"wrong input count", "correlation with a space"} {
		if !strings.Contains(problems, want) {
			t.Errorf("regressed validation not reported for %q; problems:\n%s", want, problems)
		}
	}
	if got := api.writeLog(); len(got) != 0 {
		t.Fatalf("writes = %q", got)
	}
}

func TestLiveEntryPointsSkipWithoutEnvironment(t *testing.T) {
	if envCfg.skipReason() == "" {
		t.Skip("environment is set; the live tests run instead")
	}
	for name, fn := range map[string]func(*testing.T) config{"live": live, "mutate": liveMutate, "qwen": liveQwen} {
		t.Run(name, func(t *testing.T) {
			fn(t)
			t.Fatal("did not skip")
		})
	}
}

// The seven gate checks against the in-process server: the real handler over the fake catalog, the real gate engine
// and the local Go runner on the shipped hmac body. The checks that run a body skip without a local Go toolchain.
func localGate(t *testing.T, check func(*testing.T, config)) *localAPI {
	t.Helper()
	skipLocalWithLiveEnv(t)
	cfg, api := localRig(t, false, false)
	check(t, cfg)
	if got := api.writeLog(); len(got) != 0 {
		t.Fatalf("writes = %q", got)
	}
	return api
}

func TestConformanceLocalGateHMACHit(t *testing.T)         { localGate(t, checkGateHMACHit) }
func TestConformanceLocalGateHMACWrongVector(t *testing.T) { localGate(t, checkGateHMACWrongVector) }
func TestConformanceLocalGatePinned(t *testing.T)          { localGate(t, checkGatePinned) }
func TestConformanceLocalGateNoCandidate(t *testing.T)     { localGate(t, checkGateNoCandidate) }
func TestConformanceLocalGateNotEligible(t *testing.T)     { localGate(t, checkGateNotEligible) }
func TestConformanceLocalGateInvalid(t *testing.T)         { localGate(t, checkGateInvalid) }
func TestConformanceLocalLegacyMarked(t *testing.T)        { localGate(t, checkLegacyMarked) }

func TestConformanceLocalGateBundleHit(t *testing.T)        { localGate(t, checkGateBundleHit) }
func TestConformanceLocalGateBundlePinned(t *testing.T)     { localGate(t, checkGateBundlePinned) }
func TestConformanceLocalGetBundleRootHasPins(t *testing.T) { localGate(t, checkGetBundleRootHasPins) }
func TestConformanceLocalBuildBundleRoot409(t *testing.T)   { localGate(t, checkBuildBundleRoot409) }
func TestConformanceLocalStoreHelpersRejectedNoWrite(t *testing.T) {
	localGate(t, checkStoreHelpersRejectedNoWrite)
}

// Each gate lookup stores one trail row and a refused request none: a read-only run adds exactly 7 rows, and 5 more
// when the server holds the proof root (one for the hit, three for the pinned check, one for the pins check).
func TestConformanceLocalGateTrailRows(t *testing.T) {
	skipLocalWithLiveEnv(t)
	cfg, api := localRig(t, false, false)
	cfg.needGateRun(t)
	for _, check := range []func(*testing.T, config){checkGateHMACHit, checkGateHMACWrongVector, checkGatePinned,
		checkGateNoCandidate, checkGateNotEligible, checkGateInvalid, checkLegacyMarked,
		checkGateBundleHit, checkGateBundlePinned, checkGetBundleRootHasPins} {
		check(t, cfg)
	}
	api.mu.Lock()
	defer api.mu.Unlock()
	if api.trails != 12 {
		t.Fatalf("trail rows = %d, want 12", api.trails)
	}
}

// A server without the proof root skips the bundle checks that need it.
func TestConformanceLocalBundleChecksSkipWithoutProofRoot(t *testing.T) {
	skipLocalWithLiveEnv(t)
	cfg, api := localRig(t, false, false)
	api.mu.Lock()
	for sig, f := range api.fns {
		if len(f.helpers) > 0 || f.c.Object == "String.SnakeCase" {
			delete(api.fns, sig)
		}
	}
	api.mu.Unlock()
	cfg.needGateRun(t)
	for name, check := range map[string]func(*testing.T, config){"hit": checkGateBundleHit, "pinned": checkGateBundlePinned,
		"get": checkGetBundleRootHasPins, "build": checkBuildBundleRoot409} {
		t.Run(name, func(t *testing.T) {
			check(t, cfg)
			t.Fatal("did not skip")
		})
	}
}
