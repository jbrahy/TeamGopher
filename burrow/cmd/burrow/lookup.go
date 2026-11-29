package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/TeamGopher/burrow/catalog"
	"github.com/TeamGopher/burrow/contract"
	"github.com/TeamGopher/burrow/gate"
	"github.com/TeamGopher/burrow/llm"
	"github.com/TeamGopher/burrow/plugin/langs"
	"github.com/TeamGopher/burrow/sandbox"
	"github.com/TeamGopher/burrow/server"
)

const (
	// lookupTimeout matches the HTTP handler's: 60 s embed plus the 200 s gate budget plus the database.
	lookupTimeout = 6 * time.Minute
	// prefilterLookupTimeout is lookupTimeout plus room for --prefilter's model calls (up to three embedding
	// candidates), which run before the vector gate and outside the 200 s budget.
	prefilterLookupTimeout = 10 * time.Minute
	exitMiss               = 4
	defaultStatsDays       = 7
	maxStatsDays           = 36500
)

type lookupOpts struct {
	contract, vectors, burrow, pin string
	prefilter, json                bool
	stats                          bool
	days                           int
}

// parseLookupArgs parses "<contract.json> [--vectors F] [--burrow ID --pin V] [--prefilter] [--json]" or
// "--stats [--days N]". Each flag may appear once. --burrow and --pin go together and need --vectors, as does
// --prefilter.
func parseLookupArgs(args []string) (lookupOpts, bool) {
	var o lookupOpts
	seen := map[string]bool{}
	for i := 0; i < len(args); i++ {
		a := args[i]
		if !strings.HasPrefix(a, "-") {
			if a == "" || o.contract != "" {
				return o, false
			}
			o.contract = a
			continue
		}
		if seen[a] {
			return o, false
		}
		seen[a] = true
		switch a {
		case "--prefilter":
			o.prefilter = true
		case "--json":
			o.json = true
		case "--stats":
			o.stats = true
		case "--vectors", "--burrow", "--pin", "--days":
			if i+1 == len(args) || args[i+1] == "" {
				return o, false
			}
			i++
			switch a {
			case "--vectors":
				o.vectors = args[i]
			case "--burrow":
				o.burrow = args[i]
			case "--pin":
				o.pin = args[i]
			case "--days":
				n, err := strconv.Atoi(args[i])
				if err != nil || n < 1 || n > maxStatsDays || strconv.Itoa(n) != args[i] {
					return o, false
				}
				o.days = n
			}
		default:
			return o, false
		}
	}
	if o.stats {
		if o.days == 0 {
			o.days = defaultStatsDays
		}
		return o, o.contract == "" && o.vectors == "" && o.burrow == "" && o.pin == "" && !o.prefilter && !o.json
	}
	if o.contract == "" || o.days != 0 || (o.burrow == "") != (o.pin == "") {
		return o, false
	}
	if o.vectors == "" && (o.burrow != "" || o.prefilter) {
		return o, false
	}
	return o, true
}

// lookupAPI is the part of server.Service that "burrow lookup" calls.
type lookupAPI interface {
	LookupExact(ctx context.Context, c contract.Contract, lang string) (server.LookupResult, error)
	LookupGate(ctx context.Context, in server.GateInput) (server.GateResult, error)
}

// lookupDeps opens the lookup service. With prefilter the service's verifier pre-filters embedding candidates and
// every verifier call is added to calls; gateLog receives the service's one line per gate lookup. Errors are setup
// errors and never include the DSN.
type lookupDeps struct {
	service func(ctx context.Context, prefilter bool, calls *atomic.Int64, gateLog func(string)) (lookupAPI, func(), error)
}

func realLookupDeps() lookupDeps {
	return lookupDeps{service: envLookupService(func() (catalog.Embedder, catalog.Verifier, string, error) {
		lp, err := newLookupParts()
		if err != nil {
			return nil, nil, "", err
		}
		return lp.embedder, llm.ContractVerifier{Chat: lp.chat}, lp.name, nil
	})}
}

// envLookupService returns a service opener over BURROW_DSN with the embedder, verifier and verdict cache name of
// parts (the serve environment) and the real sandbox, as "burrow serve" builds it.
func envLookupService(parts func() (catalog.Embedder, catalog.Verifier, string, error)) func(context.Context, bool, *atomic.Int64, func(string)) (lookupAPI, func(), error) {
	return func(ctx context.Context, prefilter bool, calls *atomic.Int64, gateLog func(string)) (lookupAPI, func(), error) {
		e, v, name, err := parts()
		if err != nil {
			return nil, nil, err
		}
		dsn := os.Getenv("BURROW_DSN")
		if dsn == "" {
			return nil, nil, errors.New("BURROW_DSN not set")
		}
		st, closePool, err := openStore(ctx, dsn)
		if err != nil {
			return nil, nil, err
		}
		svc := server.New(st, e, countingVerifier{v: v, n: calls}, sandbox.Runner{})
		svc.CacheName = name
		svc.GatePrefilter = prefilter
		svc.GateLog = gateLog
		return svc, closePool, nil
	}
}

