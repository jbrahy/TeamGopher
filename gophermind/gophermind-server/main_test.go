package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"gophermind/gophermind-lib/config"
)

func envMap(m map[string]string) func(string) string {
	return func(key string) string { return m[key] }
}

func fixedGetwd(path string) func() (string, error) {
	return func() (string, error) { return path, nil }
}

func TestParseServerConfig_FlagsOverrideEnv(t *testing.T) {
	getenv := envMap(map[string]string{
		"GOPHERMIND_PORT":         "9000",
		"GOPHERMIND_TOKEN":        "env-token",
		"GOPHERMIND_WG_INTERFACE": "wg-env",
		"GOPHERMIND_LLM_ENDPOINT": "http://env-endpoint:8000",
	})
	cfg, err := parseServerConfig([]string{
		"--port", "9100",
		"--token", "flag-token",
		"--wg-interface", "wg-flag",
		"--llm-endpoint", "http://flag-endpoint:8000",
		"--root", "/flag/root",
	}, getenv, fixedGetwd("/should/not/be/used"))
	if err != nil {
		t.Fatalf("parseServerConfig: %v", err)
	}
	want := serverConfig{Port: 9100, Token: "flag-token", WGInterface: "wg-flag", LLMEndpoint: "http://flag-endpoint:8000", Root: "/flag/root"}
	if cfg != want {
		t.Errorf("cfg = %+v, want %+v", cfg, want)
	}
}

func TestParseServerConfig_EnvVarsRespectedWithoutFlags(t *testing.T) {
	getenv := envMap(map[string]string{
		"GOPHERMIND_PORT":         "9000",
		"GOPHERMIND_TOKEN":        "env-token",
		"GOPHERMIND_WG_INTERFACE": "wg-env",
	})
	cfg, err := parseServerConfig(nil, getenv, fixedGetwd("/cwd"))
	if err != nil {
		t.Fatalf("parseServerConfig: %v", err)
	}
	want := serverConfig{Port: 9000, Token: "env-token", WGInterface: "wg-env", LLMEndpoint: "", Root: "/cwd"}
	if cfg != want {
		t.Errorf("cfg = %+v, want %+v", cfg, want)
	}
}

func TestParseServerConfig_DefaultsWithoutEnvOrFlags(t *testing.T) {
	getenv := envMap(map[string]string{"GOPHERMIND_TOKEN": "t"})
	cfg, err := parseServerConfig(nil, getenv, fixedGetwd("/cwd"))
	if err != nil {
		t.Fatalf("parseServerConfig: %v", err)
	}
	if cfg.Port != defaultPort {
		t.Errorf("Port = %d, want default %d", cfg.Port, defaultPort)
	}
	if cfg.WGInterface != "wg0" {
		t.Errorf("WGInterface = %q, want %q", cfg.WGInterface, "wg0")
	}
	if cfg.Root != "/cwd" {
		t.Errorf("Root = %q, want the getwd fallback %q", cfg.Root, "/cwd")
	}
}

func TestParseServerConfig_RefusesEmptyToken(t *testing.T) {
	_, err := parseServerConfig(nil, envMap(nil), fixedGetwd("/cwd"))
	if err == nil {
		t.Fatal("expected an error when no token is configured")
	}
	if !strings.Contains(err.Error(), "token") {
		t.Errorf("error = %v, want it to mention the missing token", err)
	}
}

func TestParseServerConfig_MalformedPortEnvFallsBackToDefault(t *testing.T) {
	getenv := envMap(map[string]string{"GOPHERMIND_PORT": "not-a-number", "GOPHERMIND_TOKEN": "t"})
	cfg, err := parseServerConfig(nil, getenv, fixedGetwd("/cwd"))
	if err != nil {
		t.Fatalf("parseServerConfig: %v", err)
	}
	if cfg.Port != defaultPort {
		t.Errorf("Port = %d, want fallback default %d for a malformed env value", cfg.Port, defaultPort)
	}
}

