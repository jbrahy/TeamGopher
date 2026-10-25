package main

import (
	"bytes"
	"context"
	"encoding/json"
	"log"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/TeamGopher/burrow/catalog"
	"github.com/TeamGopher/burrow/client"
	"github.com/TeamGopher/burrow/contract"
	"github.com/TeamGopher/burrow/server"
	"github.com/TeamGopher/burrow/vector"
)

const (
	tToken = "example-token-0123456789abcdef0123456789abcdef"
	tKey   = "clamp/number.range@bc103e9a75b9"
	tID    = "0123456789abcdef0123456789abcdef"
	tDig   = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	tBody  = "func Clamp(v, lo, hi int64) int64 { return v }"
)

// fake implements the parts of server.API the example calls; any other method panics on the nil embedded interface.
type fake struct {
	server.API
	lookup  func() server.LookupResult
	gen     func(server.GenerateInput) server.GenerateStartInfo
	status  func() server.BuildInfo
	gens    atomic.Int64
	gotVecs atomic.Int64
}

func (f *fake) LangNames() []string { return []string{"go"} }
func (f *fake) LookupExact(context.Context, contract.Contract, string) (server.LookupResult, error) {
	return f.lookup(), nil
}
func (f *fake) StartGenerate(_ context.Context, in server.GenerateInput) (server.GenerateStartInfo, error) {
	f.gens.Add(1)
	if len(in.Vectors) > 0 {
		f.gotVecs.Add(1)
	}
	return f.gen(in), nil
}
func (f *fake) BuildStatus(context.Context, string) (server.BuildInfo, error) { return f.status(), nil }
func (f *fake) VectorsInfo(context.Context, string) (string, vector.Suite, catalog.SuiteInfo, error) {
	return tKey, vector.Suite{{Name: "a", Category: "typical", Input: []json.RawMessage{json.RawMessage(`1`), json.RawMessage(`0`), json.RawMessage(`2`)},
		Expect: vector.Expect{Output: []json.RawMessage{json.RawMessage(`1`)}}}}, catalog.SuiteInfo{Source: "model", Digest: tDig}, nil
}

func rendering() *server.RenderingInfo {
	return &server.RenderingInfo{Lang: "go", Version: 2, Body: tBody, BehaviorHash: strings.Repeat("ab", 32),
		ContentHash: strings.Repeat("cd", 32), VerifiedAt: time.Date(2026, 10, 25, 12, 0, 0, 0, time.UTC)}
}

func hit() server.LookupResult {
	c := contract.Contract{Verb: "Clamp", Object: "Number.Range", Outputs: []string{"int64"},
		Inputs:  []contract.Param{{Name: "value", Type: "int64"}, {Name: "low", Type: "int64"}, {Name: "high", Type: "int64"}},
		Effects: []string{}, Traits: []string{}, Failures: []string{}}
	return server.LookupResult{Outcome: "exact", Key: tKey, Contract: &c, Rendering: rendering()}
}

func finished() *time.Time { t := time.Now(); return &t }

func miss() server.LookupResult { return server.LookupResult{Outcome: "none"} }

type env struct {
	url, tokenFile string
	dir            string
}

