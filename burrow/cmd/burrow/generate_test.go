package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/TeamGopher/burrow/build"
	"github.com/TeamGopher/burrow/catalog"
	"github.com/TeamGopher/burrow/contract"
	"github.com/TeamGopher/burrow/generate"
	"github.com/TeamGopher/burrow/vector"
)

const hmacContract = "../../examples/hmac/contract.json"

func TestGenerateArgs(t *testing.T) {
	for _, tc := range []struct {
		args []string
		ok   bool
	}{
		{[]string{"generate"}, false},
		{[]string{"generate", "c.json"}, true},
		{[]string{"generate", "c.json", "v.json"}, true},
		{[]string{"generate", "c.json", "v.json", "x"}, false},
	} {
		if got := validArgs(tc.args); got != tc.ok {
			t.Errorf("validArgs(%v) = %v, want %v", tc.args, got, tc.ok)
		}
	}
	for _, args := range [][]string{{"generate"}, {"generate", "a", "b", "c"}} {
		var out, errb bytes.Buffer
		if code := run(args, &out, &errb); code != 2 || out.Len() != 0 {
			t.Errorf("%v: exit %d stdout %q", args, code, out.String())
		}
		for _, form := range []string{
			"  generate <contract.json> [<vectors.json>]",
			"  vectors --show <key>",
			"  vectors --confirm <key> <suite sha256>",
			"--sweep fails cli rows of both build and generate",
		} {
			if !strings.Contains(errb.String(), form) {
				t.Errorf("usage lacks %q", form)
			}
		}
	}
}

type fakeGenClient struct {
	res      build.Result
	err      error
	attempts []catalog.BuildAttempt
	digest   string
	req      build.GenerateRequest
}

func (f *fakeGenClient) Generate(_ context.Context, req build.GenerateRequest) (build.Result, error) {
	f.req = req
	return f.res, f.err
}
func (f *fakeGenClient) Attempts(context.Context, string) ([]catalog.BuildAttempt, error) {
	return f.attempts, nil
}
func (f *fakeGenClient) SuiteDigest(context.Context, string) (string, error) { return f.digest, nil }

