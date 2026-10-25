// Package conformance is the live conformance suite for the Burrow HTTP API as the Go client sees it. It holds only
// tests; the package has no importable code.
//
// The suite runs against a real Burrow service named by environment variables. The service listens on loopback on
// its own host, so the supported place to run it is that host: a laptop with a tunnel is NOT a supported target. On
// the box, scripts/run-conformance.sh builds the test binary and runs it as gophermind; GopherMind runs
//
//	go test github.com/TeamGopher/burrow/client/conformance
//
// on the box as gophermind with the variables below set.
//
// Variables (read once; the token is never printed and is read from a file, never from argv):
//
//	BURROW_URL                 base URL, for example http://127.0.0.1:8085; unset: every test skips
//	BURROW_TOKEN_FILE          path of the mode-600 token file; unset: every test skips
//	BURROW_CONFORMANCE_MUTATE  1: also run the mutation checks (stores one throwaway function)
//	BURROW_CONFORMANCE_QWEN    1: also run the generate check (worst case 4 qwen calls); ignored unless MUTATE is 1
//	BURROW_CONFORMANCE_STATE   path of the qwen failure marker (default: burrow-conformance-qwen.state in os.TempDir())
//	BURROW_CONFORMANCE_QWEN_RETRY  1: run the generate check although the failure marker exists
//
// Default mode is read-only: nothing is written and no model call is made (the miss lookup makes one embedder call).
// Mutation mode writes exactly one throwaway function, BurrowConformance.StoreProbe, with the same contract, vectors
// and body every run, so repeat runs reuse it and add nothing. Qwen mode starts at most one generate job for
// BurrowConformance.GenerateProbe, and none once that probe is served (a read-only GET of its key comes first). A
// run whose job ends failed writes the marker file; while it exists qwen mode refuses to POST, because the server
// starts a new job (up to 4 model calls) on every repeat POST after a failure. Burrow has no delete route, so the
// two probe functions stay in the catalog; once stored they are embedded and visible to similarity search, which
// their odd object names and the trait "conformance probe not for reuse" make an unlikely false match.
//
// No check looks a probe contract up: a lookup of a contract shaped like a stored function can reach the verifier
// and so the model. Probe state is read with GET on the probe's own key. The only lookups are the hmac contract
// (exact, no model), the permuted hmac contract (exact) and the miss contract, whose types match no stored function.
//
// The checks are plain functions of a config (checkX(t, cfg)); the live TestX functions call them with the
// environment, and TestLocalAgainstRealHandler calls them against an httptest server running the real
// server.NewHandler over a fake API, so the suite itself is tested without a live service.
package conformance
