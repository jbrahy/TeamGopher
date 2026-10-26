// Command burrow derives intent keys from language-neutral function contracts.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"regexp"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/TeamGopher/burrow/catalog"
	"github.com/TeamGopher/burrow/contract"
	"github.com/TeamGopher/burrow/gate"
	"github.com/TeamGopher/burrow/plugin/langs"
	"github.com/TeamGopher/burrow/sandbox"
	"github.com/TeamGopher/burrow/server"
	"github.com/TeamGopher/burrow/vector"
	"github.com/TeamGopher/burrow/verify"
	"github.com/jackc/pgx/v5/pgxpool"
)

const usage = `usage: burrow <command>
  key <contract.json>
  store <contract.json>
  find <contract.json>
  lookup <contract.json> [--vectors <file>] [--burrow <id> --pin <version>] [--prefilter] [--json]   (exit 4: miss)
      --prefilter calls the model outside the 200 s gate budget; the lookup's timeout is 10 minutes with it, 6 without
  lookup --stats [--days N]
  generate <contract.json> [<vectors.json>]   (exit 3: unconfirmed)
  vectors [--replace] <key> <vectors.json>
  vectors --show <key>
  vectors --confirm <key> <suite sha256>
  verify [--lang L] [--helpers <helpers.json>] <key> <body>
  bundle <key>   (exit 4: no served go rendering)
  get <key> <lang>
  build <key> <lang> | --sweep   (--sweep fails cli rows of both build and generate)
  embed <key | --all>
  serve
  seed --check [--complete] [--vectors-dir DIR] <root>
  seed [--batch N | --only PATH...] [--include-calibration] [--dry-run] [--max-load F] <root>   (exit 4: deferred by load)
  seed --eval <pairs.json> [--ids PREFIX]
  seed --ledger-local <root> <key path>...   (re-runs the local check, appends local_pass and mutant_killed with the sha256)
  seed --conventions <root>/<path>
  seed --brief author|implementer|adjudicator <root> <key path>...
  verdicts [--clear] [--verifier NAME]
  prune [<key>] [--keep N]
  prune --trails --older-than <days>   (minimum 30)
  sweep-test-schemas
  adversarial [--dir DIR] [--keep-schema]   (exit 1: false accepts, blind spots or unproven)
      prints one line per request and TOTALS; the guarantee holds over the candidates the gate is shown,
      which this run measures with the real embedder; with a by-key worst-case stand-in for the embedder
      the catalog gives false_accepts=6 blind=1 (R-crowd, open)
  migrate`

const (
	commandTimeout = 30 * time.Second
	verifyTimeout  = 3 * time.Minute
)

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

