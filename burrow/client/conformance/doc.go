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
//	BURROW_EXAMPLES_DIR        the examples directory of a checkout, where the proof root examples/bundle/screaming is
//	                           read from when the binary runs from another directory (default: ../../examples)
//	BURROW_CONFORMANCE_REQUIRE_BUNDLE  1: with a token file set, an unreadable proof root fails the bundle checks
//	                           instead of skipping them (scripts/run-conformance.sh sets it)
//
// Default mode is read-only on functions: nothing is stored and no model call is made. Lookups without vectors are
// the legacy mode (exact key only, no embedder). The gate checks make gate lookups (with vectors): each stores one
// lookup trail row, so a read-only run adds 7 trail rows (checkGateInvalid's requests are refused with 400 and add
// none); 4 of them call the embedder (the pinned and not-eligible lookups do not), and 4 run the hmac body in the
// sandbox (more if another stored function has the hmac signature and passes too, which adds a cross-check). When
// the server holds the Phase 4h proof root (examples/bundle/screaming over the library's snakecase function) the
// bundle checks add 5 more rows (checkGateBundleHit one, checkGateBundlePinned three, checkGetBundleRootHasPins one)
// and run its bundle in the sandbox; they skip with a note when the server lacks it. The checks read the proof root's
// files from BURROW_EXAMPLES_DIR; when those cannot be read they skip too, or fail when
// BURROW_CONFORMANCE_REQUIRE_BUNDLE is 1 on a live run. checkBuildBundleRoot409 is a plain POST (the
// build is refused with 409, nothing is queued), and checkStoreHelpersRejectedNoWrite sends two
// stores that must be refused with 400 before any write (an undeclared helper import and a malformed pin) and then
// requires the key to be unknown. The
// gate lookups run one at a time, below the server's limit of 2 concurrent gate lookups.
// Mutation mode writes exactly one throwaway function, BurrowConformance.StoreProbe, with the same contract, vectors
// and body every run, so repeat runs reuse it and add nothing. Qwen mode starts at most one generate job for
// BurrowConformance.GenerateProbe, and none once that probe is served (a read-only GET of its key comes first). A
// run whose job ends failed writes the marker file; while it exists qwen mode refuses to POST, because the server
// starts a new job (up to 4 model calls) on every repeat POST after a failure. Burrow has no delete route, so the
// two probe functions stay in the catalog; once stored they are embedded and visible to similarity search, which
// their odd object names and the trait "conformance probe not for reuse" make an unlikely false match.
//
// No check looks a probe contract up. Probe state is read with GET on the probe's own key. The only lookups are the
// hmac contract, the permuted hmac contract and the miss contract (whose types match no stored function) without
// vectors, and with vectors: the hmac contract with four of its own stored vectors (renamed c0 to c3; c3 is its
// first failure vector when none of the first four is one, since a contract with failures needs a failure vector),
// the same with one expected output flipped, the same pinned to the hit's bundle and to a bundle version with one
// digit changed, the hmac contract with effects ["network"] (not eligible, nothing is looked up or run) and the
// miss contract with one vector. On the live service the embedder still nominates the miss contract's nearest
// functions, so checkGateNoCandidate requires that none of them reaches the vector gate rather than an empty trail.
//
// The checks are plain functions of a config (checkX(t, cfg)); the live TestX functions call them with the
// environment, and TestLocalAgainstRealHandler and the TestConformanceLocal* functions call them against an
// httptest server running the real server.NewHandler over a fake API, so the suite itself is tested without a live
// service. The fake serves the shipped hmac example (examples/hmac body and vectors) and answers gate lookups with
// the real gate engine and the local Go runner (internal/localrun), which runs only that repository body; the gate
// checks that run a body skip when no suitable local Go toolchain is found.
package conformance
