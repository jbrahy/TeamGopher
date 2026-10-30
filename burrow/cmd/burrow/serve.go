package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"time"

	"github.com/TeamGopher/burrow/build"
	"github.com/TeamGopher/burrow/catalog"
	"github.com/TeamGopher/burrow/embed"
	"github.com/TeamGopher/burrow/llm"
	"github.com/TeamGopher/burrow/sandbox"
	"github.com/TeamGopher/burrow/server"
	"github.com/TeamGopher/burrow/web/auth"
	"github.com/TeamGopher/burrow/web/browse"
	"github.com/TeamGopher/burrow/web/ui"
	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	defaultTokenFile = "/etc/burrow-token/token"
	defaultAddr      = "127.0.0.1:8085"
	defaultLLMURL    = "http://10.20.0.2:8082"
	defaultLLMModel  = "qwen3.6-35b-a3b"
	poolPingTimeout  = 10 * time.Second
)

// serveDeps are the effects runServe performs after validating its
// configuration, injected so tests can see that a refusal touches neither.
type serveDeps struct {
	openPool func(ctx context.Context, dsn string) (*catalog.Store, func(), error)
	// openWebPool opens the web interface's own small pool (see openWebPool), so page views never take connections
	// from the API's pool. It is called only when the web interface is configured.
	openWebPool func(ctx context.Context, dsn string) (*pgxpool.Pool, func(), error)
	listen      func(network, addr string) (net.Listener, error)
	// sweepBuilds fails the builds a crash left queued or running.
	sweepBuilds func(ctx context.Context, st *catalog.Store, origin string) (int, error)
	// builderReady, if set, sees the service's builder before it serves.
	builderReady func(*build.Builder)
	// serviceReady, if set, sees the service before it serves.
	serviceReady func(*server.Service)
}

func realServeDeps() serveDeps {
	return serveDeps{openPool: openStore, openWebPool: openWebPool, listen: net.Listen, sweepBuilds: sweepInterrupted}
}

// openStore opens and pings a pool from dsn. Errors never include the DSN.
func openStore(ctx context.Context, dsn string) (*catalog.Store, func(), error) {
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		return nil, nil, errors.New("invalid BURROW_DSN")
	}
	pctx, cancel := context.WithTimeout(ctx, poolPingTimeout)
	defer cancel()
	if err := pool.Ping(pctx); err != nil {
		pool.Close()
		return nil, nil, errors.New("database unreachable")
	}
	return catalog.NewStore(pool), pool.Close, nil
}

// sweepInterrupted marks the builds of origin that a crash left queued or
// running as failed with class interrupted.
func sweepInterrupted(ctx context.Context, st *catalog.Store, origin string) (int, error) {
	return st.FailInterruptedBuilds(ctx, origin)
}

// cacheName is the verdict cache name for a chat model: the model and the
// verifier prompt version, so a change of either starts with an empty cache.
func cacheName(model string) string { return model + "/" + llm.PromptVersion }

// lookupParts are the settings every lookup service shares, read from the
// same environment names and defaults by "burrow serve" and "burrow seed --eval".
type lookupParts struct {
	embedder *embed.Client
	chat     *llm.Chat
	name     string // verdict cache name
}

// newLookupParts builds and validates the embedder, chat client and verdict
// cache name, before any database is opened.
func newLookupParts() (lookupParts, error) {
	e, err := embed.New(envOr("BURROW_EMBED_URL", defaultEmbedURL), envOr("BURROW_EMBED_MODEL", defaultEmbedModel))
	if err != nil {
		return lookupParts{}, err
	}
	chatModel := envOr("BURROW_LLM_MODEL", defaultLLMModel)
	chat, err := llm.New(envOr("BURROW_LLM_URL", defaultLLMURL), chatModel)
	if err != nil {
		return lookupParts{}, err
	}
	name := cacheName(chatModel)
	if err := catalog.ValidateVerifierName(name); err != nil {
		return lookupParts{}, fmt.Errorf("llm model: %w", err)
	}
	return lookupParts{embedder: e, chat: chat, name: name}, nil
}

// service returns the lookup Service over store: the contract verifier, the
// verdict cache name and the cache failure log.
func (p lookupParts) service(store *catalog.Store, cacheLog func(string)) *server.Service {
	svc := server.New(store, p.embedder, llm.ContractVerifier{Chat: p.chat}, sandbox.Runner{})
	svc.CacheName = p.name
	svc.CacheLog = cacheLog
	return svc
}

// webPoolConns is the most connections the web interface may hold; the browser also admits at most this many calls
// at once, so a busy page gets a fast 503 and the API keeps its own pool.
const webPoolConns = 3

// openWebPool opens and pings the web interface's own pool from dsn. Errors never include the DSN.
func openWebPool(ctx context.Context, dsn string) (*pgxpool.Pool, func(), error) {
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return nil, nil, errors.New("invalid BURROW_DSN")
	}
	cfg.MaxConns = webPoolConns
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, nil, errors.New("invalid BURROW_DSN")
	}
	pctx, cancel := context.WithTimeout(ctx, poolPingTimeout)
	defer cancel()
	if err := pool.Ping(pctx); err != nil {
		pool.Close()
		return nil, nil, errors.New("database unreachable")
	}
	return pool, pool.Close, nil
}