// run executes the command line in args and returns the process exit code.
func run(args []string, stdout, stderr io.Writer) int {
	if !validArgs(args) {
		fmt.Fprintln(stderr, usage)
		return 2
	}
	if args[0] == "embed" {
		return runEmbed(args[1], stdout, stderr)
	}
	if args[0] == "serve" {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		return runServe(ctx, stderr, realServeDeps())
	}
	if args[0] == "adversarial" {
		o, _ := parseAdversarialArgs(args[1:])
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		return runAdversarial(ctx, o, realAdversarialDeps(), stdout, stderr)
	}
	if args[0] == "lookup" {
		o, _ := parseLookupArgs(args[1:])
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		return runLookup(ctx, o, realLookupDeps(), stdout, stderr)
	}
	if args[0] == "seed" {
		if o, _ := parseSeedArgs(args[1:]); o.mode == "load" || o.mode == "eval" {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			sigs := make(chan os.Signal, 2)
			signal.Notify(sigs, os.Interrupt, syscall.SIGTERM)
			defer signal.Stop(sigs)
			go seedSignals(sigs, cancel, stderr, func() { sandbox.KillActive() }, os.Exit)
			return seedRun(ctx, o, realSeedDeps(), stdout, stderr)
		}
	}
	var out string
	var err error
	switch args[0] {
	case "key":
		out, err = keyOutput(args[1])
	case "migrate":
		out, err = withPool(func(ctx context.Context, pool *pgxpool.Pool) (string, error) {
			if err := catalog.Migrate(ctx, pool); err != nil {
				return "", err
			}
			return "migrated\n", nil
		})
	case "store":
		out, err = withPool(func(ctx context.Context, pool *pgxpool.Pool) (string, error) {
			return storeOutput(ctx, pool, args[1])
		})
	case "find":
		out, err = withPool(func(ctx context.Context, pool *pgxpool.Pool) (string, error) {
			return findOutput(ctx, pool, args[1])
		})
	case "generate":
		vpath := ""
		if len(args) == 3 {
			vpath = args[2]
		}
		sctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		out, err = generateCommand(sctx, stderr, args[1], vpath)
		stop()
	case "vectors":
		if args[1] == "--show" {
			out, err = withPool(func(ctx context.Context, pool *pgxpool.Pool) (string, error) {
				return vectorsShowOutput(ctx, catalog.NewStore(pool), args[2], stderr)
			})
			break
		}
		if args[1] == "--confirm" {
			if !behaviorHashRE.MatchString(args[3]) {
				err = errors.New("digest must be 64 lowercase hex characters")
				break
			}
			out, err = withPool(func(ctx context.Context, pool *pgxpool.Pool) (string, error) {
				return vectorsConfirmOutput(ctx, catalog.NewStore(pool), args[2], args[3])
			})
			break
		}
		replace, rest := args[1] == "--replace", args[1:]
		if replace {
			rest = args[2:]
		}
		out, err = withPool(func(ctx context.Context, pool *pgxpool.Pool) (string, error) {
			return vectorsOutput(ctx, pool, rest[0], rest[1], replace)
		})
	case "verify":
		o, _ := parseVerifyArgs(args[1:])
		if _, lerr := langs.Get(o.lang); lerr != nil {
			err = lerr
			break
		}
		var helpers []server.HelperRef
		if o.helpers != "" {
			if o.lang != langs.Default {
				err = errors.New("helpers require lang go")
				break
			}
			if helpers, err = readHelpersFile(o.helpers); err != nil {
				break
			}
		}
		out, err = withPoolTimeout(verifyTimeout, func(ctx context.Context, pool *pgxpool.Pool) (string, error) {
			return verifyOutput(ctx, pool, o.key, o.body, o.lang, helpers)
		})
	case "bundle":
		out, err = withPool(func(ctx context.Context, pool *pgxpool.Pool) (string, error) {
			return bundleOutput(ctx, catalog.NewStore(pool), args[1])
		})
	case "get":
		if _, lerr := langs.Get(args[2]); lerr != nil {
			err = lerr
			break
		}
		out, err = withPool(func(ctx context.Context, pool *pgxpool.Pool) (string, error) {
			return getOutput(ctx, pool, args[1], args[2], stderr)
		})
	case "build":
		if args[1] == "--sweep" {
			out, err = withPool(func(ctx context.Context, pool *pgxpool.Pool) (string, error) {
				return sweepBuildsOutput(ctx, catalog.NewStore(pool))
			})
			break
		}
		if _, lerr := langs.Get(args[2]); lerr != nil {
			err = lerr
			break
		}
		sctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		out, err = buildCommand(sctx, stderr, args[1], args[2])
		stop()
	case "prune":
		opts, _ := parsePruneArgs(args[1:])
		out, err = withPool(func(ctx context.Context, pool *pgxpool.Pool) (string, error) {
			if opts.trails {
				return pruneTrailsOutput(ctx, catalog.NewStore(pool), opts.olderThan)
			}
			return pruneOutput(ctx, catalog.NewStore(pool), opts)
		})
	case "sweep-test-schemas":
		out, err = withPool(func(ctx context.Context, pool *pgxpool.Pool) (string, error) {
			return sweepOutput(ctx, pool, stderr, sweepFn)
		})
	case "seed":
		opts, _ := parseSeedArgs(args[1:])
		out, err = seedCommand(opts)
	case "verdicts":
		opts, _ := parseVerdictsArgs(args[1:])
		out, err = withPool(func(ctx context.Context, pool *pgxpool.Pool) (string, error) {
			return verdictsOutput(ctx, catalog.NewStore(pool), opts)
		})
	}
	fmt.Fprint(stdout, out)
	if err != nil {
		var ue *unconfirmedError
		if errors.As(err, &ue) {
			fmt.Fprintln(stderr, ue)
		} else {
			fmt.Fprintf(stderr, "burrow: %v\n", err)
		}
		return exitCodeFor(err)
	}
	return 0
}

