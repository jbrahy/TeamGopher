package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/TeamGopher/burrow/catalog"
	"github.com/TeamGopher/burrow/contract"
	"github.com/TeamGopher/burrow/embed"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestRunEmbedUsage(t *testing.T) {
	for _, args := range [][]string{
		{"embed"},
		{"embed", "k", "--all"},
		{"embed", "--all", "k"},
		{"embed", "k", "j"},
		{"embed", "--bogus"},
		{"embed", ""},
	} {
		var out, errb bytes.Buffer
		if code := run(args, &out, &errb); code != 2 {
			t.Errorf("%v: exit %d", args, code)
		}
		if !strings.Contains(errb.String(), "  embed <key | --all>") || out.Len() != 0 {
			t.Errorf("%v: stdout %q stderr %q", args, out.String(), errb.String())
		}
	}
}

func TestRunEmbedBadConfigBeforeDB(t *testing.T) {
	t.Setenv("BURROW_DSN", "")
	for _, tt := range []struct{ url, model string }{
		{"ftp://10.0.0.1:1", "nomic-embed-text"},
		{"not a url", "nomic-embed-text"},
		{"http://127.0.0.1:1", "BAD MODEL"},
	} {
		t.Setenv("BURROW_EMBED_URL", tt.url)
		t.Setenv("BURROW_EMBED_MODEL", tt.model)
		for _, arg := range []string{"--all", "k"} {
			var out, errb bytes.Buffer
			if code := run([]string{"embed", arg}, &out, &errb); code != 1 {
				t.Fatalf("%v %s: exit %d", tt, arg, code)
			}
			if !strings.HasPrefix(errb.String(), "burrow: embed ") || strings.Contains(errb.String(), "BURROW_DSN") || out.Len() != 0 {
				t.Errorf("%v %s: stdout %q stderr %q", tt, arg, out.String(), errb.String())
			}
		}
	}
}

// embedServer speaks the /v1/embeddings shape with a deterministic 768-float
// vector per input and fails inputs that contain any marker in fail.
type embedServer struct {
	*httptest.Server
	calls atomic.Int32
	fail  atomic.Value
	stall atomic.Value
	// firstStall makes the first request hang until its client gives up.
	firstStall atomic.Bool
}

func newEmbedServer(t *testing.T) *embedServer {
	t.Helper()
	s := &embedServer{}
	s.fail.Store("")
	s.stall.Store("")
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := s.calls.Add(1)
		var req struct{ Input string }
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "bad request", 400)
			return
		}
		if s.firstStall.Load() && n == 1 {
			<-r.Context().Done()
			return
		}
		if m := s.fail.Load().(string); m != "" && strings.Contains(req.Input, m) {
			http.Error(w, "boom "+req.Input, 500)
			return
		}
		if m := s.stall.Load().(string); m != "" && strings.Contains(req.Input, m) {
			w.WriteHeader(200)
			w.(http.Flusher).Flush()
			select {
			case <-r.Context().Done():
			case <-time.After(10 * time.Second):
			}
			return
		}
		sum := sha256.Sum256([]byte(req.Input))
		parts := make([]string, catalog.EmbeddingDim)
		for i := range parts {
			parts[i] = fmt.Sprintf("%d", int(sum[i%32])+i%7+1)
		}
		fmt.Fprintf(w, `{"data":[{"embedding":[%s]}]}`, strings.Join(parts, ","))
	}))
	t.Cleanup(s.Close)
	return s
}

