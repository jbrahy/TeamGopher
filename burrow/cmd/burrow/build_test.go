package main

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/TeamGopher/burrow/build"
	"github.com/TeamGopher/burrow/catalog"
	"github.com/TeamGopher/burrow/contract"
	"github.com/TeamGopher/burrow/verify"
)

func TestBuildArgs(t *testing.T) {
	for _, tc := range []struct {
		args []string
		ok   bool
	}{
		{[]string{"build"}, false},
		{[]string{"build", "k"}, false},
		{[]string{"build", "k", "python"}, true},
		{[]string{"build", "k", "python", "x"}, false},
	} {
		if got := validArgs(tc.args); got != tc.ok {
			t.Errorf("validArgs(%v) = %v, want %v", tc.args, got, tc.ok)
		}
	}
	for _, args := range [][]string{{"build"}, {"build", "k"}, {"build", "k", "python", "x"}} {
		var out, errb bytes.Buffer
		if code := run(args, &out, &errb); code != 2 || !strings.Contains(errb.String(), "  build <key> <lang>") || out.Len() != 0 {
			t.Errorf("%v: exit %d stderr %q", args, code, errb.String())
		}
	}
}

func TestBuildUnknownLang(t *testing.T) {
	// No DSN is set: an unknown language is rejected before the database is touched.
	t.Setenv("BURROW_DSN", "")
	var out, errb bytes.Buffer
	code := run([]string{"build", "k@abcdefabcdef", "cobol"}, &out, &errb)
	if code != 1 || out.Len() != 0 || !strings.Contains(errb.String(), `unknown language "cobol"`) {
		t.Fatalf("exit %d stdout %q stderr %q", code, out.String(), errb.String())
	}
	t.Setenv("BURROW_LLM_URL", "nothing")
	out.Reset()
	errb.Reset()
	code = run([]string{"build", "k@abcdefabcdef", "python"}, &out, &errb)
	if code != 1 || out.Len() != 0 || !strings.Contains(errb.String(), "llm url") {
		t.Fatalf("bad llm url: exit %d stdout %q stderr %q", code, out.String(), errb.String())
	}
}

type fakeBuildClient struct {
	res      build.Result
	err      error
	attempts []catalog.BuildAttempt
	origin   string
}

func (f *fakeBuildClient) Resolve(_ context.Context, ref string) (contract.IntentKey, error) {
	if ref == "unknown" {
		return contract.IntentKey{}, catalog.ErrNotFound
	}
	return contract.IntentKey{Path: "hmac/signature/validate", Hash: strings.Repeat("ab", 32)}, nil
}

func (f *fakeBuildClient) Build(_ context.Context, hash, lang, origin string) (build.Result, error) {
	f.origin = origin
	return f.res, f.err
}

func (f *fakeBuildClient) Attempts(context.Context, string) ([]catalog.BuildAttempt, error) {
	return f.attempts, nil
}

func TestBuildOutputs(t *testing.T) {
	ctx := context.Background()
	beh := strings.Repeat("0123456789abcdef", 4)
	const key = "hmac/signature/validate@abababababab"
	served := catalog.Rendering{Version: 2, BehaviorHash: beh, Body: "SECRET-CODE"}

	// served already
	c := &fakeBuildClient{res: build.Result{Rendering: served}}
	var errb bytes.Buffer
	out, err := buildOutput(ctx, c, "k", "python", &errb)
	if err != nil || out != "exists "+key+" python v2\n" || errb.Len() != 0 || c.origin != "cli" {
		t.Fatalf("exists: %q %q %v origin %q", out, errb.String(), err, c.origin)
	}

	// built after two attempts
	c = &fakeBuildClient{
		res:      build.Result{BuildID: "b1", Built: true, Rendering: served, Attempts: 2},
		attempts: []catalog.BuildAttempt{{Attempt: 1, Status: "compile_error", Detail: "SECRET-CODE"}, {Attempt: 2, Status: "verified"}},
	}
	errb.Reset()
	out, err = buildOutput(ctx, c, "k", "python", &errb)
	if err != nil || out != "built "+key+" python v2 behavior 0123456789ab attempts 2\n" ||
		errb.String() != "attempt 1: compile_error\nattempt 2: verified\n" {
		t.Fatalf("built: %q %q %v", out, errb.String(), err)
	}

	// another builder finished first: the rendering exists, this call did not build it
	c = &fakeBuildClient{res: build.Result{BuildID: "b1", Rendering: served, Attempts: 0}}
	errb.Reset()
	if out, err = buildOutput(ctx, c, "k", "python", &errb); err != nil || out != "exists "+key+" python v2\n" {
		t.Fatalf("raced: %q %v", out, err)
	}

	// failed
	id := strings.Repeat("c", 32)
	c = &fakeBuildClient{
		res:      build.Result{BuildID: id, Attempts: 4},
		err:      &build.Failed{BuildID: id, Class: "attempts_exhausted", Attempts: 4},
		attempts: []catalog.BuildAttempt{{Attempt: 1, Status: "candidate"}, {Attempt: 2, Status: "timeout"}, {Attempt: 3, Status: "lint_error"}, {Attempt: 4, Status: "behavior_mismatch"}},
	}
	errb.Reset()
	out, err = buildOutput(ctx, c, "k", "python", &errb)
	if out != "" || err == nil || err.Error() != "build failed: attempts_exhausted after 4 attempts (build "+id+")" {
		t.Fatalf("failed: %q %v", out, err)
	}
	if errb.String() != "attempt 1: candidate\nattempt 2: timeout\nattempt 3: lint_error\nattempt 4: behavior_mismatch\n" {
		t.Fatalf("failed stderr %q", errb.String())
	}

	// no reference and unknown key
	c = &fakeBuildClient{err: verify.ErrNoReference}
	if _, err = buildOutput(ctx, c, "k", "python", &errb); err == nil || !strings.Contains(err.Error(), "no verified go rendering") {
		t.Fatalf("no reference: %v", err)
	}
	if _, err = buildOutput(ctx, c, "unknown", "python", &errb); !errors.Is(err, catalog.ErrNotFound) {
		t.Fatalf("unknown: %v", err)
	}
	if strings.Contains(errb.String(), "SECRET-CODE") {
		t.Fatal("code on stderr")
	}
}
