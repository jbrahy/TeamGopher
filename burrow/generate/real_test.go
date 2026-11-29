package generate

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/TeamGopher/burrow/contract"
	"github.com/TeamGopher/burrow/plugin/gocode"
	"github.com/TeamGopher/burrow/vector"
)

// realModel returns the model named by BURROW_LLM_URL and BURROW_LLM_MODEL, or
// skips; with BURROW_EXAMPLES_DIR it also finds the examples on the box.
func realModel(t *testing.T) (Model, string) {
	t.Helper()
	url := os.Getenv("BURROW_LLM_URL")
	if url == "" {
		t.Skip("BURROW_LLM_URL not set")
	}
	name := os.Getenv("BURROW_LLM_MODEL")
	if name == "" {
		name = "qwen3.6-35b-a3b"
	}
	m, err := New(url, name)
	if err != nil {
		t.Fatal(err)
	}
	ex := os.Getenv("BURROW_EXAMPLES_DIR")
	if ex == "" {
		ex = filepath.Join("..", "examples")
	}
	return m, ex
}

func loadExample(t *testing.T, ex, dir string) (contract.Contract, vector.Suite) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(ex, dir, "contract.json"))
	if err != nil {
		t.Fatal(err)
	}
	var c contract.Contract
	if err := json.Unmarshal(raw, &c); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(filepath.Join(ex, dir, "vectors.json"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	s, err := vector.Load(f)
	if err != nil {
		t.Fatal(err)
	}
	return c, s
}

// TestRealGenerate makes one real writer call for slugify; it runs only with BURROW_LLM_URL set.
func TestRealGenerate(t *testing.T) {
	m, ex := realModel(t)
	c, suite := loadExample(t, ex, "slugify")
	conv, err := gocode.GeneratedConventions(c)
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	code, err := m.Write(context.Background(), Request{Contract: c, Conventions: conv, Examples: suite, Attempt: 1})
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("latency %v, %d bytes", time.Since(start), len(code))
	if err := gocode.LintGenerated([]byte(code)); err != nil {
		t.Fatalf("generated code fails LintGenerated: %v", err)
	}
}

// TestRealPropose makes one real proposer call for clamp; it runs only with BURROW_LLM_URL set.
func TestRealPropose(t *testing.T) {
	m, ex := realModel(t)
	c, _ := loadExample(t, ex, "clamp")
	start := time.Now()
	proposed, err := m.Propose(context.Background(), ProposeRequest{Contract: c})
	if err != nil {
		t.Fatal(err)
	}
	kept, st := Accept(c, proposed)
	t.Logf("latency %v, proposed %d accepted %d (%+v)", time.Since(start), st.Proposed, st.Accepted, st)
	if len(kept) < 1 {
		t.Fatalf("Accept kept no vectors: %+v", st)
	}
}