func TestGenerateOutputs(t *testing.T) {
	ctx := context.Background()
	c, err := loadContract(hmacContract)
	if err != nil {
		t.Fatal(err)
	}
	k, _ := c.Key()
	key := k.String()
	beh := strings.Repeat("0123456789abcdef", 4)
	dig := strings.Repeat("9f", 32)
	req := build.GenerateRequest{Contract: c, Origin: "cli"}

	// exists
	f := &fakeGenClient{res: build.Result{Rendering: catalog.Rendering{Version: 3}}}
	var errb bytes.Buffer
	out, err := generateOutput(ctx, f, req, &errb)
	if err != nil || out != "exists "+key+" go v3\n" || errb.Len() != 0 || f.req.Origin != "cli" {
		t.Fatalf("exists: %q %q %v", out, errb.String(), err)
	}

	// generated, model vectors
	f = &fakeGenClient{
		res: build.Result{BuildID: "b1", Built: true, Rendering: catalog.Rendering{Version: 1, BehaviorHash: beh, Body: "SECRET-CODE"},
			Attempts: 2, VectorsSource: "model", VectorsProposed: 9, VectorsAccepted: 7},
		attempts: []catalog.BuildAttempt{{Attempt: 1, Status: "compile_error", Detail: "SECRET-CODE"}, {Attempt: 2, Status: "verified"}},
	}
	errb.Reset()
	out, err = generateOutput(ctx, f, req, &errb)
	if err != nil || out != "generated "+key+" go v1 behavior 0123456789ab attempts 2 vectors model\n" ||
		errb.String() != "vectors: proposed 9 accepted 7\nattempt 1: compile_error\nattempt 2: verified\n" {
		t.Fatalf("generated: %q %q %v", out, errb.String(), err)
	}

	// generated, caller vectors: no proposed line
	f = &fakeGenClient{res: build.Result{BuildID: "b1", Built: true, Rendering: catalog.Rendering{Version: 1, BehaviorHash: beh},
		Attempts: 1, VectorsSource: "caller"}}
	errb.Reset()
	out, err = generateOutput(ctx, f, req, &errb)
	if err != nil || !strings.HasSuffix(out, "attempts 1 vectors caller\n") || strings.Contains(errb.String(), "vectors:") {
		t.Fatalf("caller: %q %q %v", out, errb.String(), err)
	}

	// unconfirmed: line, exit 3, hint on stderr
	f = &fakeGenClient{res: build.Result{BuildID: "b1", Unconfirmed: true, Version: 2, VectorsSource: "model", VectorsProposed: 5, VectorsAccepted: 5},
		digest: dig, attempts: []catalog.BuildAttempt{{Attempt: 1, Status: "verified"}}}
	errb.Reset()
	out, err = generateOutput(ctx, f, req, &errb)
	if out != "unconfirmed "+key+" go v2 vectors model suite "+dig+"\n" || err == nil || exitCodeFor(err) != 3 {
		t.Fatalf("unconfirmed: %q %v", out, err)
	}
	if strings.Contains(out, "SECRET") || errb.String() != "vectors: proposed 5 accepted 5\nattempt 1: verified\n" {
		t.Fatalf("unconfirmed stderr %q", errb.String())
	}
	if err.Error() != "confirm with: burrow vectors --confirm "+key+" "+dig {
		t.Fatalf("hint %q", err.Error())
	}

	// failed
	id := strings.Repeat("c", 32)
	f = &fakeGenClient{
		res:      build.Result{BuildID: id, Attempts: 4},
		err:      &build.Failed{BuildID: id, Class: "generation_exhausted", Attempts: 4},
		attempts: []catalog.BuildAttempt{{Attempt: 1, Status: "generator_error"}, {Attempt: 2, Status: "timeout"}},
	}
	errb.Reset()
	out, err = generateOutput(ctx, f, req, &errb)
	if out != "" || err == nil || err.Error() != "generate failed: generation_exhausted after 4 attempts (build "+id+")" || exitCodeFor(err) != 1 {
		t.Fatalf("failed: %q %v", out, err)
	}
	if errb.String() != "attempt 1: generator_error\nattempt 2: timeout\n" {
		t.Fatalf("failed stderr %q", errb.String())
	}

	// a failure that carries the id only in the error still lists attempts
	f = &fakeGenClient{err: &build.Failed{BuildID: id, Class: "no_vectors", Attempts: 0},
		attempts: []catalog.BuildAttempt{{Attempt: 1, Status: "generator_error"}}}
	errb.Reset()
	if _, err = generateOutput(ctx, f, req, &errb); err == nil || errb.String() != "attempt 1: generator_error\n" {
		t.Fatalf("id from error: %v %q", err, errb.String())
	}
}

func TestGenerateCanceled(t *testing.T) {
	c, _ := loadContract(hmacContract)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	id := strings.Repeat("d", 32)
	for _, f := range []*fakeGenClient{
		{res: build.Result{BuildID: id}, err: &build.Failed{BuildID: id, Class: "canceled"}},
		{res: build.Result{BuildID: id}, err: context.Canceled},
	} {
		out, err := generateOutput(ctx, f, build.GenerateRequest{Contract: c, Origin: "cli"}, &bytes.Buffer{})
		var ce *canceledError
		if out != "" || !errors.As(err, &ce) || ce.id != id || exitCodeFor(err) != 130 {
			t.Fatalf("canceled: %q %v", out, err)
		}
	}
}

func TestGenerateValidationBeforeDB(t *testing.T) {
	// No DSN and an unusable model address: every refusal below must come
	// from the request itself, before either is used.
	t.Setenv("BURROW_DSN", "")
	t.Setenv("BURROW_LLM_URL", "nothing")
	dir := t.TempDir()
	write := func(name, body string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	raw, err := os.ReadFile(hmacContract)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	m["effects"] = []string{"network"}
	eff, _ := json.Marshal(m)
	withEffects := write("effects.json", string(eff))
	emptyVec := write("empty.json", "[]")
	badVec := write("bad.json", `[{"name":"x"}]`)

	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"generate", withEffects}, "effects"},
		{[]string{"generate", hmacContract, emptyVec}, "vectors must not be empty"},
		{[]string{"generate", hmacContract, badVec}, "vectors"},
		{[]string{"generate", filepath.Join(dir, "missing.json")}, "no such file"},
	} {
		var out, errb bytes.Buffer
		code := run(tc.args, &out, &errb)
		if code != 1 || out.Len() != 0 || !strings.Contains(errb.String(), tc.want) ||
			strings.Contains(errb.String(), "BURROW_DSN") || strings.Contains(errb.String(), "llm url") {
			t.Errorf("%v: exit %d stdout %q stderr %q", tc.args, code, out.String(), errb.String())
		}
	}

	// A valid request gets past validation and then meets the next check.
	var out, errb bytes.Buffer
	if code := run([]string{"generate", hmacContract}, &out, &errb); code != 1 || !strings.Contains(errb.String(), "llm url") {
		t.Fatalf("bad llm url: exit %d stderr %q", code, errb.String())
	}
	t.Setenv("BURROW_LLM_URL", "http://127.0.0.1:2")
	errb.Reset()
	if code := run([]string{"generate", hmacContract}, &out, &errb); code != 1 || !strings.Contains(errb.String(), "BURROW_DSN not set") {
		t.Fatalf("no dsn: exit %d stderr %q", code, errb.String())
	}
}

