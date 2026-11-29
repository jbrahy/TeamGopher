// Command gophermind-server is the standalone server binary for the
// gophermind-osx project (.planning/ROADMAP.md Phase 2): it imports
// gophermind-lib and serves every HTTP endpoint gophermind-osx needs
// (session CRUD, SSE streaming, approvals, models, skills, pipeline, run)
// via serve.NewMux's Deps contract (see server.go's buildDeps). WireGuard
// peer registration is not yet wired -- that's plan 02-03.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"gophermind/gophermind-lib/config"
	"gophermind/gophermind-lib/serve"
)

// defaultPort matches gophermind-lib/serve's usual local dev port choice
// elsewhere in the codebase, kept distinct from the CLI's own webhook usage.
const defaultPort = 8090

// shutdownTimeout bounds how long graceful shutdown waits for in-flight
// requests to drain and the WireGuard interface to close before giving up.
const shutdownTimeout = 10 * time.Second

// serverConfig holds gophermind-server's own settings. Kept separate from
// gophermind-lib/config.Config (the CLI's shared provider/session settings):
// port, bearer token, and WG interface name are server-only concerns that
// don't belong on a struct also used by the desktop app and CLI.
type serverConfig struct {
	Port        int
	Token       string
	WGInterface string
	LLMEndpoint string
	Root        string
	// WGListenPort overrides the WireGuard server's UDP listen port. Zero
	// (the only value any real invocation ever sets -- there's no flag for
	// this) means "use wireguard.DefaultListenPort," which is fine in
	// production: one gophermind-server instance per machine has no port
	// to collide with. Tests that start more than one wireguard.Server in
	// the same process (or concurrently with other packages' WG tests) set
	// this explicitly to a free port instead -- see wireguard_test.go and
	// server_integration_test.go.
	WGListenPort uint16
	// Google, when non-nil, puts the whole mux behind a Google sign-in (see
	// googleAuthFromEnv). Nil keeps the bearer-only behaviour.
	Google *serve.GoogleAuth
	// Local (GOPHERMIND_LOCAL=1 or -local) is for a developer's own machine:
	// the server binds 127.0.0.1 only and supplies the bearer token to any
	// request that carries no Authorization header, so a browser needs no
	// sign-in. Refused together with Google sign-in.
	Local bool
	// BriefsDir turns on the browser brief routes (GOPHERMIND_BRIEFS_DIR).
	// BriefCmd is the space-separated launcher prefix put before every
	// gophermind invocation (GOPHERMIND_BRIEF_CMD, for example
	// "sudo -n -u gophermind /usr/local/bin/gophermind"); empty runs gophermind
	// directly. BriefKillCmd is the prefix for signalling a run's process
	// group (GOPHERMIND_BRIEF_KILL_CMD, for example "sudo -n -u gophermind /bin/kill").
	BriefsDir string
	ReposDir  string // GOPHERMIND_REPOS_DIR: one repo per uploaded run
	// HarnessBriefs is GOPHERMIND_HARNESS_BRIEFS: the example briefs the
	// harness page runs until each has passed.
	HarnessBriefs string
	BriefCmd      string
	BriefKillCmd  string
	// BurrowURL and BurrowTokenFile (GOPHERMIND_BURROW_URL,
	// GOPHERMIND_BURROW_TOKEN_FILE) give the chat the burrow_lookup tool.
	BurrowURL       string
	BurrowTokenFile string
}

