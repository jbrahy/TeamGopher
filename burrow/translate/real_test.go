package translate

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/TeamGopher/burrow/contract"
	"github.com/TeamGopher/burrow/llm"
)

// TestRealTranslate makes one real model call; it runs only with BURROW_LLM_URL set.
func TestRealTranslate(t *testing.T) {
	url := os.Getenv("BURROW_LLM_URL")
	if url == "" {
		t.Skip("BURROW_LLM_URL not set")
	}
	model := os.Getenv("BURROW_LLM_MODEL")
	if model == "" {
		model = "qwen3.6-35b-a3b"
	}
	ex := os.Getenv("BURROW_EXAMPLES_DIR")
	if ex == "" {
		ex = "../examples"
	}
	cj, err := os.ReadFile(ex + "/trim/contract.json")
	if err != nil {
		t.Fatal(err)
	}
	var c contract.Contract
	if err := json.Unmarshal(cj, &c); err != nil {
		t.Fatal(err)
	}
	ref, err := os.ReadFile(ex + "/trim/body.go.txt")
	if err != nil {
		t.Fatal(err)
	}
	chat, err := llm.NewWithLimit(url, model, CallTimeout)
	if err != nil {
		t.Fatal(err)
	}
	conv := "def run(inp: dict) -> dict: take inp[\"text\"], return {\"r0\": result}.\n" +
		"Allowed modules: re, string."
	start := time.Now()
	code, err := Translator{Chat: chat}.Translate(context.Background(), Request{
		Lang: "python", Attempt: 1, Contract: c, Conventions: conv, Reference: string(ref),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("latency %v, %d bytes", time.Since(start), len(code))
	if strings.TrimSpace(code) == "" {
		t.Fatal("empty code")
	}
}
