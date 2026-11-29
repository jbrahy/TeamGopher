package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/TeamGopher/burrow/catalog"
	"github.com/TeamGopher/burrow/contract"
	"github.com/TeamGopher/burrow/embed"
	"github.com/TeamGopher/burrow/plugin/gocode"
	"github.com/TeamGopher/burrow/sandbox"
	"github.com/TeamGopher/burrow/seed"
	"github.com/TeamGopher/burrow/server"
	"github.com/TeamGopher/burrow/vector"
)

// seedOpts is a parsed "burrow seed" command line.
type seedOpts struct {
	mode       string // "check", "conventions", "brief", "load" or "eval"
	complete   bool
	vectorsDir string
	root       string   // check and brief: library root; conventions: the function directory
	role       string   // brief only
	paths      []string // brief only

	// load: select with batch or only, then store.
	batch      int
	only       []string
	includeCal bool
	dryRun     bool
	maxLoad    float64

	// ledger-local: root and paths reuse root and paths above.

	// eval: the labelled pairs file and the id prefix.
	pairs string
	ids   string
}

// parseSeedArgs reads the arguments after "seed". Each flag may appear once.
func parseSeedArgs(args []string) (seedOpts, bool) {
	if len(args) == 0 {
		return seedOpts{}, false
	}
	var o seedOpts
	switch args[0] {
	case "--conventions":
		if len(args) != 2 || args[1] == "" {
			return seedOpts{}, false
		}
		return seedOpts{mode: "conventions", root: args[1]}, true
	case "--brief":
		if len(args) < 4 || !slices.Contains([]string{"author", "implementer", "adjudicator"}, args[1]) || args[2] == "" {
			return seedOpts{}, false
		}
		for _, p := range args[3:] {
			if p == "" || strings.HasPrefix(p, "-") {
				return seedOpts{}, false
			}
		}
		return seedOpts{mode: "brief", role: args[1], root: args[2], paths: args[3:]}, true
	case "--ledger-local":
		if len(args) < 3 || args[1] == "" {
			return seedOpts{}, false
		}
		for _, p := range args[2:] {
			if p == "" || strings.HasPrefix(p, "-") {
				return seedOpts{}, false
			}
		}
		return seedOpts{mode: "ledger-local", root: args[1], paths: args[2:]}, true
	case "--eval":
		if len(args) != 2 && len(args) != 4 {
			return seedOpts{}, false
		}
		if args[1] == "" || strings.HasPrefix(args[1], "-") {
			return seedOpts{}, false
		}
		o = seedOpts{mode: "eval", pairs: args[1], ids: "s"}
		if len(args) == 4 {
			if args[2] != "--ids" || args[3] == "" || strings.HasPrefix(args[3], "-") {
				return seedOpts{}, false
			}
			o.ids = args[3]
		}
		return o, true
	case "--check":
		o.mode = "check"
		rest := args[1:]
		seenVec := false
		for len(rest) > 0 {
			switch rest[0] {
			case "--complete":
				if o.complete {
					return seedOpts{}, false
				}
				o.complete = true
				rest = rest[1:]
			case "--vectors-dir":
				if seenVec || len(rest) < 2 || rest[1] == "" || strings.HasPrefix(rest[1], "-") {
					return seedOpts{}, false
				}
				seenVec = true
				o.vectorsDir = rest[1]
				rest = rest[2:]
			default:
				if len(rest) != 1 || rest[0] == "" || strings.HasPrefix(rest[0], "-") {
					return seedOpts{}, false
				}
				o.root = rest[0]
				return o, true
			}
		}
	}
	return parseSeedLoad(args)
}

// parseSeedLoad reads "seed [--batch N | --only PATH...] [flags] <root>".
func parseSeedLoad(args []string) (seedOpts, bool) {
	o := seedOpts{mode: "load", maxLoad: defaultMaxLoad}
	seen := map[string]bool{}
	rest := args
	for len(rest) > 0 {
		f := rest[0]
		if !strings.HasPrefix(f, "-") {
			if len(rest) != 1 || f == "" || (o.batch == 0 && len(o.only) == 0) {
				return seedOpts{}, false
			}
			o.root = f
			return o, true
		}
		if f != "--only" && seen[f] {
			return seedOpts{}, false
		}
		seen[f] = true
		switch f {
		case "--include-calibration":
			o.includeCal = true
		case "--dry-run":
			o.dryRun = true
		case "--batch", "--only", "--max-load":
			if len(rest) < 2 || rest[1] == "" || (strings.HasPrefix(rest[1], "-") && f != "--max-load") {
				return seedOpts{}, false
			}
			v := rest[1]
			switch f {
			case "--batch":
				n, err := strconv.Atoi(v)
				if err != nil || n < 1 || len(o.only) > 0 {
					return seedOpts{}, false
				}
				o.batch = n
			case "--only":
				if o.batch != 0 {
					return seedOpts{}, false
				}
				o.only = append(o.only, v)
			case "--max-load":
				x, err := strconv.ParseFloat(v, 64)
				if err != nil || math.IsNaN(x) || math.IsInf(x, 0) || x <= 0 {
					return seedOpts{}, false
				}
				o.maxLoad = x
			}
			rest = rest[1:]
		default:
			return seedOpts{}, false
		}
		rest = rest[1:]
	}
	return seedOpts{}, false
}

