package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/TeamGopher/burrow/build"
	"github.com/TeamGopher/burrow/catalog"
	"github.com/TeamGopher/burrow/generate"
	"github.com/TeamGopher/burrow/llm"
	"github.com/TeamGopher/burrow/server"
	"github.com/jackc/pgx/v5/pgxpool"
)

const serveToken = "0123456789abcdef0123456789abcdef0123456789"

type serveProbe struct {
	pool, listen, sweeps int
	sweepOrigin          string
	listenedAtSweep      int
	ln                   net.Listener
}

func (p *serveProbe) deps() serveDeps {
	return serveDeps{
		openPool: func(context.Context, string) (*catalog.Store, func(), error) {
			p.pool++
			return catalog.NewStore(nil), func() {}, nil
		},
		sweepBuilds: func(_ context.Context, _ *catalog.Store, origin string) (int, error) {
			p.sweeps++
			p.sweepOrigin = origin
			p.listenedAtSweep = p.listen
			return 0, nil
		},
		listen: func(network, addr string) (net.Listener, error) {
			p.listen++
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			p.ln = ln
			return ln, err
		},
	}
}

func serveEnv(t *testing.T) string {
	t.Helper()
	tok := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tok, []byte(serveToken+"\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	t.Setenv("BURROW_TOKEN_FILE", tok)
	t.Setenv("BURROW_ADDR", "127.0.0.1:8085")
	t.Setenv("BURROW_ALLOW_NONLOOPBACK", "")
	t.Setenv("BURROW_DSN", "postgres://user:dsn-secret-xyz@db.example/burrow")
	t.Setenv("BURROW_EMBED_URL", "http://127.0.0.1:1")
	t.Setenv("BURROW_EMBED_MODEL", "nomic-embed-text")
	t.Setenv("BURROW_LLM_URL", "http://127.0.0.1:2")
	t.Setenv("BURROW_LLM_MODEL", "qwen3.6-35b-a3b")
	return tok
}

func TestServeRefusals(t *testing.T) {
	dir := t.TempDir()
	mk := func(name, content string, mode os.FileMode) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(content), mode); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(p, mode); err != nil {
			t.Fatal(err)
		}
		return p
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(mk("real", serveToken, 0o600), link); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name string
		set  map[string]string
		want string
	}{
		{"missing token", map[string]string{"BURROW_TOKEN_FILE": filepath.Join(dir, "nope")}, "token file"},
		{"empty token", map[string]string{"BURROW_TOKEN_FILE": mk("empty", "\n", 0o600)}, "empty"},
		{"short token", map[string]string{"BURROW_TOKEN_FILE": mk("short", "abc", 0o600)}, "at least 32"},
		{"world readable", map[string]string{"BURROW_TOKEN_FILE": mk("world", serveToken, 0o644)}, "other users"},
		{"symlink", map[string]string{"BURROW_TOKEN_FILE": link}, "symlink"},
		{"non-loopback", map[string]string{"BURROW_ADDR": "0.0.0.0:8085"}, "loopback"},
		{"hostname", map[string]string{"BURROW_ADDR": "localhost:8085"}, "loopback"},
		{"bad port", map[string]string{"BURROW_ADDR": "127.0.0.1:http"}, "port"},
		{"no port", map[string]string{"BURROW_ADDR": "127.0.0.1"}, "host:port"},
		{"bad embed url", map[string]string{"BURROW_EMBED_URL": "ftp://x"}, "embed url"},
		{"bad embed model", map[string]string{"BURROW_EMBED_MODEL": "bad model"}, "embed model"},
		{"bad llm url", map[string]string{"BURROW_LLM_URL": "nothing"}, "llm url"},
		{"bad llm model", map[string]string{"BURROW_LLM_MODEL": "bad model"}, "llm model"},
		{"uppercase llm model", map[string]string{"BURROW_LLM_MODEL": "Qwen"}, "llm model"},
		{"no dsn", map[string]string{"BURROW_DSN": ""}, "BURROW_DSN not set"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			serveEnv(t)
			for k, v := range tc.set {
				t.Setenv(k, v)
			}
			var p serveProbe
			var errb bytes.Buffer
			code := runServe(context.Background(), &errb, p.deps())
			if code != 1 {
				t.Fatalf("exit %d, stderr %q", code, errb.String())
			}
			if !strings.HasPrefix(errb.String(), "burrow: ") || !strings.Contains(errb.String(), tc.want) {
				t.Fatalf("stderr %q, want %q", errb.String(), tc.want)
			}
			if p.pool != 0 || p.listen != 0 {
				t.Fatalf("pool opened %d times, listener bound %d times before refusing", p.pool, p.listen)
			}
			for _, bad := range []string{serveToken, "dsn-secret-xyz"} {
				if strings.Contains(errb.String(), bad) {
					t.Fatalf("stderr leaks %q", bad)
				}
			}
		})
	}
}