func TestGenerateTimeout(t *testing.T) {
	if generateTimeout != 45*time.Minute {
		t.Fatalf("generateTimeout %v", generateTimeout)
	}
}

func TestVectorsShowConfirmArgs(t *testing.T) {
	dig := strings.Repeat("ab", 32)
	for _, tc := range []struct {
		args []string
		ok   bool
	}{
		{[]string{"vectors", "--show", "k"}, true},
		{[]string{"vectors", "--show"}, false},
		{[]string{"vectors", "--show", "k", "x"}, false},
		{[]string{"vectors", "--confirm", "k", dig}, true},
		{[]string{"vectors", "--confirm", "k"}, false},
		{[]string{"vectors", "--confirm"}, false},
		{[]string{"vectors", "--confirm", "k", dig, "x"}, false},
		{[]string{"vectors", "--replace", "k", "v.json"}, true},
		{[]string{"vectors", "k", "v.json"}, true},
		{[]string{"vectors", "k", "--confirm", dig}, false},
		{[]string{"vectors", "--show", "--confirm", dig}, false},
	} {
		if got := validArgs(tc.args); got != tc.ok {
			t.Errorf("validArgs(%v) = %v, want %v", tc.args, got, tc.ok)
		}
	}
	// A bad digest is refused before the database is used.
	t.Setenv("BURROW_DSN", "")
	var out, errb bytes.Buffer
	if code := run([]string{"vectors", "--confirm", "k@abcdefabcdef", "XYZ"}, &out, &errb); code != 1 ||
		!strings.Contains(errb.String(), "64 lowercase hex") {
		t.Fatalf("bad digest: exit %d stderr %q", code, errb.String())
	}
}