// seedCommand runs a parsed seed command. It needs no database.
func seedCommand(o seedOpts) (string, error) {
	switch o.mode {
	case "check":
		return seedCheck(o)
	case "conventions":
		return seedConventions(o.root)
	case "ledger-local":
		return seedLedgerLocal(o)
	}
	return seedBrief(o)
}

// seedCheck loads the catalog and every entry and prints one line each. The
// error is non-nil when any line is a fail, or incomplete with --complete.
func seedCheck(o seedOpts) (string, error) {
	cat, err := seed.LoadCatalog(filepath.Join(o.root, "catalog.json"))
	if err != nil {
		return "", err
	}
	var b strings.Builder
	bad := 0
	for _, e := range seed.CheckCatalog(cat) {
		fmt.Fprintf(&b, "fail catalog: %v\n", e)
		bad++
	}
	for _, e := range seed.CheckLedger(filepath.Join(o.root, "ledger.jsonl")) {
		fmt.Fprintf(&b, "fail ledger: %v\n", e)
		bad++
	}
	entries, err := seed.LoadEntries(o.root, cat, o.vectorsDir)
	if err != nil {
		return b.String(), err
	}
	for _, e := range entries {
		if e.Dropped != "" {
			fmt.Fprintf(&b, "dropped %s\n", e.Path)
			continue
		}
		if errs := seed.Check(e, false); len(errs) > 0 {
			fmt.Fprintf(&b, "fail %s: %s\n", e.Path, strings.TrimPrefix(errs[0].Error(), e.Path+": "))
			bad++
			continue
		}
		var missing []string
		for _, f := range []struct {
			data []byte
			name string
		}{{e.Contract, "contract.json"}, {e.Vectors, "vectors.json"}, {e.Body, "body.go.txt"}, {e.Mutant, "mutant.go.txt"}} {
			if f.data == nil {
				missing = append(missing, f.name)
			}
		}
		if len(missing) > 0 {
			fmt.Fprintf(&b, "incomplete %s missing %s\n", e.Path, strings.Join(missing, " "))
			if o.complete {
				bad++
			}
			continue
		}
		c, err := contract.Load(bytes.NewReader(e.Contract))
		if err != nil {
			fmt.Fprintf(&b, "fail %s: contract: %v\n", e.Path, err)
			bad++
			continue
		}
		k, err := c.Key()
		if err != nil {
			fmt.Fprintf(&b, "fail %s: key: %v\n", e.Path, err)
			bad++
			continue
		}
		fmt.Fprintf(&b, "ok %s\n", k)
	}
	if bad > 0 {
		return b.String(), fmt.Errorf("seed check: %d problems", bad)
	}
	return b.String(), nil
}

// seedConventions prints the generated-body conventions for the contract in dir.
func seedConventions(dir string) (string, error) {
	c, err := loadContract(filepath.Join(dir, "contract.json"))
	if err != nil {
		return "", err
	}
	return gocode.GeneratedConventions(c)
}

