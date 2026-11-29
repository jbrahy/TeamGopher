// Package verify runs a candidate body against a function's stored test
// vectors in the sandbox and records the outcome as a rendering.
package verify

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/big"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/TeamGopher/burrow/catalog"
	"github.com/TeamGopher/burrow/contract"
	"github.com/TeamGopher/burrow/plugin"
	"github.com/TeamGopher/burrow/plugin/gocode"
	"github.com/TeamGopher/burrow/sandbox"
	"github.com/TeamGopher/burrow/vector"
)

const maxText = 200

// Options tune VerifyLang.
type Options struct {
	// ExpectBehavior, when non-empty, is the behavior hash a passing body must have.
	ExpectBehavior string
	// Repeat, when true, runs the whole suite a second time, with the vectors
	// in reverse order, before a passing body is stored and requires every
	// vector to pass again with the same behavior hash (computed over the
	// forward order), so state carried from one call to the next shows up. A body that differs between runs (map order, pointer
	// values) is refused with ErrNondeterministic and nothing is stored.
	Repeat bool
	// Helpers are the functions of the bundle's closure (Go only): the project is built with gocode.GenerateBundle.
	// Pins are the body's direct helper pins, stored with the rendering. Both are empty for a plain body.
	Helpers []gocode.HelperSource
	Pins    []catalog.HelperPin
}

// ErrNondeterministic is wrapped by the error VerifyLang returns when
// Options.Repeat is set and the second run of a passing body did not pass
// with the same behavior hash.
var ErrNondeterministic = errors.New("results differ between two runs")

// ErrBehaviorMismatch is wrapped by the error VerifyLang returns when every
// vector passes but the behavior hash differs from Options.ExpectBehavior.
var ErrBehaviorMismatch = errors.New("behavior hash differs from the reference")

// ErrNoReference is returned when a function has no verified go rendering to
// translate from or to compare against.
var ErrNoReference = errors.New("no verified go rendering")

// Outcome describes a stored rendering produced by Verify.
type Outcome struct {
	// Version is the rendering version assigned by the catalog.
	Version int
	// Status is "verified" or "candidate".
	Status string
	// BehaviorHash is the hash of the results; see behaviorHash.
	BehaviorHash string
	// Failing lists the vectors that did not match, for a candidate.
	Failing []VectorFailure
}

// VectorFailure is one vector whose result did not match its expectation.
type VectorFailure struct {
	Name     string
	Expected string
	Actual   string
}

// Failures is returned by Verify when the body ran but at least one vector
// did not match. The body was stored as a candidate.
type Failures struct {
	Items []VectorFailure
}

// Error lists each failing vector with its expected and actual result, each
// capped at 200 bytes.
func (f *Failures) Error() string {
	var b strings.Builder
	fmt.Fprintf(&b, "%d vectors failed", len(f.Items))
	for _, it := range f.Items {
		fmt.Fprintf(&b, "\n  %s: expected %s, actual %s", it.Name, capText(it.Expected), capText(it.Actual))
	}
	return b.String()
}

// capText limits s to maxText bytes without splitting a UTF-8 sequence and
// marks a cut with "...".
func capText(s string) string {
	if len(s) <= maxText {
		return s
	}
	cut := maxText
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "..."
}

// Verify is VerifyLang for Go with no behavior expectation.
func Verify(ctx context.Context, st *catalog.Store, r sandbox.Runner, hash string, body []byte) (Outcome, error) {
	return VerifyLang(ctx, st, r, gocode.Lang{}, hash, body, Options{})
}

// decide returns the rendering status for a run: verified when no vector
// failed and the behavior matches a non-empty expectation, otherwise
// candidate. A pass with a differing behavior also returns ErrBehaviorMismatch.
func decide(behavior, expect string, fails []VectorFailure) (string, error) {
	if len(fails) > 0 {
		return "candidate", nil
	}
	if expect != "" && behavior != expect {
		return "candidate", ErrBehaviorMismatch
	}
	return "verified", nil
}