func validArgs(args []string) bool {
	if len(args) == 0 {
		return false
	}
	switch args[0] {
	case "key", "store", "find":
		return len(args) == 2
	case "generate":
		return len(args) == 2 || len(args) == 3
	case "vectors":
		switch len(args) {
		case 4:
			return args[1] == "--replace" || args[1] == "--confirm"
		case 3:
			return args[1] == "--show" || (args[1] != "--replace" && args[1] != "--confirm")
		}
		return false
	case "verify":
		_, ok := parseVerifyArgs(args[1:])
		return ok
	case "bundle":
		return len(args) == 2 && args[1] != "" && !strings.HasPrefix(args[1], "-")
	case "get":
		return len(args) == 3
	case "build":
		if len(args) == 2 {
			return args[1] == "--sweep"
		}
		return len(args) == 3 && args[1] != "--sweep"
	case "embed":
		return len(args) == 2 && (args[1] == "--all" || (args[1] != "" && !strings.HasPrefix(args[1], "-")))
	case "migrate", "serve", "sweep-test-schemas":
		return len(args) == 1
	case "verdicts":
		_, ok := parseVerdictsArgs(args[1:])
		return ok
	case "prune":
		_, ok := parsePruneArgs(args[1:])
		return ok
	case "lookup":
		_, ok := parseLookupArgs(args[1:])
		return ok
	case "adversarial":
		_, ok := parseAdversarialArgs(args[1:])
		return ok
	case "seed":
		_, ok := parseSeedArgs(args[1:])
		return ok
	}
	return false
}

// withPool opens a pool from BURROW_DSN, runs fn under a command timeout and
// closes the pool. The DSN is never included in an error.
func withPool(fn func(context.Context, *pgxpool.Pool) (string, error)) (string, error) {
	return withPoolTimeout(commandTimeout, fn)
}

// withPoolTimeout is withPool with a caller-chosen command timeout.
func withPoolTimeout(timeout time.Duration, fn func(context.Context, *pgxpool.Pool) (string, error)) (string, error) {
	return withPoolContext(context.Background(), timeout, fn)
}

// withPoolContext is withPoolTimeout under a caller's context.
func withPoolContext(parent context.Context, timeout time.Duration, fn func(context.Context, *pgxpool.Pool) (string, error)) (string, error) {
	dsn := os.Getenv("BURROW_DSN")
	if dsn == "" {
		return "", errors.New("BURROW_DSN not set")
	}
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		return "", errors.New("invalid BURROW_DSN")
	}
	defer pool.Close()
	return fn(ctx, pool)
}

var behaviorHashRE = regexp.MustCompile(`^[0-9a-f]{64}$`)

func loadContract(path string) (contract.Contract, error) {
	f, err := os.Open(path)
	if err != nil {
		return contract.Contract{}, err
	}
	defer f.Close()
	return contract.Load(f)
}

func storeOutput(ctx context.Context, pool *pgxpool.Pool, path string) (string, error) {
	c, err := loadContract(path)
	if err != nil {
		return "", err
	}
	key, created, err := catalog.NewStore(pool).Put(ctx, c)
	if err != nil {
		return "", err
	}
	verb := "exists"
	if created {
		verb = "created"
	}
	return verb + " " + key.String() + "\n", nil
}

