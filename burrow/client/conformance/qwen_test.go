package conformance

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/TeamGopher/burrow/client"
)

// generateProbe starts at most one generate job for the generate probe and follows it. It returns an error instead
// of failing a test so that its failure paths can be tested.
func generateProbe(t *testing.T, cfg config) error {
	t.Helper()
	interval, limit := cfg.pollWait, cfg.pollCap
	if interval == 0 {
		interval = 10 * time.Second
	}
	if limit == 0 {
		limit = 60 * time.Minute
	}
	opts := append(append([]client.Option(nil), cfg.opts...), client.WithPolling(interval, limit))
	cl, err := client.NewFromTokenFile(cfg.url, cfg.tokenFile, opts...)
	if err != nil {
		return err
	}
	req := client.GenerateRequest{Contract: generateProbeContract(), Lang: "go", Vectors: generateProbeVectors(), Correlation: "burrow-conformance"}
	start, err := cl.Generate(ctx(t), req)
	if err != nil {
		return fmt.Errorf("generate: %w", err)
	}
	if start.ID == nil {
		if start.Status != "verified" || start.Rendering == nil {
			return fmt.Errorf("generate answered 200 with status %q and rendering %v", start.Status, start.Rendering)
		}
		return checkServed(t, cl, start.Key, start.Rendering)
	}
	again, err := cl.Generate(ctx(t), req)
	if err != nil {
		return fmt.Errorf("repeat generate: %w", err)
	}
	if again.ID == nil || *again.ID != *start.ID {
		return fmt.Errorf("repeat generate returned another job")
	}
	st, err := cl.Wait(ctx(t), *start.ID)
	if err != nil {
		return fmt.Errorf("wait: %w", err)
	}
	if !client.Terminal(st.Status) {
		return fmt.Errorf("wait returned non-terminal status %q", st.Status)
	}
	switch st.Status {
	case "verified":
		if st.Rendering == nil {
			return errors.New("verified job has no rendering")
		}
		return checkServed(t, cl, st.Key, st.Rendering)
	case "failed":
		class := ""
		if st.Error != nil {
			class = st.Error.Class
		}
		t.Logf("generate probe failed: class %q after %d attempts", class, st.Attempts)
		return fmt.Errorf("generate probe ended failed %s", class)
	}
	return fmt.Errorf("generate probe ended %s, which caller vectors cannot produce", st.Status)
}

// checkServed asserts that GetFunction and an exact Lookup serve r.
func checkServed(t *testing.T, cl *client.Client, key string, r *client.Rendering) error {
	t.Helper()
	got, err := cl.GetFunction(ctx(t), key, "go")
	if err != nil {
		return fmt.Errorf("get: %w", err)
	}
	if got.Rendering == nil || got.Rendering.BehaviorHash != r.BehaviorHash {
		return errors.New("served rendering differs from the job's")
	}
	look, err := cl.Lookup(ctx(t), generateProbeContract(), "")
	if err != nil {
		return fmt.Errorf("lookup: %w", err)
	}
	if look.Outcome != "exact" || look.Rendering == nil || look.Rendering.BehaviorHash != r.BehaviorHash {
		return fmt.Errorf("lookup outcome %q does not serve the rendering", look.Outcome)
	}
	return nil
}

func checkGenerateProbe(t *testing.T, cfg config) {
	if err := generateProbe(t, cfg); err != nil {
		t.Fatal(err)
	}
}

func TestGenerateProbe(t *testing.T) { checkGenerateProbe(t, liveQwen(t)) }