// VerifyLang builds body in lang for the function stored under hash, runs it
// in r against the stored vectors and stores the result as the next rendering
// of that language: verified when every vector passes (and the behavior hash
// equals opt.ExpectBehavior when set), otherwise candidate, with a *Failures
// error for failing vectors or an error wrapping ErrBehaviorMismatch. A
// compile, sandbox or output-parsing error stores nothing, and neither does a
// pass whose suite was replaced meanwhile (the error wraps
// catalog.ErrSuiteChanged).
func VerifyLang(ctx context.Context, st *catalog.Store, r sandbox.Runner, lang plugin.Language, hash string, body []byte, opt Options) (Outcome, error) {
	return VerifyLangWith(ctx, st, r, lang, hash, body, opt)
}

// VerifyLangWith is VerifyLang over any Runner; tests use it with the local Go runner.
func VerifyLangWith(ctx context.Context, st *catalog.Store, r Runner, lang plugin.Language, hash string, body []byte, opt Options) (Outcome, error) {
	if len(body) >= catalog.MaxBodyBytes {
		return Outcome{}, errors.New("body too large")
	}
	c, err := st.Get(ctx, hash)
	if err != nil {
		return Outcome{}, err
	}
	suite, err := st.Vectors(ctx, hash)
	if err != nil {
		return Outcome{}, err
	}
	// Stored vectors are not trusted: a suite that does not fit the contract must not
	// reach the sandbox, and an empty one would verify anything.
	if len(suite) == 0 {
		return Outcome{}, errors.New("stored vectors are empty")
	}
	if err := suite.Validate(c); err != nil {
		return Outcome{}, fmt.Errorf("stored vectors invalid: %w", err)
	}
	proj, err := buildProject(lang, c, body, opt)
	if err != nil {
		return Outcome{}, fmt.Errorf("generate project: %w", err)
	}
	behavior, fails, err := runSuite(ctx, r, lang, proj, suite, false)
	if err != nil {
		return Outcome{}, err
	}
	rend := catalog.Rendering{IntentHash: hash, Lang: lang.Name(), Body: string(body), BehaviorHash: behavior, Status: "candidate",
		Helpers: opt.Pins}
	status, decideErr := decide(behavior, opt.ExpectBehavior, fails)
	if status == "verified" && opt.Repeat {
		again, againFails, err := runSuite(ctx, r, lang, proj, suite, true)
		if err != nil {
			return Outcome{}, err
		}
		if len(againFails) > 0 || again != behavior {
			return Outcome{}, ErrNondeterministic
		}
	}
	if status == "verified" {
		now := time.Now().UTC()
		suiteJSON, err := json.Marshal(suite)
		if err != nil {
			return Outcome{}, fmt.Errorf("encode vectors: %w", err)
		}
		rend.Status, rend.VerifiedAt, rend.SuiteJSON = "verified", &now, suiteJSON
	}
	version, err := st.PutRendering(ctx, rend)
	if err != nil {
		return Outcome{}, err
	}
	out := Outcome{Version: version, Status: rend.Status, BehaviorHash: behavior, Failing: fails}
	if len(fails) > 0 {
		return out, &Failures{Items: fails}
	}
	if decideErr != nil {
		return out, fmt.Errorf("%w: got %s, reference %s", decideErr, behavior, opt.ExpectBehavior)
	}
	return out, nil
}

// buildProject is lang.Generate for a plain body and gocode.GenerateBundle for one with helpers, which only Go has.
func buildProject(lang plugin.Language, c contract.Contract, body []byte, opt Options) (plugin.Project, error) {
	if len(opt.Helpers) == 0 && len(opt.Pins) == 0 {
		return lang.Generate(c, body)
	}
	if lang.Name() != "go" {
		return plugin.Project{}, plugin.InputError(errors.New("helpers require lang go"), false)
	}
	return gocode.GenerateBundle(c, body, opt.Helpers)
}