func findOutput(ctx context.Context, pool *pgxpool.Pool, path string) (string, error) {
	c, err := loadContract(path)
	if err != nil {
		return "", err
	}
	key, err := c.Key()
	if err != nil {
		return "", err
	}
	if _, err := catalog.NewStore(pool).Get(ctx, key.Hash); err != nil {
		if errors.Is(err, catalog.ErrNotFound) {
			return "not found\n", nil
		}
		return "", err
	}
	return "found " + key.String() + "\n", nil
}

// resolveKey turns a key reference into the stored function's intent key.
func resolveKey(ctx context.Context, st *catalog.Store, ref string) (contract.IntentKey, contract.Contract, error) {
	hash, err := st.ResolveKey(ctx, ref)
	if err != nil {
		return contract.IntentKey{}, contract.Contract{}, err
	}
	c, err := st.Get(ctx, hash)
	if err != nil {
		return contract.IntentKey{}, contract.Contract{}, err
	}
	stored, err := c.Key()
	if err != nil {
		return contract.IntentKey{}, contract.Contract{}, err
	}
	return contract.IntentKey{Path: stored.Path, Hash: hash}, c, nil
}

// vectorsOutput stores the suite in path for ref. With replace it overwrites
// the stored suite, which is only allowed while the function has no verified
// rendering in any language.
func vectorsOutput(ctx context.Context, pool *pgxpool.Pool, ref, path string, replace bool) (string, error) {
	st := catalog.NewStore(pool)
	key, c, err := resolveKey(ctx, st, ref)
	if err != nil {
		return "", err
	}
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	suite, err := vector.Load(f)
	if err != nil {
		return "", err
	}
	if err := suite.Validate(c); err != nil {
		return "", err
	}
	if replace {
		if err := st.ReplaceVectors(ctx, key.Hash, suite); err != nil {
			if errors.Is(err, catalog.ErrVerifiedExists) {
				return "", errors.New("function has a verified rendering; vectors are fixed")
			}
			return "", err
		}
		return "replaced " + key.String() + "\n", nil
	}
	if err := st.PutVectors(ctx, key.Hash, suite); err != nil {
		if errors.Is(err, catalog.ErrVectorsExist) {
			return "", errors.New("vectors differ from the stored suite")
		}
		return "", err
	}
	return "stored " + key.String() + "\n", nil
}

type verifyOpts struct{ lang, helpers, key, body string }

// parseVerifyArgs parses "[--lang L] [--helpers <file>] <key> <body>": each flag at most once with a non-empty value,
// before the two positional arguments.
func parseVerifyArgs(args []string) (verifyOpts, bool) {
	o := verifyOpts{lang: langs.Default}
	seen := map[string]bool{}
	i := 0
	for ; i < len(args) && strings.HasPrefix(args[i], "--"); i += 2 {
		a := args[i]
		if (a != "--lang" && a != "--helpers") || seen[a] || i+1 == len(args) || args[i+1] == "" {
			return o, false
		}
		seen[a] = true
		if a == "--lang" {
			o.lang = args[i+1]
		} else {
			o.helpers = args[i+1]
		}
	}
	if len(args)-i != 2 {
		return o, false
	}
	o.key, o.body = args[i], args[i+1]
	return o, true
}