func TestVectorsConfirmOutputs(t *testing.T) {
	st := newCmdStore(t)
	ctx := context.Background()
	load := func(dir string) (contract.IntentKey, vector.Suite) {
		c, err := loadContract("../../examples/" + dir + "/contract.json")
		if err != nil {
			t.Fatal(err)
		}
		k, _, err := st.Put(ctx, c)
		if err != nil {
			t.Fatal(err)
		}
		f, err := os.Open("../../examples/" + dir + "/vectors.json")
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		s, err := vector.Load(f)
		if err != nil {
			t.Fatal(err)
		}
		return k, s
	}

	// no suite yet
	k1, s1 := load("hmac")
	var errb bytes.Buffer
	if _, err := vectorsShowOutput(ctx, st, k1.String(), &errb); err == nil || err.Error() != "no stored vectors for "+k1.String() {
		t.Fatalf("show without suite: %v", err)
	}
	if _, err := vectorsConfirmOutput(ctx, st, k1.String(), strings.Repeat("a", 64)); err == nil || err.Error() != "no stored vectors for "+k1.String() {
		t.Fatalf("confirm without suite: %v", err)
	}

	// model suite, no rendering: confirm says not served
	if ins, err := st.PutModelVectors(ctx, k1.Hash, s1, "fake/pv1"); err != nil || !ins {
		t.Fatalf("put model vectors: %v %v", ins, err)
	}
	out, err := vectorsShowOutput(ctx, st, k1.String(), &errb)
	if err != nil {
		t.Fatal(err)
	}
	info, _ := st.VectorsInfo(ctx, k1.Hash)
	if want := "source model confirmed false suite " + info.Digest + "\n"; errb.String() != want {
		t.Fatalf("show stderr %q want %q", errb.String(), want)
	}
	var back vector.Suite
	if err := json.Unmarshal([]byte(out), &back); err != nil || len(back) != len(s1) {
		t.Fatalf("show stdout: %v", err)
	}
	if _, err := vectorsConfirmOutput(ctx, st, k1.String(), strings.Repeat("0", 64)); err == nil ||
		err.Error() != "stored vectors differ from the given digest; run burrow vectors --show again" {
		t.Fatalf("stale digest: %v", err)
	}
	if info, _ := st.VectorsInfo(ctx, k1.Hash); info.Confirmed {
		t.Fatal("a stale digest confirmed the suite")
	}
	out, err = vectorsConfirmOutput(ctx, st, k1.String(), info.Digest)
	if err != nil || out != "confirmed "+k1.String()+" suite "+info.Digest[:12]+" not served\n" {
		t.Fatalf("confirm: %q %v", out, err)
	}
	if info, _ := st.VectorsInfo(ctx, k1.Hash); !info.Confirmed || info.ConfirmedBy != "cli" {
		t.Fatalf("after confirm: %+v", info)
	}
	// a second confirm of the same digest is harmless
	if out2, err := vectorsConfirmOutput(ctx, st, k1.String(), info.Digest); err != nil || out2 != out {
		t.Fatalf("repeat: %q %v", out2, err)
	}

	// model suite with a verified rendering waiting: confirm serves it
	k2, s2 := load("trim")
	if _, err := st.PutModelVectors(ctx, k2.Hash, s2, "fake/pv1"); err != nil {
		t.Fatal(err)
	}
	sj, _ := json.Marshal(s2)
	now := time.Now().UTC()
	if _, err := st.PutRendering(ctx, catalog.Rendering{IntentHash: k2.Hash, Lang: "go", Body: "gobody", BehaviorHash: strings.Repeat("a", 64),
		Status: "verified", VerifiedAt: &now, SuiteJSON: sj}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.VerifiedBody(ctx, k2.Hash, "go"); !errors.Is(err, catalog.ErrNotFound) {
		t.Fatalf("unconfirmed suite served a body: %v", err)
	}
	info2, _ := st.VectorsInfo(ctx, k2.Hash)
	out, err = vectorsConfirmOutput(ctx, st, k2.String(), info2.Digest)
	if err != nil || out != "confirmed "+k2.String()+" suite "+info2.Digest[:12]+" served go v1\n" {
		t.Fatalf("confirm serves: %q %v", out, err)
	}
}

func TestSweepFailsCliGenerateRows(t *testing.T) {
	st := newCmdStore(t)
	ctx := context.Background()
	c, _ := loadContract(hmacContract)
	k, _, err := st.Put(ctx, c)
	if err != nil {
		t.Fatal(err)
	}
	id, err := st.CreateGenerateBuild(ctx, k.Hash, "cli", "fake/g1", "")
	if err != nil {
		t.Fatal(err)
	}
	out, err := sweepBuildsOutput(ctx, st)
	if err != nil || out != "interrupted 1\n" {
		t.Fatalf("sweep: %q %v", out, err)
	}
	if bd, _ := st.GetBuild(ctx, id); bd.Status != "failed" || bd.ErrorClass != "interrupted" {
		t.Fatalf("generate row: %+v", bd)
	}
}

func TestNewWriter(t *testing.T) {
	t.Setenv("BURROW_LLM_URL", "http://127.0.0.1:2")
	t.Setenv("BURROW_LLM_MODEL", "m1")
	w, err := newWriter()
	if err != nil || w.Name() != "m1/"+generate.PromptVersion {
		t.Fatalf("writer %q %v", w.Name(), err)
	}
	t.Setenv("BURROW_LLM_URL", "nothing")
	if _, err := newWriter(); err == nil {
		t.Fatal("bad url accepted")
	}
}

func TestGenerateOutputActiveBuildHint(t *testing.T) {
	c, err := loadContract(hmacContract)
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeGenClient{err: fmt.Errorf("create generate build x: %w", catalog.ErrActiveBuild)}
	var errb bytes.Buffer
	_, err = generateOutput(context.Background(), f, build.GenerateRequest{Contract: c, Origin: "cli"}, &errb)
	if !errors.Is(err, catalog.ErrActiveBuild) {
		t.Fatalf("err = %v, want ErrActiveBuild preserved", err)
	}
	want := "an earlier generate job for this function is still queued or running; if it was killed, run: burrow build --sweep"
	if !strings.Contains(err.Error(), want) {
		t.Fatalf("err = %q, want hint %q", err.Error(), want)
	}
}