// countingVerifier counts the verifier calls of one lookup and keeps the inner verifier's reason and pre-check.
type countingVerifier struct {
	v catalog.Verifier
	n *atomic.Int64
}

func (c countingVerifier) Verify(ctx context.Context, want, cand contract.Contract) (bool, error) {
	c.n.Add(1)
	return c.v.Verify(ctx, want, cand)
}

func (c countingVerifier) VerifyWithReason(ctx context.Context, want, cand contract.Contract) (bool, string, error) {
	if rv, ok := c.v.(catalog.ReasonVerifier); ok {
		c.n.Add(1)
		return rv.VerifyWithReason(ctx, want, cand)
	}
	ok, err := c.Verify(ctx, want, cand)
	return ok, "", err
}

func (c countingVerifier) PreCheck(want, cand contract.Contract) (bool, error) {
	if pc, ok := c.v.(catalog.PreChecker); ok {
		return pc.PreCheck(want, cand)
	}
	return true, nil
}

// cliRequestID returns 16 random lowercase hex characters.
func cliRequestID() (string, error) {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return "", errors.New("cannot make a request id")
	}
	return hex.EncodeToString(b), nil
}

// readVectors reads the vectors file, refusing one larger than the HTTP API's request limit.
func readVectors(path string) (json.RawMessage, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, server.MaxBodyBytes+1))
	if err != nil {
		return nil, err
	}
	if len(b) > server.MaxBodyBytes {
		return nil, fmt.Errorf("vectors file is over %d bytes", server.MaxBodyBytes)
	}
	return b, nil
}

// runLookup handles "burrow lookup". Everything the request carries is validated before the service is opened.
// Exit 0 on a hit, 4 on a miss, 2 on a usage, setup or request validation error, 1 when the lookup itself fails.
func runLookup(ctx context.Context, o lookupOpts, deps lookupDeps, stdout, stderr io.Writer) int {
	fail := func(code int, err error) int {
		fmt.Fprintf(stderr, "burrow: %v\n", err)
		return code
	}
	if o.stats {
		out, err := withPoolContext(ctx, commandTimeout, func(ctx context.Context, pool *pgxpool.Pool) (string, error) {
			return statsOutput(ctx, catalog.NewStore(pool), o.days)
		})
		if err != nil {
			return fail(1, err)
		}
		fmt.Fprint(stdout, out)
		return 0
	}
	c, err := loadContract(o.contract)
	if err != nil {
		return fail(2, err)
	}
	var in server.GateInput
	if o.vectors != "" {
		in.Contract = c
		if o.burrow != "" {
			if in.Pin, err = gate.ParsePin(o.burrow, o.pin); err != nil {
				return fail(2, err)
			}
		}
		raw, err := readVectors(o.vectors)
		if err != nil {
			return fail(2, err)
		}
		if in.Vectors, err = gate.PrepareVectors(c, raw); err != nil {
			return fail(2, err)
		}
	}
	id, err := cliRequestID()
	if err != nil {
		return fail(2, err)
	}
	timeout := lookupTimeout
	if o.prefilter {
		timeout = prefilterLookupTimeout
	}
	ctx, cancel := context.WithTimeout(server.WithRequestID(ctx, id), timeout)
	defer cancel()
	var calls atomic.Int64
	// The gate line goes to stderr in serve's log format, so an operator lookup is logged like an HTTP one.
	logger := log.New(stderr, "", log.LstdFlags)
	api, closeService, err := deps.service(ctx, o.prefilter, &calls, func(line string) { logger.Print(line) })
	if err != nil {
		return fail(2, err)
	}
	defer closeService()
	if o.vectors == "" {
		res, err := api.LookupExact(ctx, c, langs.Default)
		if err != nil {
			return lookupFailure(stderr, err)
		}
		code := exitMiss
		if res.Outcome == "exact" && res.Rendering != nil {
			code = 0
		}
		if o.json {
			b, err := server.LegacyLookupJSON(c, res)
			if err != nil {
				return fail(1, err)
			}
			fmt.Fprintf(stdout, "%s\n", b)
			return code
		}
		fmt.Fprint(stdout, legacyText(res))
		return code
	}
	res, err := api.LookupGate(ctx, in)
	if err != nil {
		return lookupFailure(stderr, err)
	}
	code := exitMiss
	if res.Outcome.Result == "hit" {
		code = 0
	}
	if o.json {
		b, err := server.GateLookupJSON(res)
		if err != nil {
			return fail(1, err)
		}
		fmt.Fprintf(stdout, "%s\n", b)
		if o.prefilter {
			fmt.Fprintf(stderr, "prefilter_calls=%d\n", calls.Load())
		}
		return code
	}
	fmt.Fprint(stdout, gateText(res))
	if o.prefilter {
		fmt.Fprintf(stdout, "prefilter_calls=%d\n", calls.Load())
	}
	return code
}