func TestParseServerConfig_GetwdErrorIsFatal(t *testing.T) {
	getenv := envMap(map[string]string{"GOPHERMIND_TOKEN": "t"})
	failingGetwd := func() (string, error) { return "", fmt.Errorf("boom") }
	_, err := parseServerConfig(nil, getenv, failingGetwd)
	if err == nil {
		t.Fatal("expected an error when Root is unset and getwd fails")
	}
}

func TestResolveLLMEndpoint_ExplicitWins(t *testing.T) {
	cfg := serverConfig{LLMEndpoint: "http://explicit:8000"}
	loadShared := func() (config.Config, error) {
		t.Fatal("loadShared should not be called when LLMEndpoint is already set")
		return config.Config{}, nil
	}
	got := resolveLLMEndpoint(cfg, loadShared)
	if got != "http://explicit:8000" {
		t.Errorf("got %q", got)
	}
}

func TestResolveLLMEndpoint_FallsBackToSharedConfig(t *testing.T) {
	cfg := serverConfig{}
	loadShared := func() (config.Config, error) {
		return config.Config{BaseURL: "http://shared:8000"}, nil
	}
	got := resolveLLMEndpoint(cfg, loadShared)
	if got != "http://shared:8000" {
		t.Errorf("got %q, want the shared config's BaseURL", got)
	}
}

func TestResolveLLMEndpoint_SharedConfigErrorIsNotFatal(t *testing.T) {
	cfg := serverConfig{}
	loadShared := func() (config.Config, error) { return config.Config{}, fmt.Errorf("boom") }
	got := resolveLLMEndpoint(cfg, loadShared)
	if got != "" {
		t.Errorf("got %q, want empty string on a shared-config load error", got)
	}
}

// TestRunServer_GracefulShutdown covers the acceptance criterion directly:
// when ctx is cancelled -- standing in for signal.NotifyContext's ctx.Done()
// firing on SIGINT/SIGTERM, since a unit test cannot portably deliver a real
// signal and have every OS/test-runner handle it identically -- the server
// drains and the WireGuard interface stub is closed.
func TestRunServer_GracefulShutdown(t *testing.T) {
	ln := mustListen(t)
	httpSrv := &http.Server{Handler: http.NewServeMux()}
	wg := &fakeCloser{}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(50*time.Millisecond, cancel)

	done := make(chan error, 1)
	go func() { done <- runServer(ln, httpSrv, wg, logger, ctx) }()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("runServer: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("runServer did not return after its context was cancelled")
	}
	if !wg.closed {
		t.Error("WireGuard closer was not closed on shutdown")
	}
}

// TestRunServer_ListenFailureReturnsError covers the other exit path: if
// httpSrv.Serve fails for a reason other than a graceful Shutdown (here, the
// listener is closed out from under it), runServer returns that error
// immediately rather than blocking until ctx is done.
func TestRunServer_ListenFailureReturnsError(t *testing.T) {
	ln := mustListen(t)
	ln.Close() // Serve on an already-closed listener fails immediately.

	httpSrv := &http.Server{Handler: http.NewServeMux()}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	err := runServer(ln, httpSrv, nil, logger, context.Background())
	if err == nil {
		t.Fatal("expected an error when the listener is already closed")
	}
}

// fakeCloser records whether Close was called, standing in for the
// WireGuard interface until plan 02-03 wires a real one.
type fakeCloser struct{ closed bool }

func (f *fakeCloser) Close() error {
	f.closed = true
	return nil
}

func mustListen(t *testing.T) net.Listener {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { ln.Close() })
	return ln
}

func googleEnv(extra map[string]string) func(string) string {
	m := map[string]string{
		"GOPHERMIND_TOKEN":                "env-token",
		"GOPHERMIND_GOOGLE_CLIENT_ID":     "cid",
		"GOPHERMIND_GOOGLE_CLIENT_SECRET": "csecret",
		"GOPHERMIND_SESSION_SECRET":       strings.Repeat("s", 32),
		"GOPHERMIND_PUBLIC_URL":           "https://gophermind.example",
	}
	for k, v := range extra {
		m[k] = v
	}
	return envMap(m)
}

