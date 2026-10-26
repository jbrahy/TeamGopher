package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/TeamGopher/burrow/adversarial"
	"github.com/TeamGopher/burrow/catalog"
	"github.com/TeamGopher/burrow/contract"
	"github.com/TeamGopher/burrow/embed"
	"github.com/TeamGopher/burrow/gate"
	"github.com/TeamGopher/burrow/sandbox"
	"github.com/TeamGopher/burrow/server"
	"github.com/TeamGopher/burrow/verify"
)

const (
	adversarialRunLimit = 30 * time.Second
	adversarialBudget   = 200 * time.Second
	adversarialDrop     = 30 * time.Second
)

type adversarialOpts struct {
	dir  string
	keep bool
}

// parseAdversarialArgs parses "[--dir DIR] [--keep-schema]", each at most once.
func parseAdversarialArgs(args []string) (adversarialOpts, bool) {
	o := adversarialOpts{dir: "adversarial"}
	seenDir := false
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--dir":
			if seenDir || i+1 == len(args) || args[i+1] == "" {
				return o, false
			}
			seenDir, o.dir = true, args[i+1]
			i++
		case "--keep-schema":
			if o.keep {
				return o, false
			}
			o.keep = true
		default:
			return o, false
		}
	}
	return o, true
}

// adversarialDeps are the parts of "burrow adversarial" tests replace: the schema creation, the embedder, the store
// path and the gate's runner.
type adversarialDeps struct {
	createSchema func(ctx context.Context, admin *pgxpool.Pool) (string, error)
	// embedder may return a nil Embedder (exact lookups only).
	embedder func() (catalog.Embedder, error)
	store    func(ctx context.Context, st *catalog.Store, e catalog.Embedder, in server.StoreInput) (server.StoreResult, error)
	runner   verify.Runner
	// vectorExtension returns the schema pgvector is installed in, "" when it is not installed.
	vectorExtension func(ctx context.Context, admin *pgxpool.Pool) (string, error)
}

// realAdversarialDeps stores through server.Service.Store (real sandbox and verification), embeds with the
// configured embedder and runs the gate in the real sandbox (Timeout 0, so the engine's 30 s RunLimit applies).
func realAdversarialDeps() adversarialDeps {
	return adversarialDeps{
		createSchema: catalog.CreateThrowaway,
		embedder: func() (catalog.Embedder, error) {
			e, err := embed.New(envOr("BURROW_EMBED_URL", defaultEmbedURL), envOr("BURROW_EMBED_MODEL", defaultEmbedModel))
			if err != nil {
				return nil, err
			}
			return e, nil
		},
		store: func(ctx context.Context, st *catalog.Store, e catalog.Embedder, in server.StoreInput) (server.StoreResult, error) {
			return server.New(st, e, nil, sandbox.Runner{}).Store(ctx, in)
		},
		runner:          sandbox.Runner{},
		vectorExtension: catalog.VectorExtensionSchema,
	}
}

// adversarialExit is 1 when the report has false accepts, blind spots or unproven requests, else 0.
func adversarialExit(rep adversarial.Report) int {
	if rep.FalseAccepts > 0 || rep.Blind > 0 || rep.Unproven > 0 {
		return 1
	}
	return 0
}

// adversarialReport prints the scored lines and the TOTALS line (marked incomplete when Run stopped on runErr) and
// returns the exit code: 2 after a run error, else adversarialExit.
func adversarialReport(rep adversarial.Report, runErr error, stdout, stderr io.Writer) int {
	werr := rep.Write(stdout)
	if runErr != nil {
		fmt.Fprintf(stderr, "burrow: %v\n", runErr)
		return 2
	}
	if werr != nil {
		fmt.Fprintf(stderr, "burrow: %v\n", werr)
		return 2
	}
	return adversarialExit(rep)
}