// seedBrief prints the brief for o.role over o.paths. Each role opens only its
// own files: the author reads the catalog only, the implementer the catalog and
// contract.json (never vectors.json, body.go.txt or mutant.go.txt), the
// adjudicator everything.
func seedBrief(o seedOpts) (string, error) {
	cat, err := seed.LoadCatalog(filepath.Join(o.root, "catalog.json"))
	if err != nil {
		return "", err
	}
	var b strings.Builder
	for i, p := range o.paths {
		idx := slices.IndexFunc(cat.Functions, func(f seed.Function) bool { return f.Path == p })
		if idx < 0 {
			return "", fmt.Errorf("%s is not in the catalog", p)
		}
		row, err := briefRow(cat.Functions[idx])
		if err != nil {
			return "", err
		}
		dir := filepath.Join(o.root, filepath.FromSlash(p))
		if i > 0 {
			b.WriteString("\n========\n\n")
		}
		switch o.role {
		case "author":
			b.WriteString(fillBrief(briefAuthor, map[string]string{
				"%CONTRACT%": filepath.ToSlash(filepath.Join(o.root, p, "contract.json")),
				"%VECTORS%":  seedStaging + "/" + p + "/vectors.json",
				"%ROW%":      string(row),
			}))
			b.WriteString(namingScheme() + "\n" + briefVectorRules)
		case "implementer":
			raw, c, err := readContract(dir)
			if err != nil {
				return "", fmt.Errorf("%s: %w", p, err)
			}
			conv, err := gocode.GeneratedConventions(c)
			if err != nil {
				return "", fmt.Errorf("%s: %w", p, err)
			}
			b.WriteString(fillBrief(briefImplementer, map[string]string{
				"%STAGING%":     seedStaging,
				"%BODY%":        filepath.ToSlash(filepath.Join(o.root, p, "body.go.txt")),
				"%MUTANT%":      filepath.ToSlash(filepath.Join(o.root, p, "mutant.go.txt")),
				"%PATH%":        p,
				"%CONTRACT%":    raw,
				"%SPEC%":        cat.Functions[idx].Spec,
				"%CONVENTIONS%": conv,
			}))
		case "adjudicator":
			raw, _, err := readContract(dir)
			if err != nil {
				return "", fmt.Errorf("%s: %w", p, err)
			}
			failing, err := readFailing(p)
			if err != nil {
				return "", err
			}
			files := map[string]string{"%CONTRACT%": raw, "%PATH%": p, "%ROW%": string(row), "%FAILING%": failing}
			for ph, name := range map[string]string{"%VECTORS%": "vectors.json", "%BODY%": "body.go.txt", "%MUTANT%": "mutant.go.txt"} {
				data, err := os.ReadFile(filepath.Join(dir, name))
				if err != nil {
					return "", fmt.Errorf("%s: %w", p, err)
				}
				files[ph] = string(data)
			}
			b.WriteString(fillBrief(briefAdjudicator, files))
		}
	}
	return b.String(), nil
}

// readContract returns the raw text and the decoded contract of dir/contract.json.
func readContract(dir string) (string, contract.Contract, error) {
	raw, err := os.ReadFile(filepath.Join(dir, "contract.json"))
	if err != nil {
		return "", contract.Contract{}, err
	}
	c, err := contract.Load(bytes.NewReader(raw))
	if err != nil {
		return "", contract.Contract{}, errors.New("contract.json: " + err.Error())
	}
	return string(raw), c, nil
}

// fillBrief replaces every placeholder in a single pass, so substituted file
// text is never searched for placeholders itself.
func fillBrief(tmpl string, vals map[string]string) string {
	args := make([]string, 0, 2*len(vals))
	for k, v := range vals {
		args = append(args, k, v)
	}
	return strings.NewReplacer(args...).Replace(tmpl)
}

const (
	defaultMaxLoad  = 1.5
	loadWait        = 30 * time.Second
	loadWaitMax     = 10 * time.Minute
	seedStoreTime   = 3 * time.Minute
	seedServedTime  = commandTimeout
	evalLookupTime  = 150 * time.Second
	evalMinRecall   = 75 // percent
	exitSeedDefer   = 4  // 3 is exitUnconfirmed
	exitInterrupted = 130
	maxFailureLines = 3
	maxLineBytes    = 200
	loadavgPath     = "/proc/loadavg"
)

// seedTarget is what the seeder needs of the catalog: whether a function has a
// served Go rendering, and the store itself.
type seedTarget interface {
	// Served returns the served Go rendering of the function with hash, if any.
	Served(ctx context.Context, hash string) (version int, body string, ok bool, err error)
	Store(ctx context.Context, c contract.Contract, suite vector.Suite, body []byte) (server.StoreResult, error)
	// SameSuite reports whether the vectors stored for hash equal suite.
	SameSuite(ctx context.Context, hash string, suite vector.Suite) (bool, error)
}

// seedLookup is the lookup half of the service, for --eval.
type seedLookup interface {
	// Served reports whether the function with hash has a served Go rendering.
	Served(ctx context.Context, hash string) (version int, body string, ok bool, err error)
	Lookup(ctx context.Context, c contract.Contract, lang string) (server.LookupResult, error)
}

// seedDeps are the effects seedRun performs, injected so tests use fakes. The
// gate and a dry run touch none of them.
type seedDeps struct {
	open       func(ctx context.Context) (seedTarget, func(), error)
	openLookup func(ctx context.Context, stderr io.Writer) (seedLookup, func(), error)
	loadavg    func() (float64, error)
	// sleep waits d and reports false when ctx ended first.
	sleep func(ctx context.Context, d time.Duration) bool
}

func realSeedDeps() seedDeps {
	return seedDeps{
		open:       openSeedTarget,
		openLookup: openSeedLookup,
		loadavg:    func() (float64, error) { return readLoadavg(loadavgPath) },
		sleep: func(ctx context.Context, d time.Duration) bool {
			t := time.NewTimer(d)
			defer t.Stop()
			select {
			case <-t.C:
				return true
			case <-ctx.Done():
				return false
			}
		},
	}
}

// catalogTarget is the real seedTarget: reads go to the store, writes to the
// same Service.Store the HTTP handler calls.
type catalogTarget struct {
	store *catalog.Store
	svc   *server.Service
}