func TestServeNonLoopbackOverride(t *testing.T) {
	serveEnv(t)
	t.Setenv("BURROW_ADDR", "0.0.0.0:8085")
	t.Setenv("BURROW_ALLOW_NONLOOPBACK", "1")
	var p serveProbe
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var errb bytes.Buffer
	if code := runServe(ctx, &errb, p.deps()); code != 0 {
		t.Fatalf("exit %d: %s", code, errb.String())
	}
	if p.listen != 1 {
		t.Fatal("listener not bound")
	}
}

func TestServeRunsAndStops(t *testing.T) {
	serveEnv(t)
	var p serveProbe
	ctx, cancel := context.WithCancel(context.Background())
	var errb syncBuffer
	done := make(chan int, 1)
	go func() { done <- runServe(ctx, &errb, p.deps()) }()
	var addr string
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if s := errb.String(); strings.Contains(s, "burrow serve: listening on ") {
			addr = strings.TrimSpace(strings.TrimPrefix(strings.SplitN(s, "\n", 2)[0], "burrow serve: listening on "))
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if addr == "" {
		t.Fatalf("no startup line: %q", errb.String())
	}
	resp, err := http.Get("http://" + addr + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || !strings.Contains(string(b), `"ok"`) {
		t.Fatalf("healthz %d %s", resp.StatusCode, b)
	}
	resp, err = http.Post("http://"+addr+"/v1/lookup", "application/json", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 401 {
		t.Fatalf("unauthenticated lookup: %d", resp.StatusCode)
	}
	cancel()
	select {
	case code := <-done:
		if code != 0 {
			t.Fatalf("exit %d: %s", code, errb.String())
		}
	case <-time.After(5 * time.Second):
		t.Fatal("did not stop")
	}
	for _, bad := range []string{serveToken, "dsn-secret-xyz"} {
		if strings.Contains(errb.String(), bad) {
			t.Fatalf("output leaks %q", bad)
		}
	}
}

func TestServeSweepsOnceBeforeServing(t *testing.T) {
	serveEnv(t)
	var p serveProbe
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var errb bytes.Buffer
	if code := runServe(ctx, &errb, p.deps()); code != 0 {
		t.Fatalf("exit %d: %s", code, errb.String())
	}
	if p.sweeps != 1 || p.sweepOrigin != "http" || p.listenedAtSweep != 1 {
		t.Fatalf("sweeps %d origin %q listened %d", p.sweeps, p.sweepOrigin, p.listenedAtSweep)
	}

	// a refusal before the database is opened sweeps nothing
	serveEnv(t)
	t.Setenv("BURROW_ADDR", "0.0.0.0:8085")
	p = serveProbe{}
	if code := runServe(ctx, &errb, p.deps()); code != 1 || p.sweeps != 0 {
		t.Fatalf("refusal: exit %d sweeps %d", code, p.sweeps)
	}
}

func TestServeSweepFailureRefuses(t *testing.T) {
	serveEnv(t)
	var p serveProbe
	deps := p.deps()
	deps.sweepBuilds = func(context.Context, *catalog.Store, string) (int, error) {
		return 0, errors.New("dsn-secret-xyz leaked")
	}
	var errb bytes.Buffer
	if code := runServe(context.Background(), &errb, deps); code != 1 {
		t.Fatalf("exit %d: %s", code, errb.String())
	}
	if !strings.Contains(errb.String(), "interrupted builds") || strings.Contains(errb.String(), "dsn-secret-xyz") {
		t.Fatalf("stderr %q", errb.String())
	}
}

func TestServeSweepsInterrupted(t *testing.T) {
	dsn := os.Getenv("BURROW_TEST_DSN")
	if dsn == "" {
		t.Skip("BURROW_TEST_DSN not set")
	}
	serveEnv(t)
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
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal("parse dsn failed")
	}
	cfg.ConnConfig.RuntimeParams["search_path"] = schema + ",public"
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal("connect test pool failed")
	}
	t.Cleanup(pool.Close)
	if err := catalog.Migrate(ctx, pool); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	st := catalog.NewStore(pool)
	c, err := loadContract("../../examples/hmac/contract.json")
	if err != nil {
		t.Fatal(err)
	}
	key, _, err := st.Put(ctx, c)
	if err != nil {
		t.Fatal(err)
	}
	mk := func(origin string, start bool) string {
		id, err := st.CreateBuild(ctx, key.Hash, "python", origin, "t")
		if err != nil {
			t.Fatal(err)
		}
		if start {
			if err := st.StartBuild(ctx, id, 1); err != nil {
				t.Fatal(err)
			}
		}
		return id
	}
	queued, running, cli := mk("http", false), mk("http", true), mk("cli", true)

	var p serveProbe
	deps := p.deps()
	deps.openPool = func(context.Context, string) (*catalog.Store, func(), error) { return st, func() {}, nil }
	deps.sweepBuilds = sweepInterrupted
	rctx, cancel := context.WithCancel(ctx)
	var errb syncBuffer
	done := make(chan int, 1)
	go func() { done <- runServe(rctx, &errb, deps) }()
	deadline := time.Now().Add(60 * time.Second)
	for !strings.Contains(errb.String(), "listening on") && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	cancel()
	if code := <-done; code != 0 {
		t.Fatalf("exit %d: %s", code, errb.String())
	}
	for _, id := range []string{queued, running} {
		if b, err := st.GetBuild(ctx, id); err != nil || b.Status != "failed" || b.ErrorClass != "interrupted" {
			t.Fatalf("%s: %+v %v", id, b, err)
		}
	}
	if b, _ := st.GetBuild(ctx, cli); b.Status != "running" {
		t.Fatalf("cli build touched: %+v", b)
	}
	if !strings.Contains(errb.String(), "failed 2 interrupted builds") {
		t.Fatalf("stderr %q", errb.String())
	}
}

func TestServeUsage(t *testing.T) {
	var out, errb bytes.Buffer
	if code := run([]string{"serve", "extra"}, &out, &errb); code != 2 {
		t.Fatalf("exit %d", code)
	}
	if !strings.Contains(errb.String(), "  serve\n") && !strings.Contains(errb.String(), "  serve") {
		t.Fatalf("usage %q", errb.String())
	}
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func TestDefaultTokenFile(t *testing.T) {
	if defaultTokenFile != "/etc/burrow-token/token" {
		t.Fatalf("defaultTokenFile = %q", defaultTokenFile)
	}
}

func TestCacheName(t *testing.T) {
	if got, want := cacheName(defaultLLMModel), defaultLLMModel+"/"+llm.PromptVersion; got != want {
		t.Fatalf("got %q want %q", got, want)
	}
	if got := cacheName("qwen3.6-35b-a3b"); got != "qwen3.6-35b-a3b/p4" {
		t.Fatalf("got %q", got)
	}
}

func TestServeWiresWriter(t *testing.T) {
	serveEnv(t)
	t.Setenv("BURROW_LLM_MODEL", "wired-model")
	var p serveProbe
	deps := p.deps()
	var got *build.Builder
	deps.builderReady = func(b *build.Builder) { got = b }
	ctx, cancel := context.WithCancel(context.Background())
	var errb syncBuffer
	done := make(chan int, 1)
	go func() { done <- runServe(ctx, &errb, deps) }()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && !strings.Contains(errb.String(), "listening on") {
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	if code := <-done; code != 0 {
		t.Fatalf("exit %d: %s", code, errb.String())
	}
	if got == nil || got.Writer == nil || got.Writer.Name() != "wired-model/"+generate.PromptVersion {
		t.Fatalf("writer not wired: %+v", got)
	}

	// a bad model address refuses before the database or the port
	t.Setenv("BURROW_LLM_URL", "nothing")
	var q serveProbe
	var eb syncBuffer
	if code := runServe(context.Background(), &eb, q.deps()); code != 1 || q.pool != 0 || q.listen != 0 {
		t.Fatalf("exit %d pool %d listen %d", code, q.pool, q.listen)
	}
}

// gateLineRE is the plan's one line per gate lookup (Task 6), after the logger's date and time.
var (
	gateLineRE       = regexp.MustCompile(`^gate id=[0-9a-f]{16} result=(hit|miss) reason=\S* candidates=\d runs=\d ms=\d+$`)
	gateFailedLineRE = regexp.MustCompile(`^gate id=[0-9a-f]{16} trail_failed$`)
	logPrefixRE      = regexp.MustCompile(`^\d{4}/\d{2}/\d{2} \d{2}:\d{2}:\d{2} `)
)

// gateLines returns the gate log lines of out without the logger's date and time.
func gateLines(out string) []string {
	var lines []string
	for _, l := range strings.Split(out, "\n") {
		if p := logPrefixRE.FindString(l); p != "" && strings.HasPrefix(l[len(p):], "gate ") {
			lines = append(lines, l[len(p):])
		}
	}
	return lines
}

// serve sets GateLog on its service to the serve logger: a gate lookup writes exactly the plan's line and a trail
// that cannot be stored writes exactly "gate id=<id> trail_failed", with no contract or vector values.
func TestServeWiresGateLog(t *testing.T) {
	st, pool := newCmdStorePool(t)
	serveEnv(t)
	var p serveProbe
	deps := p.deps()
	deps.openPool = func(context.Context, string) (*catalog.Store, func(), error) { return st, func() {}, nil }
	var svc *server.Service
	deps.serviceReady = func(s *server.Service) { svc = s }
	ctx, cancel := context.WithCancel(context.Background())
	var errb syncBuffer
	done := make(chan int, 1)
	go func() { done <- runServe(ctx, &errb, deps) }()
	var addr string
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && addr == "" {
		if s := errb.String(); strings.Contains(s, "burrow serve: listening on ") {
			addr = strings.TrimSpace(strings.TrimPrefix(strings.SplitN(s, "\n", 2)[0], "burrow serve: listening on "))
		}
		time.Sleep(10 * time.Millisecond)
	}
	if addr == "" {
		cancel()
		<-done
		t.Fatalf("no startup line: %q", errb.String())
	}
	if svc == nil || svc.GateLog == nil {
		cancel()
		<-done
		t.Fatal("serve's service has no GateLog")
	}
	// a pin that names nothing: no embedder call, a no_candidate miss whose trail is stored
	body := `{"contract":` + wordsContract + `,"vectors":` + wordsVectors + `,"burrow":"text/words/count@` +
		strings.Repeat("0", 64) + `","pin":"bv1-` + strings.Repeat("0", 64) + `"}`
	post := func() (int, string) {
		req, _ := http.NewRequest("POST", "http://"+addr+"/v1/lookup", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+serveToken)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode, resp.Header.Get("X-Request-Id")
	}
	code1, id1 := post()
	if _, err := pool.Exec(context.Background(), `drop table lookup_trails cascade`); err != nil {
		t.Fatal(err)
	}
	code2, id2 := post()
	cancel()
	if code := <-done; code != 0 {
		t.Fatalf("exit %d: %s", code, errb.String())
	}
	if code1 != 200 || code2 != 500 {
		t.Fatalf("status %d then %d", code1, code2)
	}
	lines := gateLines(errb.String())
	if len(lines) != 2 || !gateLineRE.MatchString(lines[0]) || !gateFailedLineRE.MatchString(lines[1]) {
		t.Fatalf("gate lines %q in\n%s", lines, errb.String())
	}
	if !strings.HasPrefix(lines[0], "gate id="+id1+" result=miss reason=no_candidate ") || lines[1] != "gate id="+id2+" trail_failed" {
		t.Fatalf("lines %q, request ids %s %s", lines, id1, id2)
	}
	for _, bad := range []string{"two words", "Words", "words", serveToken, "dsn-secret-xyz"} {
		if strings.Contains(errb.String(), bad) {
			t.Fatalf("log carries %q:\n%s", bad, errb.String())
		}
	}
}