// runSuite runs proj once in r with a fresh nonce and evaluates the results
// against suite. With reverse, the vectors are sent in reverse order and the
// results are put back in suite order before they are evaluated, so the
// behavior hash is over the canonical forward order and state a body carries
// from one call to the next shows up as a different result for some vector.
// A compile, sandbox or output-parsing error is returned as is.
func runSuite(ctx context.Context, r Runner, lang plugin.Language, proj plugin.Project, suite vector.Suite, reverse bool) (string, []VectorFailure, error) {
	sent := suite
	if reverse {
		sent = slices.Clone(suite)
		slices.Reverse(sent)
	}
	inputs := make([][]json.RawMessage, len(sent))
	for i, v := range sent {
		inputs[i] = v.Input
	}
	results, err := RunInputs(ctx, r, lang, proj, inputs)
	if err != nil {
		return "", nil, err
	}
	if reverse {
		slices.Reverse(results)
	}
	return evaluate(suite, results)
}

// Runner is the part of sandbox.Runner that verify needs.
type Runner interface {
	RunSpec(ctx context.Context, spec plugin.RunSpec, p plugin.Project, stdin []byte) ([]byte, error)
}

// RunInputs runs proj once in r with a fresh nonce on the given inputs, in
// order, and returns one result per input. Only inputs reach the sandbox. A
// compile, sandbox or output-parsing error is returned as is.
func RunInputs(ctx context.Context, r Runner, lang plugin.Language, proj plugin.Project, inputs [][]json.RawMessage) ([]gocode.Result, error) {
	nonce, err := newNonce()
	if err != nil {
		return nil, err
	}
	suite := make(vector.Suite, len(inputs))
	for i, in := range inputs {
		suite[i] = vector.Vector{Input: in}
	}
	stdin, err := buildStdin(nonce, suite)
	if err != nil {
		return nil, err
	}
	stdout, err := r.RunSpec(ctx, lang.Spec(), proj, stdin)
	if err != nil {
		return nil, fmt.Errorf("run sandbox: %w", err)
	}
	results, err := plugin.ParseResults(stdout, nonce)
	if err != nil {
		return nil, fmt.Errorf("parse results: %w", err)
	}
	return results, nil
}

// Describe renders a harness result as text that is equal exactly when two
// results are equal: "error: <text>", "failure <kind>" or "output <canonical
// array>".
func Describe(r gocode.Result) (string, error) {
	return describe(r.Output, r.Failure, r.Error)
}

// newNonce returns 16 random bytes as hex. The harness echoes it, which is how
// ParseResults rejects stray or accidentally duplicated output (not a hostile body; see CONTEXT.md).
func newNonce() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("random nonce: %w", err)
	}
	return hex.EncodeToString(b), nil
}

// buildStdin encodes the harness request from the vectors' inputs only; the
// expectations never reach the sandbox.
func buildStdin(nonce string, suite vector.Suite) ([]byte, error) {
	type vec struct {
		Input []json.RawMessage `json:"input"`
	}
	req := struct {
		Nonce   string `json:"nonce"`
		Vectors []vec  `json:"vectors"`
	}{Nonce: nonce, Vectors: make([]vec, 0, len(suite))}
	for _, v := range suite {
		req.Vectors = append(req.Vectors, vec{Input: v.Input})
	}
	b, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("encode harness request: %w", err)
	}
	return b, nil
}

// Evaluate compares results to the suite in order and returns the behavior
// hash and the failing vectors. It is the exported form of the comparison Verify
// uses, for checking a body locally before it is stored.
func Evaluate(suite vector.Suite, results []gocode.Result) (string, []VectorFailure, error) {
	return evaluate(suite, results)
}