func TestParseServerConfig_GoogleAuthOff(t *testing.T) {
	cfg, err := parseServerConfig(nil, envMap(map[string]string{"GOPHERMIND_TOKEN": "t"}), fixedGetwd("/cwd"))
	if err != nil {
		t.Fatalf("parseServerConfig: %v", err)
	}
	if cfg.Google != nil {
		t.Errorf("Google = %+v, want nil when no variable is set", cfg.Google)
	}
}

func TestParseServerConfig_GoogleAuthOn(t *testing.T) {
	cfg, err := parseServerConfig(nil, googleEnv(nil), fixedGetwd("/cwd"))
	if err != nil {
		t.Fatalf("parseServerConfig: %v", err)
	}
	g := cfg.Google
	if g == nil || g.ClientID != "cid" || g.AllowedDomain != "example.org" || g.BearerToken != "env-token" || g.PublicURL != "https://gophermind.example" {
		t.Fatalf("Google = %+v", g)
	}
	cfg, err = parseServerConfig(nil, googleEnv(map[string]string{"GOPHERMIND_ALLOWED_DOMAIN": "example.org"}), fixedGetwd("/cwd"))
	if err != nil || cfg.Google.AllowedDomain != "example.org" {
		t.Fatalf("domain override: %v %+v", err, cfg.Google)
	}
}

func TestParseServerConfig_GoogleAuthPartialRefuses(t *testing.T) {
	for _, drop := range []string{"GOPHERMIND_GOOGLE_CLIENT_ID", "GOPHERMIND_GOOGLE_CLIENT_SECRET", "GOPHERMIND_SESSION_SECRET", "GOPHERMIND_PUBLIC_URL"} {
		_, err := parseServerConfig(nil, googleEnv(map[string]string{drop: ""}), fixedGetwd("/cwd"))
		if err == nil || !strings.Contains(err.Error(), drop) {
			t.Errorf("without %s: err = %v, want it to name the variable", drop, err)
		}
		if err != nil && (strings.Contains(err.Error(), "csecret") || strings.Contains(err.Error(), "env-token")) {
			t.Errorf("error leaks a value: %v", err)
		}
	}
	_, err := parseServerConfig(nil, googleEnv(map[string]string{"GOPHERMIND_SESSION_SECRET": "short"}), fixedGetwd("/cwd"))
	if err == nil || strings.Contains(err.Error(), "short") {
		t.Errorf("short session secret: err = %v", err)
	}
}

// GOPHERMIND_WEB_USER and GOPHERMIND_WEB_PASSWORD_HASH are no longer read.
func TestParseServerConfig_WebUserVariablesAreIgnored(t *testing.T) {
	web := map[string]string{"GOPHERMIND_WEB_USER": "admin", "GOPHERMIND_WEB_PASSWORD_HASH": "pbkdf2-sha256$600000$c2FsdA$a2V5"}
	cfg, err := parseServerConfig(nil, envMap(mergeEnv(map[string]string{"GOPHERMIND_TOKEN": "t"}, web)), fixedGetwd("/cwd"))
	if err != nil || cfg.Google != nil {
		t.Fatalf("web vars alone: err=%v google=%+v, want auth off", err, cfg.Google)
	}
	cfg, err = parseServerConfig(nil, googleEnv(web), fixedGetwd("/cwd"))
	if err != nil || cfg.Google == nil || cfg.Google.ClientID != "cid" {
		t.Fatalf("with google: err=%v google=%+v", err, cfg.Google)
	}
}

func mergeEnv(a, b map[string]string) map[string]string {
	for k, v := range b {
		a[k] = v
	}
	return a
}