// readHelpersFile reads a helpers file: a JSON array of {"burrow":...,"pin":...}, parsed as the store request's
// field is. It must be a regular file of at most the HTTP request body limit. An empty array is refused, since the flag exists to declare helpers.
func readHelpersFile(path string) ([]server.HelperRef, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if fi, err := f.Stat(); err != nil {
		return nil, err
	} else if !fi.Mode().IsRegular() {
		return nil, &usageError{"helpers file must be a regular file"}
	}
	raw, err := io.ReadAll(io.LimitReader(f, server.MaxBodyBytes+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > server.MaxBodyBytes {
		return nil, &usageError{fmt.Sprintf("helpers file is over %d bytes", server.MaxBodyBytes)}
	}
	refs, err := server.ParseHelpers(raw)
	if err != nil {
		return nil, err
	}
	if len(refs) == 0 {
		return nil, errors.New("helpers file lists no helpers")
	}
	return refs, nil
}

// verifyOutput verifies the body in path as the lang rendering of ref. A
// non-Go body must reproduce the behavior of the verified Go rendering. With helpers the body is checked and built
// as a bundle exactly as a store with helpers would (through server.Service), and the output ends with the bundle
// version.
func verifyOutput(ctx context.Context, pool *pgxpool.Pool, ref, path, lang string, helpers []server.HelperRef) (string, error) {
	l, err := langs.Get(lang)
	if err != nil {
		return "", err
	}
	st := catalog.NewStore(pool)
	key, _, err := resolveKey(ctx, st, ref)
	if err != nil {
		return "", err
	}
	body, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	var opt verify.Options
	if lang != langs.Default {
		r, err := st.VerifiedBody(ctx, key.Hash, langs.Default)
		if errors.Is(err, catalog.ErrNotFound) {
			return "", errors.New("no verified go rendering to compare with")
		}
		if err != nil {
			return "", err
		}
		if !behaviorHashRE.MatchString(r.BehaviorHash) {
			return "", errors.New("go reference has no valid behavior hash")
		}
		opt.ExpectBehavior = r.BehaviorHash
	}
	bundleVersion := ""
	if len(helpers) > 0 {
		var hopt verify.Options
		hopt, bundleVersion, err = server.New(st, nil, nil, sandbox.Runner{}).HelperOptions(ctx, key, body, helpers)
		if err != nil {
			return "", err
		}
		opt.Helpers, opt.Pins = hopt.Helpers, hopt.Pins
	}
	res, err := verify.VerifyLang(ctx, st, sandbox.Runner{}, l, key.Hash, body, opt)
	var failures *verify.Failures
	if errors.As(err, &failures) || errors.Is(err, verify.ErrBehaviorMismatch) {
		return "", fmt.Errorf("%w\nstored as candidate v%d", err, res.Version)
	}
	if errors.Is(err, catalog.ErrNotFound) {
		return "", fmt.Errorf("no stored vectors for %s", key)
	}
	if err != nil {
		return "", err
	}
	line := fmt.Sprintf("verified %s %s v%d behavior %s\n", key.String(), lang, res.Version, res.BehaviorHash[:12])
	if bundleVersion != "" {
		line += "bundle " + bundleVersion + "\n"
	}
	return line, nil
}

// getOutput returns the served body of ref in lang. A body that imports helpers is never shown without its pins
// (ruling H14), but stdout must stay the body so that it can be written to a file: the pins go to stderr, one
// "bundle_version <v>" line and one "helper <bundle id> <bundle version>" line per direct helper.
func getOutput(ctx context.Context, pool *pgxpool.Pool, ref, lang string, stderr io.Writer) (string, error) {
	st := catalog.NewStore(pool)
	key, _, err := resolveKey(ctx, st, ref)
	if err != nil {
		return "", err
	}
	r, err := st.VerifiedBody(ctx, key.Hash, lang)
	if errors.Is(err, catalog.ErrNotFound) {
		return "", fmt.Errorf("no verified %s rendering", lang)
	}
	if err != nil {
		return "", err
	}
	if len(r.Helpers) > 0 {
		bv, err := bundleVersionOfPins(r.ContentHash, r.Helpers)
		if err != nil {
			return "", err
		}
		var lines []string
		for _, p := range r.Helpers {
			c, err := st.Get(ctx, p.Hash)
			if err != nil {
				return "", err
			}
			k, err := c.Key()
			if err != nil {
				return "", err
			}
			lines = append(lines, fmt.Sprintf("helper %s %s\n", gate.BundleID(k), p.BundleVersion))
		}
		sort.Strings(lines)
		fmt.Fprintf(stderr, "bundle_version %s\n%s", bv, strings.Join(lines, ""))
	}
	return r.Body, nil
}

func keyOutput(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	c, err := contract.Load(f)
	if err != nil {
		return "", err
	}
	key, err := c.Key()
	if err != nil {
		return "", err
	}
	canon, err := c.Canonical()
	if err != nil {
		return "", err
	}
	return key.String() + "\n\n" + canon + "\n", nil
}