// parseServerConfig parses flags against args (typically os.Args[1:]), using
// getenv to resolve each flag's env-var default (typically os.Getenv) so
// GOPHERMIND_PORT/GOPHERMIND_TOKEN/GOPHERMIND_WG_INTERFACE/
// GOPHERMIND_LLM_ENDPOINT/GOPHERMIND_ROOT are respected without an explicit
// flag. A flag passed on the command line always overrides its env var.
// Returns an error if Token is empty either way: an unauthenticated
// task-running server must never start (mirrors gophermind-lib/serve's own
// webhook.serveToken check). Root defaults to getwd (typically the caller's
// cwd) when neither the flag nor GOPHERMIND_ROOT is set -- getwd is a
// parameter rather than a direct os.Getwd() call so tests can inject a
// fixed value instead of depending on the test process's actual cwd.
func parseServerConfig(args []string, getenv func(string) string, getwd func() (string, error)) (serverConfig, error) {
	fs := flag.NewFlagSet("gophermind-server", flag.ContinueOnError)
	port := fs.Int("port", intEnvOr(getenv, "GOPHERMIND_PORT", defaultPort), "HTTP listen port")
	token := fs.String("token", getenv("GOPHERMIND_TOKEN"), "bearer token required on every task-running route")
	wgIface := fs.String("wg-interface", strEnvOr(getenv, "GOPHERMIND_WG_INTERFACE", "wg0"), "WireGuard interface name")
	llmEndpoint := fs.String("llm-endpoint", getenv("GOPHERMIND_LLM_ENDPOINT"), "LLM endpoint base URL (falls back to the shared config's GOPHERMIND_BASE_URL when unset)")
	root := fs.String("root", getenv("GOPHERMIND_ROOT"), "workspace root for file/shell tools and the pipeline view (default: cwd)")
	local := fs.Bool("local", getenv("GOPHERMIND_LOCAL") == "1", "dev mode: bind 127.0.0.1 only and skip login in the browser")
	if err := fs.Parse(args); err != nil {
		return serverConfig{}, err
	}

	cfg := serverConfig{Port: *port, Token: *token, WGInterface: *wgIface, LLMEndpoint: *llmEndpoint, Root: *root, Local: *local}
	if cfg.Token == "" {
		return serverConfig{}, fmt.Errorf("refusing to start without a bearer token: set --token or GOPHERMIND_TOKEN")
	}
	if cfg.Root == "" {
		wd, err := getwd()
		if err != nil {
			return serverConfig{}, fmt.Errorf("determine working directory: %w", err)
		}
		cfg.Root = wd
	}
	google, err := googleAuthFromEnv(getenv, cfg.Token)
	if err != nil {
		return serverConfig{}, err
	}
	cfg.Google = google
	if cfg.Local && cfg.Google != nil {
		return serverConfig{}, fmt.Errorf("local mode and Google sign-in are mutually exclusive: unset GOPHERMIND_LOCAL or the GOPHERMIND_GOOGLE_* variables")
	}
	cfg.BriefsDir = getenv("GOPHERMIND_BRIEFS_DIR")
	cfg.ReposDir = getenv("GOPHERMIND_REPOS_DIR")
	cfg.HarnessBriefs = getenv("GOPHERMIND_HARNESS_BRIEFS")
	cfg.BriefCmd = getenv("GOPHERMIND_BRIEF_CMD")
	cfg.BriefKillCmd = getenv("GOPHERMIND_BRIEF_KILL_CMD")
	cfg.BurrowURL = getenv("GOPHERMIND_BURROW_URL")
	cfg.BurrowTokenFile = getenv("GOPHERMIND_BURROW_TOKEN_FILE")
	return cfg, nil
}

// googleAuthFromEnv builds the Google sign-in config from
// GOPHERMIND_GOOGLE_CLIENT_ID, GOPHERMIND_GOOGLE_CLIENT_SECRET,
// GOPHERMIND_SESSION_SECRET, GOPHERMIND_PUBLIC_URL and
// GOPHERMIND_ALLOWED_DOMAIN (default example.org). None of the first four set
// returns nil (sign-in off); some set is an error that names what is missing,
// never a value, so a half-configured server does not start open.
func googleAuthFromEnv(getenv func(string) string, token string) (*serve.GoogleAuth, error) {
	g := &serve.GoogleAuth{
		ClientID:      getenv("GOPHERMIND_GOOGLE_CLIENT_ID"),
		ClientSecret:  getenv("GOPHERMIND_GOOGLE_CLIENT_SECRET"),
		SessionSecret: getenv("GOPHERMIND_SESSION_SECRET"),
		PublicURL:     getenv("GOPHERMIND_PUBLIC_URL"),
		AllowedDomain: strEnvOr(getenv, "GOPHERMIND_ALLOWED_DOMAIN", "example.org"),
		BearerToken:   token,
	}
	if g.ClientID == "" && g.ClientSecret == "" && g.SessionSecret == "" && g.PublicURL == "" {
		return nil, nil
	}
	if err := g.Validate(); err != nil {
		return nil, err
	}
	return g, nil
}

// listenAddr is every interface on cfg.Port, or loopback only in local mode.
func listenAddr(cfg serverConfig) string {
	if cfg.Local {
		return fmt.Sprintf("127.0.0.1:%d", cfg.Port)
	}
	return fmt.Sprintf(":%d", cfg.Port)
}

// localAuth gives a request with no Authorization header the server's own
// bearer token. Only safe because local mode binds loopback.
func localAuth(token string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "" {
			r.Header.Set("Authorization", "Bearer "+token)
		}
		next.ServeHTTP(w, r)
	})
}

// localMe answers GET /auth/me in local mode as a signed-in session, so the
// pages connect without asking for a token.
func localMe(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = io.WriteString(w, `{"email":"local (no sign-in)"}`+"\n")
}

func intEnvOr(getenv func(string) string, key string, fallback int) int {
	v := getenv(key)
	if v == "" {
		return fallback
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return fallback
	}
	return n
}

func strEnvOr(getenv func(string) string, key, fallback string) string {
	if v := getenv(key); v != "" {
		return v
	}
	return fallback
}