// embedEnv creates a throwaway schema and points the CLI at it. It returns
// the DSN and an admin pool, or skips without BURROW_TEST_DSN.
func embedEnv(t *testing.T) (string, *pgxpool.Pool, string) {
	t.Helper()
	dsn := os.Getenv("BURROW_TEST_DSN")
	if dsn == "" {
		t.Skip("BURROW_TEST_DSN not set")
	}
	ctx := context.Background()
	buf := make([]byte, 8)
	if _, err := rand.Read(buf); err != nil {
		t.Fatal(err)
	}
	schema := "burrow_test_" + hex.EncodeToString(buf)
	admin, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal("connect admin pool failed")
	}
	t.Cleanup(admin.Close)
	if _, err := admin.Exec(ctx, "CREATE SCHEMA "+schema+"; COMMENT ON SCHEMA "+schema+" IS 'burrow_test_created="+time.Now().UTC().Format(time.RFC3339)+"'"); err != nil {
		t.Fatal("create test schema failed")
	}
	t.Cleanup(func() {
		if _, err := admin.Exec(context.Background(), "DROP SCHEMA "+schema+" CASCADE"); err != nil {
			t.Errorf("drop test schema failed")
		}
	})
	t.Setenv("BURROW_DSN", dsn)
	t.Setenv("PGOPTIONS", "-c search_path="+schema+",public")
	return dsn, admin, schema
}

// verifyAll gives every stored function a verified go rendering, so that it
// is searchable and embeddable.
func verifyAll(t *testing.T, admin *pgxpool.Pool, schema string) {
	t.Helper()
	q := "insert into " + schema + ".renderings (intent_hash, lang, version, body, content_hash, behavior_hash, status, verified_at) " +
		"select intent_hash, 'go', 1, 'package x', repeat('a', 64), repeat('b', 64), 'verified', now() from " + schema + ".functions"
	if _, err := admin.Exec(context.Background(), q); err != nil {
		t.Fatal("insert verified renderings failed")
	}
	// A rendering is served (searchable, embeddable) only with a caller suite.
	sq := "insert into " + schema + ".test_vectors (intent_hash, vectors, source) " +
		"select intent_hash, '[]'::jsonb, 'caller' from " + schema + ".functions on conflict do nothing"
	if _, err := admin.Exec(context.Background(), sq); err != nil {
		t.Fatal("insert caller suites failed")
	}
}

