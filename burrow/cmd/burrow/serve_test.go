package main

import (
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/TeamGopher/burrow/catalog"
	"github.com/TeamGopher/burrow/llm"
)

const serveToken = "0123456789abcdef0123456789abcdef0123456789"

type serveProbe struct {
	pool, listen int
	ln           net.Listener
}

func (p *serveProbe) deps() serveDeps {
	return serveDeps{
		openPool: func(context.Context, string) (*catalog.Store, func(), error) {
			p.pool++
			return catalog.NewStore(nil), func() {}, nil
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
