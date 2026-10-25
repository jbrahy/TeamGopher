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

	"github.com/TeamGopher/burrow/catalog"
	"github.com/TeamGopher/burrow/client"
	"github.com/TeamGopher/burrow/contract"
	"github.com/TeamGopher/burrow/sandbox"
	"github.com/TeamGopher/burrow/server"
	"github.com/TeamGopher/burrow/vector"
)

// localFn is one function of the fake catalog.
type localFn struct {
	key     string
	c       contract.Contract
	suite   vector.Suite
	digest  string
	body    string
	version int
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
	genErr  error  // returned by StartGenerate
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

func newLocalAPI() *localAPI {
	a := &localAPI{fns: map[string]*localFn{}, jobs: map[string]*localJob{}}
	hm := hmacContract()
	suite := vector.Suite{{
		Name: "rfc4231 case 1 valid", Category: "happy",
		Input:  raws(`"CwsLCwsLCwsLCwsLCwsLCwsLCws="`, `"SGkgVGhlcmU="`, `"sDRMYdjbOFNcqK/OrwvxK4gdwgDJgz2nJuk3bC4yz/c="`),
		Expect: vector.Expect{Output: raws(`true`)},
	}}
	a.fns[signature(hm)] = &localFn{key: hmacKey, c: hm, suite: suite, digest: digestOf(suite), body: "package main\n", version: 1}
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
	return &server.RenderingInfo{Lang: "go", Version: f.version, Body: f.body, BehaviorHash: hex.EncodeToString(b[:]),
		ContentHash: hex.EncodeToString(h[:]), VerifiedAt: time.Date(2026, 10, 25, 12, 0, 0, 0, time.UTC)}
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
	h := sha256.Sum256([]byte(signature(c)))
	return strings.ToLower(strings.ReplaceAll(c.Object, ".", "/")) + "/" + strings.ToLower(c.Verb) + "@" + hex.EncodeToString(h[:6])
}

func (a *localAPI) LangNames() []string { return []string{"go", "python"} }

func (a *localAPI) Lookup(_ context.Context, c contract.Contract, lang string) (server.LookupResult, error) {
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

func (a *localAPI) Store(_ context.Context, c contract.Contract, s vector.Suite, body []byte, lang string) (server.StoreResult, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if err := s.Validate(c); err != nil {
		return server.StoreResult{}, fmt.Errorf("%w: %v", server.ErrInvalid, err)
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
	if len(in.Contract.Effects) > 0 {
		return server.GenerateStartInfo{}, fmt.Errorf("%w: a contract with effects cannot be generated", server.ErrInvalid)
	}
	if in.Correlation != "" && !catalog.CorrelationRE.MatchString(in.Correlation) {
		return server.GenerateStartInfo{}, fmt.Errorf("%w: correlation must be 1 to 128 printable ascii characters without spaces", server.ErrInvalid)
	}
	if in.Vectors != nil {
		if err := in.Vectors.Validate(in.Contract); err != nil {
			return server.GenerateStartInfo{}, fmt.Errorf("%w: %v", server.ErrInvalid, err)
		}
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
	if lang != "go" {
		return server.BuildStart{}, fmt.Errorf("%w: the fake builds only go", server.ErrInvalid)
	}
	return server.BuildStart{Key: f.key, Lang: "go", Status: "verified", Rendering: f.rendering()}, nil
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
		case j.polls < 3:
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
	api := newLocalAPI()
	token := strings.Repeat("ab", 32)
	srv := httptest.NewServer(server.NewHandler(api, token, log.New(io.Discard, "", 0)))
	t.Cleanup(srv.Close)
	path := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(path, []byte(token+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return config{
		url: srv.URL, tokenFile: path, mutate: mutate, qwen: qwen,
		opts: []client.Option{client.WithBackoff()}, pollWait: time.Millisecond, pollCap: 30 * time.Second,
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

func TestLocalAgainstRealHandler(t *testing.T) {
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
