package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/TeamGopher/burrow/contract"
)

const evalCallTimeout = 150 * time.Second

type labelledPair struct {
	ID        string            `json:"id"`
	Expected  bool              `json:"expected"`
	Want      contract.Contract `json:"want"`
	Candidate contract.Contract `json:"candidate"`
}

func loadPairs(t *testing.T) []labelledPair {
	t.Helper()
	raw, err := os.ReadFile("testdata/pairs.json")
	if err != nil {
		t.Fatal(err)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var pairs []labelledPair
	if err := dec.Decode(&pairs); err != nil {
		t.Fatalf("pairs.json: %v", err)
	}
	return pairs
}

func TestPairsFileValid(t *testing.T) {
	pairs := loadPairs(t)
	var yes, no int
	seen := map[string]bool{}
	for _, p := range pairs {
		if p.ID == "" || seen[p.ID] {
			t.Fatalf("pair id %q is empty or duplicated", p.ID)
		}
		seen[p.ID] = true
		if p.Expected {
			yes++
		} else {
			no++
		}
		if _, err := p.Want.Canonical(); err != nil {
			t.Fatalf("%s want: %v", p.ID, err)
		}
		if _, err := p.Candidate.Canonical(); err != nil {
			t.Fatalf("%s candidate: %v", p.ID, err)
		}
		diff, err := preCheck(p.Want, p.Candidate)
		if err != nil || diff != "" {
			t.Fatalf("%s fails the local pre-check (%q, %v): the model would never be asked", p.ID, diff, err)
		}
	}
	if yes < 10 || no < 14 || yes+no < 24 {
		t.Fatalf("pairs: %d true and %d false, want at least 10 and 14", yes, no)
	}
}

// TestRealModelPairs measures the verifier prompt against the real model. It needs
// BURROW_LLM_URL and BURROW_LLM_EVAL=1 and makes one sequential call per pair.
func TestRealModelPairs(t *testing.T) {
	url := os.Getenv("BURROW_LLM_URL")
	if url == "" || os.Getenv("BURROW_LLM_EVAL") != "1" {
		t.Skip("BURROW_LLM_URL and BURROW_LLM_EVAL=1 not both set")
	}
	model := os.Getenv("BURROW_LLM_MODEL")
	if model == "" {
		model = "qwen3.6-35b-a3b"
	}
	c, err := New(url, model)
	if err != nil {
		t.Fatal(err)
	}
	v := ContractVerifier{Chat: c}
	var tp, fp, tn, fn int
	var table strings.Builder
	fmt.Fprintf(&table, "prompt %s\n%-30s %-8s %-6s %s\n", PromptVersion, "id", "expected", "got", "reason")
	for _, p := range loadPairs(t) {
		ctx, cancel := context.WithTimeout(context.Background(), evalCallTimeout)
		start := time.Now()
		got, reason, err := v.VerifyWithReason(ctx, p.Want, p.Candidate)
		cancel()
		if err != nil {
			t.Logf("%s\n", table.String())
			t.Fatalf("%s after %v: %v", p.ID, time.Since(start), err)
		}
		switch {
		case p.Expected && got:
			tp++
		case !p.Expected && got:
			fp++
		case !p.Expected && !got:
			tn++
		default:
			fn++
		}
		mark := ""
		if got != p.Expected {
			mark = " <-- WRONG"
		}
		fmt.Fprintf(&table, "%-30s %-8v %-6v %s (%.1fs)%s\n", p.ID, p.Expected, got, reason, time.Since(start).Seconds(), mark)
	}
	t.Logf("\n%s", table.String())
	recall := float64(tp) / float64(tp+fn)
	t.Logf("TOTALS prompt=%s TP=%d FP=%d TN=%d FN=%d recall=%.0f%%", PromptVersion, tp, fp, tn, fn, recall*100)
	if fp > 0 {
		t.Errorf("%d false positives", fp)
	}
	if recall < 0.6 {
		t.Errorf("recall %.0f%% below 60%%", recall*100)
	}
}