// resolveLLMEndpoint returns cfg.LLMEndpoint when set; otherwise it falls
// back to the shared gophermind-lib/config loader's BaseURL (GOPHERMIND_BASE_URL
// plus .env), so operators who already configure the CLI/desktop don't need a
// separate server-only endpoint setting. loadShared's error is not fatal here
// -- an endpoint-less server can still serve health/ready/metrics -- so a
// failure just leaves LLMEndpoint empty rather than aborting startup.
func resolveLLMEndpoint(cfg serverConfig, loadShared func() (config.Config, error)) string {
	if cfg.LLMEndpoint != "" {
		return cfg.LLMEndpoint
	}
	shared, err := loadShared()
	if err != nil {
		return ""
	}
	return shared.BaseURL
}

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	if err := run(logger); err != nil {
		logger.Error("gophermind-server", "error", err)
		os.Exit(1)
	}
}

func run(logger *slog.Logger) error {
	cfg, err := parseServerConfig(os.Args[1:], os.Getenv, os.Getwd)
	if err != nil {
		return err
	}
	cfg.LLMEndpoint = resolveLLMEndpoint(cfg, config.Load)

	ln, err := net.Listen("tcp", listenAddr(cfg))
	if err != nil {
		return fmt.Errorf("listen on port %d: %w", cfg.Port, err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	return runWithConfig(cfg, ln, logger, ctx)
}

// runWithConfig is run's testable core: everything after config
// resolution/listener binding/signal-handler installation, none of which
// (os.Args, a real port bind, a real signal handler) belongs in a unit
// test. Takes cfg, ln, and ctx as parameters -- rather than resolving them
// itself -- for exactly that reason, the same pattern parseServerConfig's
// injected getenv/getwd and runServer's injected ln/ctx already use.
func runWithConfig(cfg serverConfig, ln net.Listener, logger *slog.Logger, ctx context.Context) error {
	logger.Info("starting", "port", cfg.Port, "wg_interface", cfg.WGInterface, "llm_endpoint_configured", cfg.LLMEndpoint != "", "root", cfg.Root)

	svcDeps, err := buildDeps(cfg, cfg.Root, logger)
	if err != nil {
		return fmt.Errorf("build deps: %w", err)
	}
	mux, err := serve.NewMux(svcDeps, briefOptions(cfg, serve.Options{Token: cfg.Token, Google: cfg.Google, Local: cfg.Local, BriefLogger: logger}))
	if err != nil {
		return fmt.Errorf("build mux: %w", err)
	}

	// wgCloser stays nil (WireGuard disabled) when cfg.WGInterface is empty;
	// startWireGuard logs that and returns a nil Server/tracker too, so the
	// /wg/register route below is simply never registered.
	wg, tracker, err := startWireGuard(cfg, logger)
	if err != nil {
		return fmt.Errorf("start wireguard: %w", err)
	}
	var wgCloser io.Closer
	if wg != nil {
		wgCloser = wg
		mux.Handle("POST /wg/register", wgRegisterHandler(tracker, stubTokenValidator, logger))
		go tracker.runSweeper(ctx, peerSweepInterval)
	}
	var handler http.Handler = mux
	if cfg.Google != nil {
		handler = cfg.Google.Middleware(mux)
	} else if cfg.Local {
		mux.HandleFunc("GET /auth/me", localMe)
		handler = localAuth(cfg.Token, mux)
	}
	httpSrv := &http.Server{Handler: handler}

	return runServer(ln, httpSrv, wgCloser, logger, ctx)
}

// runServer serves httpSrv on ln and blocks until ctx is done (in
// production, signal.NotifyContext firing on SIGINT/SIGTERM; tests inject a
// context they control instead of delivering a real OS signal) or httpSrv
// fails to start, then drains the server and closes wgCloser -- the
// WireGuard interface, nil until plan 02-03 -- within shutdownTimeout. ln
// and ctx are parameters (rather than runServer binding its own port and
// installing its own signal handler) specifically so tests can exercise
// both the graceful-shutdown and listen-failure paths without binding a
// fixed port or depending on the test process receiving a real signal.
func runServer(ln net.Listener, httpSrv *http.Server, wgCloser io.Closer, logger *slog.Logger, ctx context.Context) error {
	serveErr := make(chan error, 1)
	go func() {
		err := httpSrv.Serve(ln)
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			serveErr <- err
			return
		}
		serveErr <- nil
	}()

	select {
	case err := <-serveErr:
		return err
	case <-ctx.Done():
	}

	logger.Info("shutting down")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()
	err := httpSrv.Shutdown(shutdownCtx)

	if wgCloser != nil {
		if cerr := wgCloser.Close(); cerr != nil && err == nil {
			err = cerr
		}
	}
	return err
}