func TestRunEmbedDB(t *testing.T) {
	dsn, admin, schema := embedEnv(t)
	ctx := context.Background()
	srv := newEmbedServer(t)
	t.Setenv("BURROW_EMBED_URL", srv.URL)
	t.Setenv("BURROW_EMBED_MODEL", "model-one")

	do := func(args ...string) (int, string, string) {
		var out, errb bytes.Buffer
		code := run(args, &out, &errb)
		if strings.Contains(out.String()+errb.String(), dsn) {
			t.Fatalf("%v: output contains the DSN", args)
		}
		return code, out.String(), errb.String()
	}
	count := func(model string) int {
		var n int
		q := "select count(*) from " + schema + ".functions where embedding is not null and embedding_model = $1"
		if err := admin.QueryRow(ctx, q, model).Scan(&n); err != nil {
			t.Fatal("count embedded rows failed")
		}
		return n
	}

	if code, _, e := do("migrate"); code != 0 {
		t.Fatalf("migrate: %d %q", code, e)
	}
	files := []string{"../../contract/testdata/retry_a.json", "../../contract/testdata/retry_c.json", "../../examples/hmac/contract.json"}
	for _, f := range files {
		if code, _, e := do("store", f); code != 0 {
			t.Fatalf("store %s: %d %q", f, code, e)
		}
	}
	verifyAll(t, admin, schema)
	const (
		keyA = "http/request/retry@2199fcd9ca20"
		keyH = "hmac/signature/validate@bc103e9a75b9"
	)

	code, out, errs := do("embed", "--all")
	if code != 0 || errs != "" || !strings.HasSuffix(out, "embedded 3, failed 0\n") || strings.Count(out, "embedded ") != 4 || !strings.Contains(out, "embedded "+keyA+"\n") {
		t.Fatalf("first --all: %d %q %q", code, out, errs)
	}
	if n := count("model-one"); n != 3 {
		t.Errorf("model-one rows = %d", n)
	}

	calls := srv.calls.Load()
	if code, out, errs := do("embed", "--all"); code != 0 || out != "embedded 0, failed 0\n" || errs != "" || srv.calls.Load() != calls {
		t.Errorf("second --all: %d %q %q calls %d->%d", code, out, errs, calls, srv.calls.Load())
	}

	t.Setenv("BURROW_EMBED_MODEL", "model-two")
	if code, out, _ := do("embed", "--all"); code != 0 || !strings.HasSuffix(out, "embedded 3, failed 0\n") {
		t.Errorf("model change --all: %d %q", code, out)
	}
	if count("model-one") != 0 || count("model-two") != 3 {
		t.Errorf("rows after model change: one %d two %d", count("model-one"), count("model-two"))
	}

	// One failing row: the others are still embedded, the failure is
	// reported by class only, and the exit code is 1.
	f, err := os.Open(files[2])
	if err != nil {
		t.Fatal(err)
	}
	hc, err := contract.Load(f)
	f.Close()
	if err != nil {
		t.Fatal(err)
	}
	canon, err := hc.Canonical()
	if err != nil {
		t.Fatal(err)
	}
	srv.fail.Store(canon)
	t.Setenv("BURROW_EMBED_MODEL", "model-three")
	code, out, errs = do("embed", "--all")
	if code != 1 || !strings.HasSuffix(out, "embedded 2, failed 1\n") || errs != "failed "+keyH+": embedder error\n" {
		t.Fatalf("failing --all: %d %q %q", code, out, errs)
	}
	if strings.Contains(out+errs, canon) || strings.Contains(errs, "boom") {
		t.Error("failure output quotes contract or server text")
	}
	if n := count("model-three"); n != 2 {
		t.Errorf("model-three rows = %d, want 2", n)
	}
	srv.fail.Store("")
	if code, out, _ := do("embed", "--all"); code != 0 || !strings.HasSuffix(out, "embedded 1, failed 0\n") || count("model-three") != 3 {
		t.Errorf("retry --all: %d %q", code, out)
	}

	t.Setenv("BURROW_EMBED_MODEL", "model-four")
	if code, out, e := do("embed", keyH); code != 0 || out != "embedded "+keyH+"\n" || e != "" {
		t.Errorf("embed key: %d %q %q", code, out, e)
	}
	if n := count("model-four"); n != 1 {
		t.Errorf("model-four rows = %d, want 1", n)
	}
	if code, out, e := do("embed", "hmac/signature/validate@000000000000"); code != 1 || out != "" || !strings.HasPrefix(e, "burrow: resolve key") {
		t.Errorf("unknown key: %d %q %q", code, out, e)
	}
}

const (
	testKeyA = "http/request/retry@2199fcd9ca20"
	testKeyH = "hmac/signature/validate@bc103e9a75b9"
)

// seedEmbedCLI migrates a throwaway schema, stores three contracts, points
// the CLI at a new embed server and returns the server, the hmac contract's
// canonical text and a command runner.
func seedEmbedCLI(t *testing.T) (*embedServer, string, func(args ...string) (int, string, string)) {
	t.Helper()
	dsn, admin, schema := embedEnv(t)
	srv := newEmbedServer(t)
	t.Setenv("BURROW_EMBED_URL", srv.URL)
	t.Setenv("BURROW_EMBED_MODEL", "model-one")
	do := func(args ...string) (int, string, string) {
		var out, errb bytes.Buffer
		code := run(args, &out, &errb)
		if strings.Contains(out.String()+errb.String(), dsn) {
			t.Fatalf("%v: output contains the DSN", args)
		}
		return code, out.String(), errb.String()
	}
	if code, _, e := do("migrate"); code != 0 {
		t.Fatalf("migrate: %d %q", code, e)
	}
	files := []string{"../../contract/testdata/retry_a.json", "../../contract/testdata/retry_c.json", "../../examples/hmac/contract.json"}
	for _, f := range files {
		if code, _, e := do("store", f); code != 0 {
			t.Fatalf("store %s: %d %q", f, code, e)
		}
	}
	verifyAll(t, admin, schema)
	f, err := os.Open(files[2])
	if err != nil {
		t.Fatal(err)
	}
	hc, err := contract.Load(f)
	f.Close()
	if err != nil {
		t.Fatal(err)
	}
	canon, err := hc.Canonical()
	if err != nil {
		t.Fatal(err)
	}
	return srv, canon, do
}