func (t catalogTarget) Served(ctx context.Context, hash string) (int, string, bool, error) {
	r, err := t.store.VerifiedBody(ctx, hash, "go")
	if errors.Is(err, catalog.ErrNotFound) {
		return 0, "", false, nil
	}
	if err != nil {
		return 0, "", false, err
	}
	return r.Version, r.Body, true, nil
}

func (t catalogTarget) SameSuite(ctx context.Context, hash string, suite vector.Suite) (bool, error) {
	stored, err := t.store.Vectors(ctx, hash)
	if err != nil {
		return false, err
	}
	a, err := catalog.SuiteDigest(stored)
	if err != nil {
		return false, err
	}
	b, err := catalog.SuiteDigest(suite)
	if err != nil {
		return false, err
	}
	return a == b, nil
}

func (t catalogTarget) Store(ctx context.Context, c contract.Contract, suite vector.Suite, body []byte) (server.StoreResult, error) {
	return t.svc.Store(ctx, server.StoreInput{Contract: c, Vectors: suite, Body: body, Lang: "go"})
}

// openSeedTarget builds the Service with the embedder and no verifier. The
// embedder is validated before the database is opened.
func openSeedTarget(ctx context.Context) (seedTarget, func(), error) {
	e, err := embed.New(envOr("BURROW_EMBED_URL", defaultEmbedURL), envOr("BURROW_EMBED_MODEL", defaultEmbedModel))
	if err != nil {
		return nil, nil, err
	}
	st, closePool, err := openEnvStore(ctx)
	if err != nil {
		return nil, nil, err
	}
	return catalogTarget{store: st, svc: server.New(st, e, nil, sandbox.Runner{})}, closePool, nil
}

// openSeedLookup builds the lookup Service exactly as "burrow serve" does
// (shared lookupParts), with cache failures logged to stderr.
func openSeedLookup(ctx context.Context, stderr io.Writer) (seedLookup, func(), error) {
	lp, err := newLookupParts()
	if err != nil {
		return nil, nil, err
	}
	st, closePool, err := openEnvStore(ctx)
	if err != nil {
		return nil, nil, err
	}
	svc := lp.service(st, func(line string) { fmt.Fprintln(stderr, line) })
	return evalTarget{svc: svc, store: st}, closePool, nil
}

// evalTarget is the real seedLookup.
type evalTarget struct {
	svc   *server.Service
	store *catalog.Store
}

func (t evalTarget) Lookup(ctx context.Context, c contract.Contract, lang string) (server.LookupResult, error) {
	return t.svc.Lookup(ctx, c, lang)
}

func (t evalTarget) Served(ctx context.Context, hash string) (int, string, bool, error) {
	return catalogTarget{store: t.store}.Served(ctx, hash)
}

// openEnvStore opens the store from BURROW_DSN; errors never include the DSN.
func openEnvStore(ctx context.Context) (*catalog.Store, func(), error) {
	dsn := os.Getenv("BURROW_DSN")
	if dsn == "" {
		return nil, nil, errors.New("BURROW_DSN not set")
	}
	return openStore(ctx, dsn)
}

// readLoadavg returns the 1 minute load average in path. A missing file (not
// Linux) means there is no guard and reads as zero.
func readLoadavg(path string) (float64, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	f := strings.Fields(string(b))
	if len(f) == 0 {
		return 0, errors.New("empty loadavg")
	}
	v, err := strconv.ParseFloat(f[0], 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
		return 0, errors.New("bad loadavg")
	}
	return v, nil
}

// seedRun runs a "load" or "eval" seed command and returns the exit code.
func seedRun(ctx context.Context, o seedOpts, deps seedDeps, stdout, stderr io.Writer) int {
	if o.mode == "eval" {
		return seedEval(ctx, o, deps, stdout, stderr)
	}
	return seedLoad(ctx, o, deps, stdout, stderr)
}

// seedItem is a selected entry that passed the gate, decoded.
type seedItem struct {
	path  string
	c     contract.Contract
	key   contract.IntentKey
	suite vector.Suite
	body  []byte
	// unproven is why the ledger does not prove local verification, or "".
	unproven string
}

// seedUsageError is a selection the operator must correct (exit 2).
type seedUsageError struct{ msg string }

func (e *seedUsageError) Error() string { return e.msg }