// runServe handles "burrow serve" and returns the exit code. Every setting
// is validated before the database is opened or the port is bound. It blocks
// until ctx is done.
func runServe(ctx context.Context, stderr io.Writer, deps serveDeps) int {
	fail := func(err error) int {
		fmt.Fprintf(stderr, "burrow: %v\n", err)
		return 1
	}
	token, err := server.ReadToken(envOr("BURROW_TOKEN_FILE", defaultTokenFile))
	if err != nil {
		return fail(err)
	}
	addr := envOr("BURROW_ADDR", defaultAddr)
	if err := server.CheckListenAddr(addr, os.Getenv("BURROW_ALLOW_NONLOOPBACK") == "1"); err != nil {
		return fail(err)
	}
	// The web interface is on only with all of its sign-in settings; a partial set refuses to start, before any
	// database is opened.
	webCfg, webOn, err := auth.ConfigFromEnv(os.Getenv)
	if err != nil {
		return fail(err)
	}
	webLocal := os.Getenv("BURROW_WEB_LOCAL") == "1"
	if webLocal && webOn {
		return fail(errors.New("BURROW_WEB_LOCAL=1 and the Google sign-in settings are mutually exclusive"))
	}
	if webLocal && os.Getenv("BURROW_ALLOW_NONLOOPBACK") == "1" {
		return fail(errors.New("BURROW_WEB_LOCAL=1 has no sign-in and cannot be combined with BURROW_ALLOW_NONLOOPBACK=1"))
	}
	lp, err := newLookupParts()
	if err != nil {
		return fail(err)
	}
	translator, err := newTranslator()
	if err != nil {
		return fail(err)
	}
	writer, err := newWriter()
	if err != nil {
		return fail(err)
	}
	dsn := os.Getenv("BURROW_DSN")
	if dsn == "" {
		return fail(errors.New("BURROW_DSN not set"))
	}
	store, closePool, err := deps.openPool(ctx, dsn)
	if err != nil {
		return fail(err)
	}
	defer closePool()
	ln, err := deps.listen("tcp", addr)
	if err != nil {
		return fail(errors.New("cannot listen on " + addr))
	}
	// The sweep is only correct for a single instance per origin: it cannot
	// tell another live process's running build from an interrupted one. It
	// runs after the port is bound, so a second instance fails on the port
	// before it can touch the first one's builds.
	sctx, scancel := context.WithTimeout(ctx, poolPingTimeout)
	swept, err := deps.sweepBuilds(sctx, store, "http")
	scancel()
	if err != nil {
		ln.Close()
		return fail(errors.New("cannot fail interrupted builds"))
	}
	logger := log.New(stderr, "", log.LstdFlags)
	svc := lp.service(store, func(line string) { logger.Print(line) })
	svc.BuildLog = func(line string) { logger.Print(line) }
	svc.GateLog = func(line string) { logger.Print(line) }
	svc.Builder = &build.Builder{Store: store, Runner: sandbox.Runner{}, Translator: translator,
		Writer: writer, Logf: func(format string, args ...any) { logger.Printf(format, args...) }}
	if deps.builderReady != nil {
		deps.builderReady(svc.Builder)
	}
	if deps.serviceReady != nil {
		deps.serviceReady(svc)
	}
	if swept > 0 {
		logger.Printf("failed %d interrupted builds", swept)
	}
	bctx, stopBuilds := context.WithCancel(ctx)
	svc.StartBuilds(bctx)
	defer func() {
		stopBuilds()
		svc.WaitBuilds()
	}()
	h := server.NewHandler(svc, token, logger)
	var webNote string
	if webLocal {
		// No-login mode for a laptop: the read-only pages straight on the loopback listener, Host-checked.
		webPool, closeWeb, err := deps.openWebPool(ctx, dsn)
		if err != nil {
			ln.Close()
			return fail(err)
		}
		defer closeWeb()
		pages, err := ui.New(ui.Config{Browser: browse.New(webPool), Logger: logger})
		if err != nil {
			ln.Close()
			return fail(err)
		}
		h = ui.Mount(h, auth.LocalOnly(pages), logger)
		webNote = "burrow serve: web interface on without sign-in (BURROW_WEB_LOCAL=1), loopback only\n"
	}
	if webOn {
		// Web paths go to the sign-in and the read-only pages on the same listener; every other path, all of /v1
		// and /healthz included, goes to the API handler untouched.
		authn, err := auth.New(webCfg, auth.Options{Logger: logger})
		if err != nil {
			ln.Close()
			return fail(err)
		}
		webPool, closeWeb, err := deps.openWebPool(ctx, dsn)
		if err != nil {
			ln.Close()
			return fail(err)
		}
		defer closeWeb()
		pages, err := ui.New(ui.Config{Browser: browse.New(webPool), Logger: logger, Email: auth.Email})
		if err != nil {
			ln.Close()
			return fail(err)
		}
		h = ui.Mount(h, authn.Handler(pages), logger)
		webNote = "burrow serve: web interface on at " + webCfg.PublicURL + "\n"
	}
	fmt.Fprintf(stderr, "burrow serve: listening on %s\n", ln.Addr())
	if webNote != "" {
		fmt.Fprint(stderr, webNote)
	}
	err = server.Serve(ctx, ln, h, logger)
	// After the shutdown grace period a run may still hold a container; podman
	// runs in its own process group, so it would outlive this process.
	sandbox.KillActive()
	if err != nil {
		return fail(err)
	}
	return 0
}
