package build

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/TeamGopher/burrow/sandbox"
	"github.com/TeamGopher/burrow/vector"
	"github.com/TeamGopher/burrow/verify"
)

func suiteOf(names ...string) vector.Suite {
	var s vector.Suite
	for _, n := range names {
		s = append(s, vector.Vector{Name: n, Input: []json.RawMessage{json.RawMessage(`"in-` + n + `"`)}})
	}
	return s
}

func TestFeedbackFailingVectors(t *testing.T) {
	long := strings.Repeat("x", 500)
	f := &verify.Failures{Items: []verify.VectorFailure{{Name: "a", Expected: "output [true]", Actual: long}}}
	s := suiteOf("a")
	s[0].Input = []json.RawMessage{json.RawMessage(`"` + long + `"`)}
	got := Feedback("candidate", f, s, time.Minute)
	if !strings.Contains(got, `vector "a": input `) || !strings.Contains(got, "expected output [true]") || !strings.Contains(got, " actual ") {
		t.Fatalf("got %q", got)
	}
	if strings.Contains(got, long) || len(got) > 700 {
		t.Fatalf("not capped: %d bytes", len(got))
	}
}

func TestFeedbackAtMostTenVectors(t *testing.T) {
	var items []verify.VectorFailure
	var names []string
	for i := 0; i < 15; i++ {
		n := fmt.Sprintf("v%02d", i)
		names = append(names, n)
		items = append(items, verify.VectorFailure{Name: n, Expected: "e", Actual: "a"})
	}
	got := Feedback("candidate", &verify.Failures{Items: items}, suiteOf(names...), time.Minute)
	if strings.Count(got, "vector \"") != 10 || strings.Contains(got, `"v10"`) {
		t.Fatalf("got %q", got)
	}
}

func TestFeedbackCompilerAndLint(t *testing.T) {
	big := strings.Repeat("e", 5000)
	got := Feedback("compile_error", fmt.Errorf("run sandbox: %w: %s", sandbox.ErrCompile, big), nil, time.Minute)
	if len(got) > 2048+64 || !strings.HasPrefix(got, "e") && !strings.Contains(got, "eeee") {
		t.Fatalf("compiler text not capped: %d", len(got))
	}
	got = Feedback("lint_error", errors.New("generate project: body has a forbidden import"), nil, time.Minute)
	if !strings.Contains(got, "forbidden import") {
		t.Fatalf("got %q", got)
	}
}

func TestFeedbackFixedSentences(t *testing.T) {
	got := Feedback("timeout", sandbox.ErrTimeout, nil, 90*time.Second)
	if got != "the program did not finish within 90 s" {
		t.Fatalf("got %q", got)
	}
	got = Feedback("behavior_mismatch", verify.ErrBehaviorMismatch, nil, time.Minute)
	if got != "behavior hash differs from the reference although vectors passed; keep the reference behavior" {
		t.Fatalf("got %q", got)
	}
	got = Feedback("sandbox_error", sandbox.ErrOutputTooLarge, nil, time.Minute)
	if got != "the harness output was rejected (output_too_large); do not print to stdout" {
		t.Fatalf("got %q", got)
	}
	got = Feedback("sandbox_error", errors.New("run sandbox: harness exit 2: boom"), nil, time.Minute)
	if got != "the harness output was rejected (harness_exit); do not print to stdout" {
		t.Fatalf("got %q", got)
	}
	got = Feedback("sandbox_error", errors.New("parse results: harness output nonce mismatch"), nil, time.Minute)
	if got != "the harness output was rejected (bad_results); do not print to stdout" {
		t.Fatalf("got %q", got)
	}
}

func TestFeedbackSanitizedAndCapped(t *testing.T) {
	got := Feedback("lint_error", errors.New("bad\x00\x1b[31m text"), nil, time.Minute)
	if strings.ContainsAny(got, "\x00\x1b") {
		t.Fatalf("control characters kept: %q", got)
	}
	got = Feedback("lint_error", errors.New(strings.Repeat("y", 20000)), nil, time.Minute)
	if len(got) > 8<<10 {
		t.Fatalf("len %d", len(got))
	}
	if Feedback("verified", nil, nil, time.Minute) != "" || Feedback("translator_error", errors.New("x"), nil, time.Minute) != "" {
		t.Fatal("verified and translator errors give no feedback")
	}
}