func setup(t *testing.T, f *fake) env {
	t.Helper()
	srv := httptest.NewServer(server.NewHandler(f, tToken, log.New(&bytes.Buffer{}, "", 0)))
	t.Cleanup(srv.Close)
	dir := t.TempDir()
	tf := filepath.Join(dir, "token")
	if err := os.WriteFile(tf, []byte(tToken+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return env{url: srv.URL, tokenFile: tf, dir: dir}
}

func (e env) run(t *testing.T, args ...string) (int, string, string) {
	t.Helper()
	vars := map[string]string{"BURROW_URL": e.url, "BURROW_TOKEN_FILE": e.tokenFile}
	var out, errb bytes.Buffer
	code := run(args, func(k string) string { return vars[k] }, &out, &errb,
		client.WithBackoff(), client.WithPolling(time.Millisecond, 5*time.Second))
	for _, s := range []string{out.String(), errb.String()} {
		if strings.Contains(s, tToken) {
			t.Fatalf("token printed: %q", s)
		}
	}
	return code, out.String(), errb.String()
}

const clampContract = "../clamp/contract.json"

func TestReusedPrintsOriginInputsAndVersionNotBody(t *testing.T) {
	f := &fake{lookup: hit}
	code, out, errs := setup(t, f).run(t, clampContract)
	if code != 0 {
		t.Fatalf("exit %d stderr %q", code, errs)
	}
	for _, want := range []string{"origin reused key " + tKey, "inputs value low high", "version 2 behavior " + strings.Repeat("ab", 32)} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, tBody) {
		t.Errorf("body printed without -body:\n%s", out)
	}
	if f.gens.Load() != 0 {
		t.Errorf("generate called on a hit")
	}
}

func TestBodyFlagPrintsBody(t *testing.T) {
	_, out, _ := setup(t, &fake{lookup: hit}).run(t, "-body", clampContract)
	if !strings.Contains(out, tBody) {
		t.Fatalf("no body:\n%s", out)
	}
}

func TestNotEligibleExitsZero(t *testing.T) {
	f := &fake{lookup: func() server.LookupResult {
		r := hit()
		r.Contract.Effects = []string{"net"}
		r.Rendering = nil
		return r
	}}
	code, out, _ := setup(t, f).run(t, clampContract)
	if code != 0 || !strings.Contains(out, "origin not_eligible") || f.gens.Load() != 0 {
		t.Fatalf("exit %d gens %d out %q", code, f.gens.Load(), out)
	}
}

func TestMissGeneratesAndVerifies(t *testing.T) {
	f := &fake{lookup: miss,
		gen: func(server.GenerateInput) server.GenerateStartInfo {
			return server.GenerateStartInfo{ID: tID, Key: tKey, Lang: "go", Status: "queued"}
		},
		status: func() server.BuildInfo {
			return server.BuildInfo{ID: tID, Key: tKey, Lang: "go", Status: "verified", Attempts: 1, Kind: "generate", Rendering: rendering(), CreatedAt: time.Now().Add(-time.Minute), FinishedAt: finished()}
		}}
	e := setup(t, f)
	code, out, errs := e.run(t, clampContract, "../clamp/vectors.json")
	if code != 0 {
		t.Fatalf("exit %d stderr %q", code, errs)
	}
	for _, want := range []string{"origin lookup_missed", "job " + tID, "verified v2"} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	if f.gens.Load() != 1 || f.gotVecs.Load() != 1 {
		t.Errorf("generates %d with vectors %d", f.gens.Load(), f.gotVecs.Load())
	}
}

func TestNoGenerateStopsAtMiss(t *testing.T) {
	f := &fake{lookup: miss}
	code, out, _ := setup(t, f).run(t, "-no-generate", clampContract)
	if code != 0 || !strings.Contains(out, "origin lookup_missed") || f.gens.Load() != 0 {
		t.Fatalf("exit %d gens %d out %q", code, f.gens.Load(), out)
	}
}

func TestFailedExitsOne(t *testing.T) {
	f := &fake{lookup: miss,
		gen: func(server.GenerateInput) server.GenerateStartInfo {
			return server.GenerateStartInfo{ID: tID, Key: tKey, Lang: "go", Status: "queued"}
		},
		status: func() server.BuildInfo {
			return server.BuildInfo{ID: tID, Key: tKey, Lang: "go", Status: "failed", ErrorClass: "generation_exhausted", Attempts: 4, Kind: "generate", CreatedAt: time.Now().Add(-time.Minute), FinishedAt: finished()}
		}}
	code, out, _ := setup(t, f).run(t, clampContract)
	if code != 1 || !strings.Contains(out, "failed generation_exhausted after 4 attempts") {
		t.Fatalf("exit %d out %q", code, out)
	}
}

func TestUnconfirmedExitsThreeAndNeverConfirms(t *testing.T) {
	f := &fake{lookup: miss,
		gen: func(server.GenerateInput) server.GenerateStartInfo {
			return server.GenerateStartInfo{ID: tID, Key: tKey, Lang: "go", Status: "queued"}
		},
		status: func() server.BuildInfo {
			return server.BuildInfo{ID: tID, Key: tKey, Lang: "go", Status: "unconfirmed", Attempts: 1, Kind: "generate", CreatedAt: time.Now().Add(-time.Minute), FinishedAt: finished()}
		}}
	code, out, errs := setup(t, f).run(t, clampContract)
	if code != 3 || !strings.Contains(out, "suite "+tDig) || !strings.Contains(out, "review the suite, then confirm with ConfirmVectors") {
		t.Fatalf("exit %d out %q stderr %q", code, out, errs)
	}
}

func TestBadTokenFileExitsOneWithoutSecret(t *testing.T) {
	e := setup(t, &fake{lookup: hit})
	if err := os.Chmod(e.tokenFile, 0o666); err != nil {
		t.Fatal(err)
	}
	code, _, errs := e.run(t, clampContract)
	if code != 1 || errs == "" {
		t.Fatalf("exit %d stderr %q", code, errs)
	}
}

func TestUsageExitsTwo(t *testing.T) {
	code, _, errs := setup(t, &fake{lookup: hit}).run(t)
	if code != 2 || !strings.Contains(errs, "usage") {
		t.Fatalf("exit %d stderr %q", code, errs)
	}
}

func TestVerifiedWithoutRenderingDoesNotPanic(t *testing.T) {
	f := &fake{lookup: miss,
		gen: func(server.GenerateInput) server.GenerateStartInfo {
			return server.GenerateStartInfo{ID: tID, Key: tKey, Lang: "go", Status: "queued"}
		},
		status: func() server.BuildInfo {
			return server.BuildInfo{ID: tID, Key: tKey, Lang: "go", Status: "verified", Attempts: 1, Kind: "generate", CreatedAt: time.Now().Add(-time.Minute), FinishedAt: finished()}
		}}
	code, out, errs := setup(t, f).run(t, clampContract)
	if code != 0 || !strings.Contains(out, "verified, rendering replaced") {
		t.Fatalf("exit %d out %q stderr %q", code, out, errs)
	}
}

func TestGenerateAnswersUnconfirmedWithoutJob(t *testing.T) {
	f := &fake{lookup: miss,
		gen: func(server.GenerateInput) server.GenerateStartInfo {
			return server.GenerateStartInfo{Key: tKey, Lang: "go", Status: "unconfirmed", VectorsSource: "model"}
		}}
	code, out, errs := setup(t, f).run(t, clampContract)
	if code != 3 || !strings.Contains(out, "unconfirmed suite "+tDig) || !strings.Contains(out, "review the suite, then confirm with ConfirmVectors") {
		t.Fatalf("exit %d out %q stderr %q", code, out, errs)
	}
}