// seedSelect returns the entries of the batch (or the --only paths) in catalog
// order, minus dropped entries and, unless includeCal, calibration entries.
func seedSelect(entries []seed.Entry, o seedOpts) ([]seed.Entry, error) {
	var cal, plain int
	for _, p := range o.only {
		i := slices.IndexFunc(entries, func(e seed.Entry) bool { return e.Path == p })
		if i < 0 {
			return nil, fmt.Errorf("%s is not in the catalog", p)
		}
		if entries[i].Calibration {
			cal++
		} else {
			plain++
		}
	}
	if cal > 0 && !o.includeCal {
		return nil, &seedUsageError{"--only names a calibration entry: add --include-calibration (calibration entries are seeded on their own)"}
	}
	if cal > 0 && plain > 0 {
		return nil, &seedUsageError{"--only mixes calibration and non-calibration entries: seed them in separate runs"}
	}
	var out []seed.Entry
	for _, e := range entries {
		switch {
		case e.Dropped != "":
			continue
		case e.Calibration && !o.includeCal:
			continue
		case len(o.only) > 0 && !slices.Contains(o.only, e.Path):
			continue
		case len(o.only) == 0 && e.Batch != o.batch:
			continue
		}
		out = append(out, e)
	}
	if len(out) == 0 {
		return nil, errors.New("no entries selected")
	}
	return out, nil
}

// seedGate loads the library and checks the selected entries as complete. Any
// problem returns before anything touches the database.
func seedGate(o seedOpts) (items []seedItem, probs []string, usage bool) {
	cat, err := seed.LoadCatalog(filepath.Join(o.root, "catalog.json"))
	if err != nil {
		return nil, []string{err.Error()}, false
	}
	for _, e := range seed.CheckCatalog(cat) {
		probs = append(probs, "catalog: "+e.Error())
	}
	for _, e := range seed.CheckLedger(filepath.Join(o.root, "ledger.jsonl")) {
		probs = append(probs, "ledger: "+e.Error())
	}
	entries, err := seed.LoadEntries(o.root, cat, "")
	if err != nil {
		return nil, append(probs, err.Error()), false
	}
	sel, err := seedSelect(entries, o)
	if err != nil {
		var ue *seedUsageError
		return nil, append(probs, err.Error()), errors.As(err, &ue)
	}
	// A ledger that cannot be read is already reported by CheckLedger above.
	ledger, _ := seed.ReadLedger(filepath.Join(o.root, "ledger.jsonl"))
	for _, e := range sel {
		if errs := seed.Check(e, true); len(errs) > 0 {
			for _, x := range errs {
				probs = append(probs, x.Error())
			}
			continue
		}
		c, err := contract.Load(bytes.NewReader(e.Contract))
		if err != nil {
			probs = append(probs, e.Path+": contract: "+err.Error())
			continue
		}
		k, err := c.Key()
		if err != nil {
			probs = append(probs, e.Path+": key: "+err.Error())
			continue
		}
		suite, err := vector.Load(bytes.NewReader(e.Vectors))
		if err != nil {
			probs = append(probs, e.Path+": vectors: "+err.Error())
			continue
		}
		it := seedItem{path: e.Path, c: c, key: k, suite: suite, body: e.Body}
		if err := seed.CheckProof(ledger, e.Path, seed.EntryDigest(e)); err != nil {
			it.unproven = err.Error()
		}
		items = append(items, it)
	}
	return items, probs, false
}

type seedCounts struct{ seeded, skipped, differs, candidates, errors int }

func (n seedCounts) line() string {
	return fmt.Sprintf("seeded %d, skipped %d (served-differs %d), candidates %d, errors %d\n",
		n.seeded, n.skipped, n.differs, n.candidates, n.errors)
}

func seedLoad(ctx context.Context, o seedOpts, deps seedDeps, stdout, stderr io.Writer) int {
	items, probs, usage := seedGate(o)
	if len(probs) > 0 {
		for _, p := range probs {
			fmt.Fprintf(stderr, "fail %s\n", p)
		}
		fmt.Fprintf(stderr, "burrow: seed: %d problems, nothing stored\n", len(probs))
		if usage {
			return 2
		}
		return 1
	}
	unproven := 0
	for _, it := range items {
		if it.unproven != "" {
			unproven++
		}
	}
	if o.dryRun {
		for _, it := range items {
			fmt.Fprintf(stdout, "select %s %s\n", it.path, it.key)
		}
		for _, it := range items {
			if it.unproven != "" {
				fmt.Fprintf(stdout, "unproven %s: %s\n", it.path, it.unproven)
			}
		}
		if unproven > 0 {
			return 1
		}
		return 0
	}
	if unproven > 0 {
		for _, it := range items {
			if it.unproven != "" {
				fmt.Fprintf(stderr, "fail %s: ledger does not prove local verification: %s\n", it.path, it.unproven)
			}
		}
		fmt.Fprintf(stderr, "burrow: seed: %d entries unproven, nothing stored (run seed --ledger-local after the local check)\n", unproven)
		return 1
	}
	tgt, closeFn, err := deps.open(ctx)
	if err != nil {
		fmt.Fprintf(stderr, "burrow: %v\n", err)
		return 1
	}
	defer closeFn()

	return seedStoreLoop(ctx, o, deps, tgt, items, stdout, stderr)
}