func TestParseServerConfig_LocalMode(t *testing.T) {
	cfg, err := parseServerConfig(nil, envMap(map[string]string{"GOPHERMIND_TOKEN": "t", "GOPHERMIND_LOCAL": "1"}), fixedGetwd("/cwd"))
	if err != nil || !cfg.Local {
		t.Fatalf("env: err=%v Local=%v, want Local true", err, cfg.Local)
	}
	cfg, err = parseServerConfig([]string{"-local"}, envMap(map[string]string{"GOPHERMIND_TOKEN": "t"}), fixedGetwd("/cwd"))
	if err != nil || !cfg.Local {
		t.Fatalf("flag: err=%v Local=%v, want Local true", err, cfg.Local)
	}
	cfg, err = parseServerConfig(nil, envMap(map[string]string{"GOPHERMIND_TOKEN": "t"}), fixedGetwd("/cwd"))
	if err != nil || cfg.Local {
		t.Fatalf("default: err=%v Local=%v, want Local false", err, cfg.Local)
	}
}

func TestParseServerConfig_LocalModeRefusesGoogleSignIn(t *testing.T) {
	_, err := parseServerConfig([]string{"-local"}, googleEnv(nil), fixedGetwd("/cwd"))
	if err == nil {
		t.Fatal("want an error: local mode and Google sign-in are mutually exclusive")
	}
}

func TestListenAddr(t *testing.T) {
	if got := listenAddr(serverConfig{Port: 8090}); got != ":8090" {
		t.Errorf("default = %q, want :8090", got)
	}
	if got := listenAddr(serverConfig{Port: 8090, Local: true}); got != "127.0.0.1:8090" {
		t.Errorf("local = %q, want 127.0.0.1:8090", got)
	}
}

func TestLocalAuth_SuppliesBearerWhenAbsent(t *testing.T) {
	var got string
	h := localAuth("tok", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Get("Authorization")
	}))
	h.ServeHTTP(nilWriter{}, mustReq(t, ""))
	if got != "Bearer tok" {
		t.Errorf("Authorization = %q, want %q", got, "Bearer tok")
	}
	h.ServeHTTP(nilWriter{}, mustReq(t, "Bearer own"))
	if got != "Bearer own" {
		t.Errorf("Authorization = %q, want the caller's own header kept", got)
	}
}

type nilWriter struct{}

func (nilWriter) Header() http.Header         { return http.Header{} }
func (nilWriter) Write(b []byte) (int, error) { return len(b), nil }
func (nilWriter) WriteHeader(int)             {}

func mustReq(t *testing.T, auth string) *http.Request {
	t.Helper()
	r, err := http.NewRequest(http.MethodGet, "http://127.0.0.1/", nil)
	if err != nil {
		t.Fatal(err)
	}
	if auth != "" {
		r.Header.Set("Authorization", auth)
	}
	return r
}

func TestLocalMeAnswersSoPagesConnectWithoutAToken(t *testing.T) {
	rec := httptest.NewRecorder()
	localMe(rec, httptest.NewRequest(http.MethodGet, "/auth/me", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("= %d, want 200", rec.Code)
	}
	var got map[string]string
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || got["email"] == "" {
		t.Fatalf("body = %q (%v), want a JSON object with an email", rec.Body, err)
	}
}

func TestParseServerConfig_BurrowEnv(t *testing.T) {
	getenv := envMap(map[string]string{
		"GOPHERMIND_TOKEN":             "t",
		"GOPHERMIND_BURROW_URL":        "http://127.0.0.1:8085",
		"GOPHERMIND_BURROW_TOKEN_FILE": "/tmp/burrow-token",
	})
	cfg, err := parseServerConfig(nil, getenv, fixedGetwd("/cwd"))
	if err != nil {
		t.Fatalf("parseServerConfig: %v", err)
	}
	if cfg.BurrowURL != "http://127.0.0.1:8085" || cfg.BurrowTokenFile != "/tmp/burrow-token" {
		t.Errorf("burrow settings = %q, %q", cfg.BurrowURL, cfg.BurrowTokenFile)
	}
}