func TestRunEmbedKeyNeverPrintsContractText(t *testing.T) {
	srv, canon, do := seedEmbedCLI(t)
	srv.fail.Store("search_document") // every request: 500 echoing the input
	code, out, errs := do("embed", testKeyH)
	if code != 1 || out != "" || errs != "burrow: embed "+testKeyH+": embedder error\n" {
		t.Fatalf("code %d out %q err %q", code, out, errs)
	}
	for _, frag := range []string{canon, canon[len(canon)/2 : len(canon)/2+30], "boom"} {
		if strings.Contains(out+errs, frag) {
			t.Errorf("output contains %q", frag)
		}
	}
}

func TestRunEmbedAllRowTimeout(t *testing.T) {
	srv, canon, do := seedEmbedCLI(t)
	old := rowTimeout
	rowTimeout = 500 * time.Millisecond
	t.Cleanup(func() { rowTimeout = old })
	srv.stall.Store(canon)
	code, out, errs := do("embed", "--all")
	if code != 1 || !strings.HasSuffix(out, "embedded 2, failed 1\n") || errs != "failed "+testKeyH+": embedder timeout\n" {
		t.Fatalf("code %d out %q err %q", code, out, errs)
	}
	srv.stall.Store("")
	if code, out, _ := do("embed", "--all"); code != 0 || out != "embedded "+testKeyH+"\nembedded 1, failed 0\n" {
		t.Errorf("retry: %d %q", code, out)
	}
}

func TestRunEmbedAllOverallTimeout(t *testing.T) {
	srv, _, do := seedEmbedCLI(t)
	old := overallTimeout
	overallTimeout = 5 * time.Second
	t.Cleanup(func() { overallTimeout = old })
	srv.firstStall.Store(true)
	code, out, errs := do("embed", "--all")
	want := "failed " + testKeyA + ": embedder timeout\nfailed 2 remaining: timeout\n"
	if code != 1 || out != "embedded 0, failed 3\n" || errs != want {
		t.Fatalf("code %d out %q err %q", code, out, errs)
	}
}

// getCounter counts the contract loads (Store.Get) a pool issues.
type getCounter struct{ n atomic.Int32 }

func (g *getCounter) TraceQueryStart(ctx context.Context, _ *pgx.Conn, d pgx.TraceQueryStartData) context.Context {
	if strings.Contains(d.SQL, "select contract from functions") {
		g.n.Add(1)
	}
	return ctx
}

func (g *getCounter) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func TestEmbedRowsLoadsEachContractOnce(t *testing.T) {
	dsn, admin, schema := embedEnv(t)
	srv := newEmbedServer(t)
	t.Setenv("BURROW_EMBED_URL", srv.URL)
	t.Setenv("BURROW_EMBED_MODEL", "model-one")
	for _, args := range [][]string{{"migrate"}, {"store", "../../contract/testdata/retry_a.json"}, {"store", "../../contract/testdata/retry_c.json"}, {"store", "../../examples/hmac/contract.json"}} {
		var out, errb bytes.Buffer
		if code := run(args, &out, &errb); code != 0 {
			t.Fatalf("%v: %d %q", args, code, errb.String())
		}
	}
	verifyAll(t, admin, schema)
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal("parse dsn failed")
	}
	gc := &getCounter{}
	cfg.ConnConfig.Tracer = gc
	pool, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatal("connect failed")
	}
	defer pool.Close()
	st := catalog.NewStore(pool)
	e, err := embed.New(srv.URL, "model-one")
	if err != nil {
		t.Fatal(err)
	}
	hashes, err := st.NeedsEmbedding(context.Background(), e.Model())
	if err != nil || len(hashes) != 3 {
		t.Fatalf("hashes %v %v", hashes, err)
	}
	var out, errb bytes.Buffer
	done, failed := embedRows(context.Background(), st, e, hashes, &out, &errb)
	if done != 3 || failed != 0 || errb.Len() != 0 {
		t.Fatalf("done %d failed %d stderr %q", done, failed, errb.String())
	}
	if n := gc.n.Load(); n != 3 {
		t.Fatalf("%d contract loads for 3 rows, want 3", n)
	}
	if !strings.Contains(out.String(), "embedded "+testKeyH+"\n") {
		t.Fatalf("label missing from %q", out.String())
	}
}