// seedStoreLoop stores items in order. Exit codes, highest priority first: 130
// (interrupted), 4 (deferred by load), 1 (any candidate or error), 0. For 130
// and 4 the candidate and error counts so far go to stderr, since the exit
// code no longer says whether entries failed.
func seedStoreLoop(ctx context.Context, o seedOpts, deps seedDeps, tgt seedTarget, items []seedItem, stdout, stderr io.Writer) int {
	var n seedCounts
	code := 0
	for _, it := range items {
		if ctx.Err() != nil {
			fmt.Fprintln(stdout, "interrupted")
			code = exitInterrupted
			break
		}
		if st := seedOne(ctx, o, deps, tgt, it, &n, stdout); st != 0 {
			code = st
			break
		}
	}
	fmt.Fprint(stdout, n.line())
	if code == exitInterrupted || code == exitSeedDefer {
		fmt.Fprintf(stderr, "burrow: seed stopped (exit %d): candidates %d, errors %d\n", code, n.candidates, n.errors)
	}
	if code == 0 && (n.candidates > 0 || n.errors > 0) {
		return 1
	}
	return code
}

// seedOne handles one entry and returns a nonzero exit code only when the run
// must stop (deferred or interrupted).
func seedOne(ctx context.Context, o seedOpts, deps seedDeps, tgt seedTarget, it seedItem, n *seedCounts, stdout io.Writer) int {
	fail := func(class string) {
		n.errors++
		fmt.Fprintf(stdout, "error %s: %s\n", it.path, class)
	}
	sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), seedServedTime)
	v, body, ok, err := tgt.Served(sctx, it.key.Hash)
	cancel()
	if err != nil {
		fail(seedErrClass(err))
		return 0
	}
	if ok {
		sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), seedServedTime)
		same, err := tgt.SameSuite(sctx, it.key.Hash, it.suite)
		cancel()
		if err != nil {
			fail(seedErrClass(err))
			return 0
		}
		if !same {
			n.errors++
			fmt.Fprintf(stdout, "served-suite-differs %s v%d\n", it.key, v)
			return 0
		}
		n.skipped++
		if body == string(it.body) {
			fmt.Fprintf(stdout, "skip served %s v%d\n", it.key, v)
		} else {
			n.differs++
			fmt.Fprintf(stdout, "skip served-differs %s v%d\n", it.key, v)
		}
		return 0
	}
	for waited := time.Duration(0); ; waited += loadWait {
		la, err := deps.loadavg()
		if err != nil {
			fail("loadavg")
			return 0
		}
		if la < o.maxLoad {
			break
		}
		if waited >= loadWaitMax {
			fmt.Fprintf(stdout, "deferred %s\n", it.path)
			return exitSeedDefer
		}
		if !deps.sleep(ctx, loadWait) {
			fmt.Fprintln(stdout, "interrupted")
			return exitInterrupted
		}
	}
	// The store runs under its own deadline, not the signal context, so an
	// interrupt lets the current entry finish.
	sctx, cancel = context.WithTimeout(context.WithoutCancel(ctx), seedStoreTime)
	res, err := tgt.Store(sctx, it.c, it.suite, it.body)
	cancel()
	switch {
	case errors.Is(err, catalog.ErrVectorsExist):
		n.errors++
		fmt.Fprintf(stdout, "vectors-differ %s\n", it.key)
	case err != nil:
		fail(seedErrClass(err))
	case res.Status == "verified" && res.Served:
		n.seeded++
		fmt.Fprintf(stdout, "verified %s v%d behavior %s embedded %t\n", it.key, res.Version, res.Behavior, res.Embedded)
	case res.Status == "verified":
		fail("not served")
	case res.Status == "candidate":
		n.candidates++
		fmt.Fprintf(stdout, "candidate %s v%d\n", it.key, res.Version)
		for i, f := range res.Failures {
			if i == maxFailureLines {
				break
			}
			fmt.Fprintln(stdout, "  "+capLine(f.Vector+": expected "+f.Expected+" actual "+f.Actual))
		}
	default:
		fail("internal error")
	}
	return 0
}

// seedErrClass names the kind of a failure without quoting its text.
func seedErrClass(err error) string {
	switch {
	case errors.Is(err, server.ErrBusy):
		return "busy"
	case errors.Is(err, server.ErrInvalid):
		return "invalid"
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	}
	return failureClass(err)
}

// capLine flattens s to one line of at most maxLineBytes-2 bytes, leaving room
// for the two space indent of a failure line.
func capLine(s string) string {
	s = strings.Join(strings.Fields(strings.NewReplacer("\r", " ", "\n", " ", "\t", " ").Replace(s)), " ")
	if len(s) <= maxLineBytes-2 {
		return s
	}
	s = s[:maxLineBytes-2]
	for !utf8.ValidString(s) {
		s = s[:len(s)-1]
	}
	return s
}

