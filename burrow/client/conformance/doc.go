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
//
// Default mode is read-only: nothing is written and no model call is made (the miss lookup makes one embedder call).
// Mutation mode writes exactly one throwaway function, BurrowConformance.StoreProbe, with the same contract, vectors
// and body every run, so repeat runs reuse it and add nothing. Qwen mode starts at most one generate job for
// BurrowConformance.GenerateProbe, and none once that probe is served. Burrow has no delete route, so the two probe
// functions stay in the catalog.
//
// The checks are plain functions of a config (checkX(t, cfg)); the live TestX functions call them with the
// environment, and TestLocalAgainstRealHandler calls them against an httptest server running the real
// server.NewHandler over a fake API, so the suite itself is tested without a live service.
package conformance