// hangGet blocks the first contract load until its context ends.
type hangGet struct{ once sync.Once }

func (h *hangGet) TraceQueryStart(ctx context.Context, _ *pgx.Conn, d pgx.TraceQueryStartData) context.Context {
	if strings.Contains(d.SQL, "select contract from functions") {
		h.once.Do(func() { <-ctx.Done() })
	}
	return ctx
}

func (h *hangGet) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func TestEmbedRowsBoundsContractLoadByRowTimeout(t *testing.T) {
	dsn, admin, schema := embedEnv(t)
	srv := newEmbedServer(t)
	t.Setenv("BURROW_EMBED_URL", srv.URL)
	t.Setenv("BURROW_EMBED_MODEL", "model-one")
	for _, args := range [][]string{{"migrate"}, {"store", "../../contract/testdata/retry_a.json"}, {"store", "../../contract/testdata/retry_c.json"}} {
		var out, errb bytes.Buffer
		if code := run(args, &out, &errb); code != 0 {
			t.Fatalf("%v: %d %q", args, code, errb.String())
		}
	}
	verifyAll(t, admin, schema)
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal("parse dsn failed")
	}
	cfg.ConnConfig.Tracer = &hangGet{}
	pool, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatal("connect failed")
	}
	defer pool.Close()
	st := catalog.NewStore(pool)
	e, err := embed.New(srv.URL, "model-one")
	if err != nil {
		t.Fatal(err)
	}
	hashes, err := st.NeedsEmbedding(context.Background(), e.Model())
	if err != nil || len(hashes) < 2 {
		t.Fatalf("hashes %v %v", hashes, err)
	}
	old := rowTimeout
	rowTimeout = 3 * time.Second
	t.Cleanup(func() { rowTimeout = old })
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	start := time.Now()
	var out, errb bytes.Buffer
	done, failed := embedRows(ctx, st, e, hashes, &out, &errb)
	if failed != 1 || done != len(hashes)-1 || time.Since(start) > 15*time.Second {
		t.Fatalf("done %d failed %d after %s stderr %q", done, failed, time.Since(start), errb.String())
	}
}

func TestRunEmbedAllSkipsFunctionsWithoutVerifiedRendering(t *testing.T) {
	_, admin, schema := embedEnv(t)
	srv := newEmbedServer(t)
	t.Setenv("BURROW_EMBED_URL", srv.URL)
	t.Setenv("BURROW_EMBED_MODEL", "model-one")
	for _, args := range [][]string{{"migrate"}, {"store", "../../contract/testdata/retry_a.json"}} {
		var out, errb bytes.Buffer
		if code := run(args, &out, &errb); code != 0 {
			t.Fatalf("%v: %d %q", args, code, errb.String())
		}
	}
	var out, errb bytes.Buffer
	if code := run([]string{"embed", "--all"}, &out, &errb); code != 0 || out.String() != "embedded 0, failed 0\n" || srv.calls.Load() != 0 {
		t.Fatalf("unverified: %d %q %q calls %d", code, out.String(), errb.String(), srv.calls.Load())
	}
	verifyAll(t, admin, schema)
	out.Reset()
	if code := run([]string{"embed", "--all"}, &out, &errb); code != 0 || !strings.HasSuffix(out.String(), "embedded 1, failed 0\n") {
		t.Fatalf("verified: %d %q %q", code, out.String(), errb.String())
	}
}