// evalPair is one labelled pair of llm/testdata/pairs.json.
type evalPair struct {
	ID        string            `json:"id"`
	Expected  bool              `json:"expected"`
	Want      contract.Contract `json:"want"`
	Candidate contract.Contract `json:"candidate"`
}

// loadEvalPairs reads a pairs file strictly: unknown fields, empty or
// duplicate ids and contracts without a key are errors.
func loadEvalPairs(path string) ([]evalPair, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var pairs []evalPair
	if err := dec.Decode(&pairs); err != nil {
		return nil, fmt.Errorf("%s: %w", filepath.Base(path), err)
	}
	if dec.More() {
		return nil, fmt.Errorf("%s: trailing data", filepath.Base(path))
	}
	seen := map[string]bool{}
	for _, p := range pairs {
		if p.ID == "" || seen[p.ID] {
			return nil, fmt.Errorf("pair id %q is empty or duplicated", p.ID)
		}
		seen[p.ID] = true
		for _, c := range []contract.Contract{p.Want, p.Candidate} {
			if _, err := c.Key(); err != nil {
				return nil, fmt.Errorf("pair %s: %w", p.ID, err)
			}
		}
	}
	return pairs, nil
}

// seedEval scores Service.Lookup over the labelled pairs whose id has the
// prefix. A hit on a false pair, or on another key for a true pair, is a false
// positive. Recall is true positives over all true pairs that could be scored.
// A pair whose want function is not served cannot be scored: it is reported as
// unseeded, costs no verifier call, and makes the run exit 1 (a gate over a
// subset proves nothing). A lookup error prints the totals so far and exits 1.
func seedEval(ctx context.Context, o seedOpts, deps seedDeps, stdout, stderr io.Writer) int {
	pairs, err := loadEvalPairs(o.pairs)
	if err != nil {
		fmt.Fprintf(stderr, "burrow: %v\n", err)
		return 1
	}
	pairs = slices.DeleteFunc(pairs, func(p evalPair) bool { return !strings.HasPrefix(p.ID, o.ids) })
	if len(pairs) == 0 {
		fmt.Fprintf(stderr, "burrow: no pair id has prefix %q\n", o.ids)
		return 1
	}
	lk, closeFn, err := deps.openLookup(ctx, stderr)
	if err != nil {
		fmt.Fprintf(stderr, "burrow: %v\n", err)
		return 1
	}
	defer closeFn()
	fmt.Fprintln(stderr, "eval: verifier verdicts are cached under model/prompt version; a repeat run reads the cache, not the model")

	served := map[string]bool{}
	for _, p := range pairs {
		wk, _ := p.Want.Key()
		if _, done := served[wk.Hash]; done {
			continue
		}
		sctx, cancel := context.WithTimeout(ctx, seedServedTime)
		_, _, ok, err := lk.Served(sctx, wk.Hash)
		cancel()
		if err != nil {
			if ctx.Err() != nil {
				fmt.Fprintln(stdout, "interrupted")
				fmt.Fprintf(stderr, "burrow: eval stopped (exit %d) before any lookup\n", exitInterrupted)
				return exitInterrupted
			}
			fmt.Fprintf(stdout, "error served-check: %s\n", seedErrClass(err))
			return 1
		}
		served[wk.Hash] = ok
		if !ok {
			fmt.Fprintf(stderr, "eval: not served: %s\n", wk)
		}
	}

	var tp, fp, tn, fn, positives, unseeded int
	var fpIDs []string
	totals := func() {
		recall := 100.0
		if positives > 0 {
			recall = 100 * float64(tp) / float64(positives)
		}
		extra := ""
		if unseeded > 0 {
			extra = fmt.Sprintf(" unseeded=%d", unseeded)
		}
		fmt.Fprintf(stdout, "TOTALS TP=%d FP=%d TN=%d FN=%d recall=%.0f%%%s\n", tp, fp, tn, fn, recall, extra)
	}
	code := func() int {
		recall := 100.0
		if positives > 0 {
			recall = 100 * float64(tp) / float64(positives)
		}
		if fp > 0 || recall < evalMinRecall || unseeded > 0 {
			return 1
		}
		return 0
	}
	stop := func(c int, msg string) int {
		fmt.Fprintln(stdout, msg)
		totals()
		if c == exitInterrupted {
			fmt.Fprintf(stderr, "burrow: eval stopped (exit %d): FP=%d\n", c, fp)
		}
		return c
	}
	for _, p := range pairs {
		if ctx.Err() != nil {
			return stop(exitInterrupted, "interrupted")
		}
		wk, _ := p.Want.Key()
		if !served[wk.Hash] {
			unseeded++
			fmt.Fprintf(stdout, "%s unseeded\n", p.ID)
			continue
		}
		lctx, cancel := context.WithTimeout(ctx, evalLookupTime)
		start := time.Now()
		res, err := lk.Lookup(lctx, p.Candidate, "go")
		cancel()
		if err != nil {
			if ctx.Err() != nil {
				return stop(exitInterrupted, "interrupted")
			}
			return stop(1, fmt.Sprintf("error %s: %s", p.ID, seedErrClass(err)))
		}
		hit := res.Outcome == "exact" || res.Outcome == "similar"
		key := "-"
		if hit {
			key = res.Key
		}
		if p.Expected {
			positives++
		}
		switch {
		case p.Expected && hit && res.Key == wk.String():
			tp++
		case hit:
			fp++
			fpIDs = append(fpIDs, p.ID)
		case p.Expected:
			fn++
		default:
			tn++
		}
		fmt.Fprintf(stdout, "%s expected=%t match=%s key=%s %.1fs\n", p.ID, p.Expected, res.Outcome, key, time.Since(start).Seconds())
	}
	totals()
	if fp > 0 {
		for _, id := range fpIDs {
			fmt.Fprintf(stderr, "eval: false positive: %s\n", id)
		}
		fmt.Fprintln(stderr, "eval: the verifier cached these verdicts; fix the cause, then clear them before re-running."+
			" The CLI cannot delete single rows: `burrow verdicts --clear --verifier <model>/<prompt version>` clears the WHOLE cache of that verifier"+
			" (`burrow verdicts --verifier <name>` lists the rows first).")
	}
	return code()
}