// runAdversarial handles "burrow adversarial". It runs the catalog in dir through the gate inside a throwaway
// burrow_test_ schema on BURROW_DSN, refused before any write unless the pool's current schema is that schema, and
// drops the schema afterwards unless keep is set. pgvector must already be installed in public. Exit 1 on false
// accepts, blind spots or unproven requests, 2 on setup and run errors. It never writes to public.
func runAdversarial(ctx context.Context, o adversarialOpts, deps adversarialDeps, stdout, stderr io.Writer) int {
	fail := func(err error) int {
		fmt.Fprintf(stderr, "burrow: %v\n", err)
		return 2
	}
	pairs, err := adversarial.Load(o.dir)
	if err != nil {
		return fail(err)
	}
	emb, err := deps.embedder()
	if err != nil {
		return fail(err)
	}
	dsn := os.Getenv("BURROW_DSN")
	if dsn == "" {
		return fail(errors.New("BURROW_DSN not set"))
	}
	admin, err := pgxpool.New(ctx, dsn)
	if err != nil {
		return fail(errors.New("invalid BURROW_DSN"))
	}
	defer admin.Close()
	if where, err := deps.vectorExtension(ctx, admin); err != nil {
		return fail(err)
	} else if where != "public" {
		return fail(errors.New("the pgvector extension must be installed in public before burrow adversarial runs " +
			"(otherwise migrating the throwaway schema installs it there and the drop removes it)"))
	}
	schema, err := deps.createSchema(ctx, admin)
	if err != nil {
		return fail(err)
	}
	defer func() {
		if o.keep {
			fmt.Fprintf(stderr, "kept schema %s\n", schema)
			return
		}
		dctx, cancel := context.WithTimeout(context.Background(), adversarialDrop)
		defer cancel()
		if err := catalog.DropThrowaway(dctx, admin, schema); err != nil {
			fmt.Fprintf(stderr, "burrow: %v (schema %s)\n", err, schema)
		}
	}()
	pool, err := catalog.OpenIsolated(ctx, dsn, schema)
	if err != nil {
		return fail(err)
	}
	defer pool.Close()
	if err := catalog.Migrate(ctx, pool); err != nil {
		return fail(err)
	}
	st := catalog.NewStore(pool)
	order, err := adversarial.StoreOrder(pairs)
	if err != nil {
		return fail(err)
	}
	// A twin that imports others is stored after them, declaring each at the bundle version its stored rendering has.
	keys := map[string]contract.IntentKey{}
	versions := map[string]string{}
	for _, tw := range order {
		in := server.StoreInput{Contract: tw.Twin.Contract, Vectors: tw.Twin.Suite, Body: tw.Twin.Body, Lang: "go"}
		for _, ref := range tw.Twin.Helpers {
			name := ref.Pair + "/" + ref.Twin
			in.Helpers = append(in.Helpers, server.HelperRef{Burrow: gate.BundleID(keys[name]), Pin: versions[name]})
		}
		res, err := deps.store(ctx, st, emb, in)
		if err != nil {
			return fail(fmt.Errorf("store %s: %w", tw.Name, err))
		}
		if res.Status != "verified" || !res.Served {
			return fail(fmt.Errorf("store %s: status %s served %v", tw.Name, res.Status, res.Served))
		}
		if emb != nil && !res.Embedded {
			return fail(fmt.Errorf("store %s: not embedded: %s", tw.Name, res.EmbedError))
		}
		key, err := tw.Twin.Contract.Key()
		if err != nil {
			return fail(fmt.Errorf("store %s: %w", tw.Name, err))
		}
		version, err := adversarial.Version(pairs, tw.Twin)
		if err != nil {
			return fail(fmt.Errorf("store %s: %w", tw.Name, err))
		}
		// The pins the roots are declared with are the catalog's versions: the stored rendering must exist and have the
		// bundle version the catalog computes for the twin.
		r, err := st.VerifiedBody(ctx, key.Hash, "go")
		if err != nil {
			return fail(fmt.Errorf("store %s: the stored bundle version is not the catalog's (no served rendering to read it from)", tw.Name))
		}
		if stored, err := bundleVersionOfPins(r.ContentHash, r.Helpers); err != nil || stored != version {
			return fail(fmt.Errorf("store %s: the stored bundle version is not the catalog's", tw.Name))
		}
		keys[tw.Name], versions[tw.Name] = key, version
	}
	eng := &gate.Engine{Source: server.GateSource{Store: st, Embed: emb}, Runner: deps.runner,
		RunLimit: adversarialRunLimit, Budget: adversarialBudget}
	rep, err := adversarial.Run(ctx, eng, pairs)
	return adversarialReport(rep, err, stdout, stderr)
}