// lookupFailure reports a failed lookup. An invalid request names its first problem (exit 2); any other error is
// reported by class only (exit 1), since an upstream message can echo the request.
func lookupFailure(stderr io.Writer, err error) int {
	var msg string
	code := 1
	switch {
	case errors.Is(err, server.ErrInvalid):
		msg, code = strings.TrimPrefix(err.Error(), server.ErrInvalid.Error()+": "), 2
	case errors.Is(err, gate.ErrInvalid):
		msg, code = err.Error(), 2
		if i := strings.Index(msg, gate.ErrInvalid.Error()+": "); i >= 0 {
			msg = msg[i+len(gate.ErrInvalid.Error())+2:]
		}
	case errors.Is(err, server.ErrGateTrail):
		msg = server.ErrGateTrail.Error()
	case errors.Is(err, server.ErrBusy):
		msg = "too many gate lookups in flight, retry later"
	default:
		msg = "lookup failed (" + lookupFailureClass(err) + ")"
	}
	fmt.Fprintf(stderr, "burrow: %s\n", msg)
	return code
}

func lookupFailureClass(err error) string {
	switch {
	case errors.Is(err, catalog.ErrEmbedderTimeout):
		return "embedder_timeout"
	case errors.Is(err, catalog.ErrEmbedder):
		return "embedder"
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, context.Canceled):
		return "canceled"
	}
	return "other"
}

// legacyText is the legacy lookup answer: "exact <key> v<version>", "exact <key> unserved awaiting_confirmation=<b>"
// or "none".
func legacyText(res server.LookupResult) string {
	switch {
	case res.Outcome != "exact":
		return "none\n"
	case res.Rendering == nil:
		return fmt.Sprintf("exact %s unserved awaiting_confirmation=%v\n", res.Key, res.AwaitingConfirmation)
	}
	return fmt.Sprintf("exact %s v%d\n", res.Key, res.Rendering.Version)
}

// gateText is the gate answer: the hit or miss line, for a hit with helpers a "helpers <n> <bundle version>" line (n
// counts every function of the closure), one line per candidate and the cross-check line when there is one.
func gateText(res server.GateResult) string {
	var b strings.Builder
	o, tr := res.Outcome, res.Outcome.Trail
	if o.Result == "hit" {
		rule := ""
		if tr.Verdict.Rule != nil {
			rule = *tr.Verdict.Rule
		}
		fmt.Fprintf(&b, "hit %s %s rule=%s\n", res.Key, o.BundleVersion, rule)
		if o.Rendering != nil && len(o.Rendering.Helpers) > 0 {
			fmt.Fprintf(&b, "helpers %d %s\n", len(o.Rendering.Helpers), o.BundleVersion)
		}
	} else {
		fmt.Fprintf(&b, "miss %s\n", o.Reason)
	}
	for _, c := range tr.Candidates {
		fmt.Fprintf(&b, "%s %d %s served=%v type=%s prefilter=%s vectors=%s %d/%d\n", c.FoundBy, c.Rank, c.Key, c.Served,
			c.TypeGate, c.Prefilter, c.VectorGate.Status, c.VectorGate.Passed, c.VectorGate.Total)
	}
	if cc := tr.CrossCheck; cc != nil {
		fmt.Fprintf(&b, "cross_check %s generator=%s seed=%s inputs=%d candidates=%d", cc.Status, cc.Generator, cc.Seed,
			cc.Inputs, len(cc.Candidates))
		if cc.FirstDisagreement != nil {
			fmt.Fprintf(&b, " first_disagreement=%d", *cc.FirstDisagreement)
		}
		if cc.Error != nil {
			fmt.Fprintf(&b, " error=%s", *cc.Error)
		}
		b.WriteString("\n")
	}
	return b.String()
}

// statsOutput counts the trails of the last days days by result and reason: "hit <n>", "miss <reason> <n>", then
// "total <n> days=<days>".
func statsOutput(ctx context.Context, st *catalog.Store, days int) (string, error) {
	counts, err := st.TrailStats(ctx, time.Now().Add(-time.Duration(days)*24*time.Hour))
	if err != nil {
		return "", err
	}
	var b strings.Builder
	var total int64
	for _, c := range counts {
		if c.Result == "hit" {
			fmt.Fprintf(&b, "hit %d\n", c.Count)
		} else {
			fmt.Fprintf(&b, "%s %s %d\n", c.Result, c.Reason, c.Count)
		}
		total += c.Count
	}
	fmt.Fprintf(&b, "total %d days=%d\n", total, days)
	return b.String(), nil
}