// evaluate compares results to the suite in order. It returns the behavior
// hash and the failing vectors. A result count different from the vector
// count is an error.
func evaluate(suite vector.Suite, results []gocode.Result) (string, []VectorFailure, error) {
	if len(results) != len(suite) {
		return "", nil, fmt.Errorf("harness returned %d results for %d vectors", len(results), len(suite))
	}
	var fails []VectorFailure
	for i, v := range suite {
		f, err := compare(v, results[i])
		if err != nil {
			return "", nil, err
		}
		if f != nil {
			fails = append(fails, *f)
		}
	}
	hash, err := behaviorHash(results)
	if err != nil {
		return "", nil, err
	}
	return hash, fails, nil
}

// compare returns nil when got matches the vector's expectation, otherwise
// the failure. Values are compared as canonical JSON. An error result never
// matches.
func compare(v vector.Vector, got gocode.Result) (*VectorFailure, error) {
	want, err := describe(v.Expect.Output, v.Expect.Failure, "")
	if err != nil {
		return nil, err
	}
	have, err := describe(got.Output, got.Failure, got.Error)
	if err != nil {
		return nil, err
	}
	if got.Error == "" && want == have {
		return nil, nil
	}
	return &VectorFailure{Name: v.Name, Expected: want, Actual: have}, nil
}

// describe renders a result as text that is equal exactly when the results
// are equal: "error: <text>", "failure <kind>" or "output <canonical array>".
func describe(output []json.RawMessage, failure, errText string) (string, error) {
	switch {
	case errText != "":
		return "error: " + errText, nil
	case failure != "":
		return "failure " + failure, nil
	}
	arr, err := outputArray(output)
	if err != nil {
		return "", fmt.Errorf("encode output: %w", err)
	}
	canon, err := Canonical(arr)
	if err != nil {
		return "", err
	}
	return "output " + canon, nil
}

func outputArray(items []json.RawMessage) (json.RawMessage, error) {
	if items == nil {
		items = []json.RawMessage{}
	}
	return json.Marshal(items)
}

// behaviorHash is the lowercase hex sha256 of the canonical JSON (sorted keys,
// normalized numbers, no whitespace) of the array of result objects in vector
// order. Each element is the harness result as {"output":[...]},
// {"failure":"..."} or {"error":"..."}.
func behaviorHash(results []gocode.Result) (string, error) {
	if results == nil {
		results = []gocode.Result{}
	}
	raw, err := json.Marshal(results)
	if err != nil {
		return "", fmt.Errorf("encode results: %w", err)
	}
	canon, err := Canonical(raw)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256([]byte(canon))
	return hex.EncodeToString(sum[:]), nil
}

// Canonical re-encodes JSON with sorted object keys and normalized numbers, so
// key order, whitespace and number formatting never decide a comparison.
// Integer literals are kept as written; other numbers go through float64.
func Canonical(raw json.RawMessage) (string, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return "", fmt.Errorf("decode json: %w", err)
	}
	if dec.More() {
		return "", errors.New("decode json: trailing data")
	}
	b, err := json.Marshal(normalize(v))
	if err != nil {
		return "", fmt.Errorf("encode json: %w", err)
	}
	return string(b), nil
}

func normalize(v any) any {
	switch x := v.(type) {
	case json.Number:
		return normNumber(x)
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = normalize(e)
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, e := range x {
			out[k] = normalize(e)
		}
		return out
	}
	return v
}

// normNumber gives every number one spelling. Integer literals are kept as
// written, except -0 which is 0. Other literals go through float64: an integral
// value becomes its exact integer digits at any magnitude (so 1e20, 1e+21 and
// the long digit forms agree, as encoding/json prints the former), -0 and 0.0
// become 0, and the rest use the shortest round-trip form.
func normNumber(n json.Number) json.Number {
	lit := n.String()
	if !strings.ContainsAny(lit, ".eE") {
		if lit == "-0" {
			return "0"
		}
		return n
	}
	f, err := strconv.ParseFloat(lit, 64)
	if err != nil {
		return n
	}
	if f == math.Trunc(f) {
		i, _ := new(big.Float).SetFloat64(f).Int(nil)
		return json.Number(i.String())
	}
	return json.Number(strconv.FormatFloat(f, 'g', -1, 64))
}
