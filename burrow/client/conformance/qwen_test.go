package conformance

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/TeamGopher/burrow/client"
)

// errMarker is returned, before any request that could start a job, while the failure marker exists.
func errMarker(cfg config) error {
	return fmt.Errorf("an earlier qwen run ended failed (marker %s); a failed job costs up to 4 model calls and a repeat "+
		"starts a new one: read the marker, then set BURROW_CONFORMANCE_QWEN_RETRY=1 to try once more or delete the file",
		cfg.stateFile)
}

// markerExists reports whether anything is at the marker path (a symlink counts: it is never followed).
func markerExists(cfg config) (bool, error) {
	_, err := os.Lstat(cfg.stateFile)
	switch {
	case err == nil:
		return true, nil
	case errors.Is(err, os.ErrNotExist):
		return false, nil
	}
	return false, fmt.Errorf("marker %s: %w", cfg.stateFile, err)
}

// writeMarker records a failed job: class and time, no secrets. O_EXCL, so a planted symlink is never written
// through; an existing marker (a retry run) is replaced.
func writeMarker(cfg config, class string) error {
	if err := os.Remove(cfg.stateFile); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	f, err := os.OpenFile(cfg.stateFile, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, werr := fmt.Fprintf(f, "generate probe failed class=%s at %s\n", class, time.Now().UTC().Format(time.RFC3339))
	if cerr := f.Close(); werr == nil {
		werr = cerr
	}
	return werr
}

func clearMarker(cfg config) {
	_ = os.Remove(cfg.stateFile)
}

// generateProbe starts at most one generate job for the generate probe and follows it. It returns an error instead
// of failing a test so that its failure paths can be tested.
//
// Spend rules: a read-only GET of the probe's own key comes first, and a served probe ends the run with 0 calls. A
// failed job is never retried here: the server starts a new job (up to 4 calls) on every repeat POST of a function
// whose last job failed, so a run that ends failed leaves the marker file, and while it exists a run refuses to
// POST unless BURROW_CONFORMANCE_QWEN_RETRY=1.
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
	k, err := generateProbeContract().Key()
	if err != nil {
		return err
	}
	if got, err := cl.GetFunction(ctx(t), k.String(), "go"); err == nil && got.Rendering != nil {
		return checkServed(t, cl, k.String(), got.Rendering)
	} else if err != nil && !errors.Is(err, client.ErrNotFound) {
		return fmt.Errorf("get probe: %w", err)
	}
	exists, err := markerExists(cfg)
	if err != nil {
		return err
	}
	if exists && !cfg.qwenRetry {
		return errMarker(cfg)
	}

	req := client.GenerateRequest{Contract: generateProbeContract(), Lang: "go", Vectors: generateProbeVectors(), Correlation: "burrow-conformance"}
	start, err := cl.Generate(ctx(t), req)
	if err != nil {
		return fmt.Errorf("generate: %w", err)
	}
	switch {
	case start.Status == "unconfirmed":
		return errors.New("generate answered unconfirmed, which caller vectors cannot produce; nothing more was sent")
	case start.ID == nil:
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
	st, err := cl.Wait(waitCtx(t, limit), *start.ID)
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
		clearMarker(cfg)
		return checkServed(t, cl, st.Key, st.Rendering)
	case "failed":
		class := ""
		if st.Error != nil {
			class = st.Error.Class
		}
		t.Logf("generate probe failed: class %q after %d attempts", class, st.Attempts)
		if err := writeMarker(cfg, strings.Map(func(r rune) rune {
			if r >= 'a' && r <= 'z' || r == '_' {
				return r
			}
			return '?'
		}, class)); err != nil {
			t.Logf("could not write the marker %s: %v", cfg.stateFile, err)
		}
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