// seedSignals cancels the run on the first signal, so the current entry
// finishes, and on the second removes the running sandbox container (kill) and
// forces exit 130.
func seedSignals(sigs <-chan os.Signal, cancel func(), stderr io.Writer, kill func(), exit func(int)) {
	if _, ok := <-sigs; !ok {
		return
	}
	cancel()
	if _, ok := <-sigs; !ok {
		return
	}
	fmt.Fprintln(stderr, "interrupted twice, exiting")
	kill()
	exit(exitInterrupted)
}

// seedLedgerLocal re-runs the local check for the named paths (seed.Check as
// complete, then the same local verification TestLibraryLocal runs: every
// vector passes, the reversed run agrees, the mutant is killed) and appends a
// local_pass and a mutant_killed line, both carrying the current EntryDigest,
// for each path that passes. It touches no database. It is the controller's
// step after implementers and adjudicators finish.
func seedLedgerLocal(o seedOpts) (string, error) {
	cat, err := seed.LoadCatalog(filepath.Join(o.root, "catalog.json"))
	if err != nil {
		return "", err
	}
	entries, err := seed.LoadEntries(o.root, cat, "")
	if err != nil {
		return "", err
	}
	var out strings.Builder
	var lines []string
	bad := 0
	now := time.Now().UTC().Format(time.RFC3339)
	for _, p := range o.paths {
		i := slices.IndexFunc(entries, func(e seed.Entry) bool { return e.Path == p })
		if i < 0 {
			fmt.Fprintf(&out, "fail %s: not in the catalog\n", p)
			bad++
			continue
		}
		e := entries[i]
		if errs := seed.Check(e, true); len(errs) > 0 {
			fmt.Fprintf(&out, "fail %s\n", errs[0].Error())
			bad++
			continue
		}
		c, cerr := contract.Load(bytes.NewReader(e.Contract))
		suite, verr := vector.Load(bytes.NewReader(e.Vectors))
		if cerr != nil || verr != nil {
			fmt.Fprintf(&out, "fail %s: contract or vectors do not load\n", p)
			bad++
			continue
		}
		problems, err := seed.CheckLocal(c, suite, e.Body, e.Mutant)
		if err != nil {
			fmt.Fprintf(&out, "fail %s: local check could not run: %v\n", p, err)
			bad++
			continue
		}
		if len(problems) > 0 {
			for _, pr := range problems {
				fmt.Fprintf(&out, "fail %s: %s\n", p, pr)
			}
			bad++
			continue
		}
		sha := seed.EntryDigest(e)
		for _, ev := range []string{"local_pass", "mutant_killed"} {
			b, _ := json.Marshal(seed.LedgerLine{Time: now, Path: p, Batch: e.Batch, Event: ev, Role: "controller", Model: "none", SHA256: sha})
			lines = append(lines, string(b))
		}
		fmt.Fprintf(&out, "local_pass %s %s\nmutant_killed %s\n", p, sha[:12], p)
	}
	if len(lines) > 0 {
		f, err := os.OpenFile(filepath.Join(o.root, "ledger.jsonl"), os.O_APPEND|os.O_WRONLY|os.O_CREATE, 0o644)
		if err != nil {
			return out.String(), err
		}
		_, werr := f.WriteString(strings.Join(lines, "\n") + "\n")
		if cerr := f.Close(); werr == nil {
			werr = cerr
		}
		if werr != nil {
			return out.String(), werr
		}
	}
	if bad > 0 {
		return out.String(), fmt.Errorf("seed ledger-local: %d paths failed", bad)
	}
	return out.String(), nil
}
