package build

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/TeamGopher/burrow/sandbox"
	"github.com/TeamGopher/burrow/vector"
	"github.com/TeamGopher/burrow/verify"
)

const (
	maxFeedback    = 8 << 10
	maxCompiler    = 2048
	maxVectorText  = 200
	maxFailingShow = 10
)

// Feedback turns the outcome of one verified attempt into the plain text the
// translator sees on the next attempt. status is the attempt status the
// build recorded, err the verification error and suite the vectors that ran;
// timeout is the sandbox time limit quoted for a timeout. Only compiler text,
// lint messages and vector summaries are included, at most 8 KiB in total, so
// nothing from the host or the model prompt reaches the model again. It
// returns an empty string for a status that has nothing to say.
func Feedback(status string, err error, suite vector.Suite, timeout time.Duration) string {
	var out string
	switch status {
	case "lint_error":
		if err != nil {
			out = "lint error: " + capBytes(strings.TrimPrefix(err.Error(), "generate project: "), maxCompiler)
		}
	case "compile_error":
		if err != nil {
			msg := err.Error()
			if i := strings.Index(msg, sandbox.ErrCompile.Error()+": "); i >= 0 {
				msg = msg[i+len(sandbox.ErrCompile.Error())+2:]
			}
			out = "compiler output:\n" + capBytes(msg, maxCompiler)
		}
	case "candidate":
		var f *verify.Failures
		if errors.As(err, &f) {
			out = failingVectors(f, suite)
		}
	case "timeout":
		out = fmt.Sprintf("the program did not finish within %d s", int(timeout.Seconds()))
	case "behavior_mismatch":
		out = "behavior hash differs from the reference although vectors passed; keep the reference behavior"
	case "sandbox_error":
		out = fmt.Sprintf("the harness output was rejected (%s); do not print to stdout", sandboxClass(err))
	}
	return capBytes(sanitize(out), maxFeedback-3)
}

// failingVectors lists up to maxFailingShow failing vectors with their input,
// expected and actual text, each capped.
func failingVectors(f *verify.Failures, suite vector.Suite) string {
	inputs := make(map[string]string, len(suite))
	for _, v := range suite {
		if _, ok := inputs[v.Name]; ok {
			continue
		}
		b, err := json.Marshal(v.Input)
		if err != nil {
			b = nil
		}
		inputs[v.Name] = string(b)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%d vectors failed:", len(f.Items))
	for i, it := range f.Items {
		if i == maxFailingShow {
			fmt.Fprintf(&b, "\n%d more failing vectors not shown", len(f.Items)-maxFailingShow)
			break
		}
		fmt.Fprintf(&b, "\nvector %q: input %s expected %s actual %s",
			it.Name, capBytes(inputs[it.Name], maxVectorText), capBytes(it.Expected, maxVectorText), capBytes(it.Actual, maxVectorText))
	}
	return b.String()
}

// sandboxClass names why the harness output was unusable.
func sandboxClass(err error) string {
	switch {
	case errors.Is(err, sandbox.ErrOutputTooLarge):
		return "output_too_large"
	case err != nil && strings.Contains(err.Error(), "harness exit"):
		return "harness_exit"
	}
	return "bad_results"
}

// sanitize drops control characters other than newline and tab and replaces
// invalid UTF-8.
func sanitize(s string) string {
	s = strings.ToValidUTF8(s, "�")
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) && r != '\n' && r != '\t' {
			return -1
		}
		return r
	}, s)
}

// capBytes limits s to n bytes without splitting a UTF-8 sequence and marks a
// cut with "...".
func capBytes(s string, n int) string {
	if len(s) <= n {
		return s
	}
	cut := n
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "..."
}
