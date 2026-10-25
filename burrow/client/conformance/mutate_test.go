package conformance

import (
	"errors"
	"strings"
	"testing"

	"github.com/TeamGopher/burrow/client"
	"github.com/TeamGopher/burrow/vector"
)

// storeProbe is the only Store call of the suite besides the two failure checks below, which send the same contract.
func storeProbe(t *testing.T, cl *client.Client, suite vector.Suite, body string) (*client.StoreResult, error) {
	t.Helper()
	return cl.Store(ctx(t), client.StoreRequest{Contract: storeProbeContract(), Vectors: suite, Body: body})
}

// ensureStoreProbe stores the probe exactly as checkMutateStoreProbe does, so the failure checks never run first
// against a catalog without it (a changed suite would otherwise become the stored one).
func ensureStoreProbe(t *testing.T, cl *client.Client) *client.StoreResult {
	t.Helper()
	res, err := storeProbe(t, cl, storeProbeVectors(), storeProbeBody)
	if err != nil {
		t.Fatalf("store probe: %v", err)
	}
	return res
}

func checkMutateStoreProbe(t *testing.T, cfg config) {
	cl := cfg.client(t)
	first := ensureStoreProbe(t, cl)
	if first.Status != "verified" || !first.Served || len(first.Failures) != 0 || first.Failures == nil {
		t.Fatalf("first store: status %q served %v failures %v", first.Status, first.Served, first.Failures)
	}
	// first.Reused is false only on the very first run ever. It is not asserted: finding out beforehand would need a
	// lookup of the probe contract, and a lookup of a probe-shaped contract can reach the verifier and the model.
	t.Logf("first store: created %v reused %v version %d", first.Created, first.Reused, first.Version)
	second := ensureStoreProbe(t, cl)
	if !second.Reused || second.Version != first.Version || second.Key != first.Key {
		t.Fatalf("second store: reused %v version %d key %q, first version %d key %q", second.Reused, second.Version, second.Key, first.Version, first.Key)
	}

	got, err := cl.GetFunction(ctx(t), first.Key, "go")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.Rendering == nil || got.Rendering.Body != storeProbeBody {
		t.Fatal("served body differs from the stored one")
	}
	v, err := cl.Vectors(ctx(t), first.Key)
	if err != nil {
		t.Fatalf("vectors: %v", err)
	}
	if v.Source != "caller" {
		t.Fatalf("vectors source %q", v.Source)
	}
	b, err := cl.Build(ctx(t), first.Key, "go")
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	if b.ID != nil || b.Rendering == nil {
		t.Fatalf("build id %v rendering %v", b.ID, b.Rendering)
	}
	look := lookupExactHMAC(t, cl, storeProbeContract())
	if look.Outcome != "exact" || look.Key == nil || *look.Key != first.Key || look.Origin() != client.OriginReused {
		t.Fatalf("lookup: outcome %q origin %q", look.Outcome, look.Origin())
	}
}

func checkMutateStoreConflict(t *testing.T, cfg config) {
	cl := cfg.client(t)
	ensureStoreProbe(t, cl)
	_, err := storeProbe(t, cl, storeProbeVectorsChanged(), storeProbeBody)
	if !errors.Is(err, client.ErrConflict) {
		t.Fatalf("store with a changed vector: %v", err)
	}
}

func checkMutateStoreCompileError(t *testing.T, cfg config) {
	cl := cfg.client(t)
	ensureStoreProbe(t, cl)
	_, err := storeProbe(t, cl, storeProbeVectors(), storeProbeBadBody)
	if !errors.Is(err, client.ErrInvalidRequest) || err == nil || !strings.Contains(err.Error(), "body failed to compile") {
		t.Fatalf("store with a body that does not compile: %v", err)
	}
}

func TestMutateStoreProbe(t *testing.T)        { checkMutateStoreProbe(t, liveMutate(t)) }
func TestMutateStoreConflict(t *testing.T)     { checkMutateStoreConflict(t, liveMutate(t)) }
func TestMutateStoreCompileError(t *testing.T) { checkMutateStoreCompileError(t, liveMutate(t)) }
