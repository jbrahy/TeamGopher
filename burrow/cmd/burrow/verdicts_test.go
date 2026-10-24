package main

import (
	"strings"
	"testing"
	"time"

	"github.com/TeamGopher/burrow/catalog"
)

func TestVerdictLineSanitizesVerifierName(t *testing.T) {
	v := catalog.Verdict{
		WantHash: strings.Repeat("a", 64), CandidateHash: strings.Repeat("b", 64),
		Verifier: "m\x1b[2J‮/p4​", Matched: true, Reason: "ok", Created: time.Unix(0, 0),
	}
	line := verdictLine(v)
	if !strings.Contains(line, " m[2J/p4 ") || strings.ContainsAny(line, "\x1b‮​") {
		t.Fatalf("line %q", line)
	}
}
