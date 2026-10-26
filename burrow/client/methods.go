package client

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"unicode"

	"github.com/TeamGopher/burrow/contract"
	"github.com/TeamGopher/burrow/vector"
)

var (
	ok200    = []int{http.StatusOK}
	ok200202 = []int{http.StatusOK, http.StatusAccepted}
)

// healthResult is the body of GET /healthz.
type healthResult struct {
	Status string `json:"status"`
}

func (h *healthResult) validate() error {
	if h.Status != "ok" {
		return bad("status is not ok")
	}
	return nil
}

// escapeKey encodes a key as one path segment: "/" becomes %2F and "@" becomes %40.
func escapeKey(key string) string {
	return strings.ReplaceAll(url.PathEscape(key), "@", "%40")
}

// escapeSegments encodes each "/"-separated part of s and keeps the slashes.
func escapeSegments(s string) string {
	parts := strings.Split(s, "/")
	for i, p := range parts {
		parts[i] = url.PathEscape(p)
	}
	return strings.Join(parts, "/")
}

// paths returns the decoded path and its encoding for a raw (already encoded) path.
func paths(raw string) (string, string) {
	p, err := url.PathUnescape(raw)
	if err != nil {
		return raw, ""
	}
	return p, raw
}

// Health calls GET /healthz (no token). The body must be exactly {"status":"ok"}. Retried on 502 and transport
// errors.
func (c *Client) Health(ctx context.Context) error {
	var out healthResult
	_, err := c.do(ctx, "GET /healthz", http.MethodGet, "/healthz", "", nil, c.timeouts.health, true, ok200, &out)
	return err
}

// Lookup calls POST /v1/lookup without vectors (the legacy mode): exact intent key only, so the outcome is exact or
// none and Gate is "legacy". lang "" is omitted (the server defaults to go). The result's Contract is the stored
// one. A legacy hit was verified against the stored suite, not against the caller's vectors; LookupWithVectors is
// the gate. Retried on 429, 502 and transport errors.
func (c *Client) Lookup(ctx context.Context, ct contract.Contract, lang string) (*LookupResult, error) {
	body := struct {
		Contract contract.Contract `json:"contract"`
		Lang     string            `json:"lang,omitempty"`
	}{wireContract(ct), lang}
	out := new(legacyLookup)
	if _, err := c.do(ctx, "POST /v1/lookup", http.MethodPost, "/v1/lookup", "", body, c.timeouts.lookup, true, ok200, out); err != nil {
		return nil, err
	}
	return &out.LookupResult, nil
}

// maxLookupVectors is the server's cap on the vectors of one gate lookup.
const maxLookupVectors = 64

// lookupVector is a vector as a gate lookup sends it: an empty name or category is omitted (the server applies its
// defaults).
type lookupVector struct {
	Name     string            `json:"name,omitempty"`
	Category string            `json:"category,omitempty"`
	Input    []json.RawMessage `json:"input"`
	Expect   vector.Expect     `json:"expect"`
}

// LookupWithVectors calls POST /v1/lookup with the requester's vectors (the gate mode): every candidate is run
// against them in the sandbox and the answer is hit or miss with its trail.
//
// The request is checked first (1 to 64 vectors, each with one input per contract input; Burrow and Pin both set or
// both empty and well formed; Lang "" or "go"), and a refusal is an *ArgumentError with nothing sent.
//
// A hit's bundle is checked against req.Contract: InputMap and OutputMap are permutations of its input and output
// indexes that pair equal types. A hit must also agree with itself and its trail: the contract, the root body (its
// sha256 is root.content_hash), the bundle id and bv1 version, exactly two plain files (body.go as the root and types.go
// as the glue, root first) and a passing trail candidate for the winner.
//
// A bundle with helpers is checked further. The ids are sorted and unique, each intent hash appears once and none is
// the root's, each contract is the one its id names, the import paths are burrowfn/h/<hash>, and the requires name
// entries without a cycle and at most 4 levels deep. Each version is the Merkle version of the content hash and the
// (hash, version) pairs of the requires. Each helper has exactly two files at h/<hash>/, and the helper body's sha256,
// once its package clause is main again, is its content_hash. The rendering's pins are the direct entries.
//
// A miss's candidates must fit its reason. Any violation is ErrProtocol. The call is retried on 429 (the server allows
// two gate lookups at a time and answers a third with Retry-After), 502 and transport errors, 7 minutes per attempt; a
// repeat only adds a trail row.
func (c *Client) LookupWithVectors(ctx context.Context, req LookupRequest) (*GateResult, error) {
	if err := checkLookupRequest(req); err != nil {
		return nil, err
	}
	vs := make([]lookupVector, len(req.Vectors))
	for i, v := range req.Vectors {
		in := v.Input
		if in == nil {
			in = []json.RawMessage{}
		}
		vs[i] = lookupVector{v.Name, v.Category, in, v.Expect}
	}
	body := struct {
		Contract contract.Contract `json:"contract"`
		Lang     string            `json:"lang,omitempty"`
		Vectors  []lookupVector    `json:"vectors"`
		Burrow   string            `json:"burrow,omitempty"`
		Pin      string            `json:"pin,omitempty"`
	}{wireContract(req.Contract), req.Lang, vs, req.Burrow, req.Pin}
	out := &gateReply{want: req.Contract}
	if _, err := c.do(ctx, "POST /v1/lookup", http.MethodPost, "/v1/lookup", "", body, c.timeouts.lookup, true, ok200, out); err != nil {
		return nil, err
	}
	return &out.GateResult, nil
}

// checkLookupRequest refuses a gate lookup the server would refuse for its shape. The vectors' values are left to
// the server, which validates them against the contract.
func checkLookupRequest(req LookupRequest) error {
	switch n := len(req.Vectors); {
	case n == 0:
		return &ArgumentError{"vectors", "must hold at least one vector"}
	case n > maxLookupVectors:
		return &ArgumentError{"vectors", "must hold at most 64 vectors"}
	}
	for i, v := range req.Vectors {
		if len(v.Input) != len(req.Contract.Inputs) {
			return &ArgumentError{"vectors", fmt.Sprintf("[%d] input count does not match the contract inputs", i)}
		}
	}
	switch {
	case req.Lang != "" && req.Lang != "go":
		return &ArgumentError{"lang", `must be "" or "go" with vectors`}
	case req.Burrow != "" && req.Pin == "":
		return &ArgumentError{"pin", "must be given together with burrow"}
	case req.Pin != "" && req.Burrow == "":
		return &ArgumentError{"burrow", "must be given together with pin"}
	case req.Burrow != "" && !bundleIDRe.MatchString(req.Burrow):
		return &ArgumentError{"burrow", "is not a bundle id (<intent path>@<64 lowercase hex>)"}
	case req.Pin != "" && !bundleVersionRe.MatchString(req.Pin):
		return &ArgumentError{"pin", "is not a bundle version (bv1- and 64 lowercase hex)"}
	}
	return nil
}

// Store calls POST /v1/store. It is never retried: a store can run a sandbox verification and a 502 can follow a
// partial write. Lang "" and a nil Provenance are omitted; a malformed Provenance is an *ArgumentError with nothing
// sent, and so are Helpers that are more than 8, malformed or repeated. A stale pin is an ErrConflict (409: "helper
// <12 hex> is not the served version; look it up again"; look the helper up again and retry), as is a helper that changed
// during verification.
func (c *Client) Store(ctx context.Context, req StoreRequest) (*StoreResult, error) {
	if err := checkProvenance(req.Provenance); err != nil {
		return nil, err
	}
	if err := checkStoreHelpers(req); err != nil {
		return nil, err
	}
	body := struct {
		Contract   contract.Contract `json:"contract"`
		Vectors    vector.Suite      `json:"vectors"`
		Body       string            `json:"body"`
		Lang       string            `json:"lang,omitempty"`
		Provenance *Provenance       `json:"provenance,omitempty"`
		Helpers    []HelperRef       `json:"helpers,omitempty"`
	}{wireContract(req.Contract), wireSuite(req.Vectors), req.Body, req.Lang, req.Provenance, req.Helpers}
	out := new(StoreResult)
	if _, err := c.do(ctx, "POST /v1/store", http.MethodPost, "/v1/store", "", body, c.timeouts.store, false, ok200, out); err != nil {
		return nil, err
	}
	return out, nil
}

// maxArgBytes caps a key, language or id (the server's own key limit is 512 bytes).
const maxArgBytes = 1024

// checkKey refuses a key that cannot travel as one safe path segment.
func checkKey(key string) error {
	if key == "" || key == "." || key == ".." {
		return &ArgumentError{"key", "must not be empty, \".\" or \"..\""}
	}
	if len(key) > maxArgBytes {
		return &ArgumentError{"key", "is longer than 1024 bytes"}
	}
	if unsafeText(key) {
		return &ArgumentError{"key", "must not contain control characters or backslashes"}
	}
	return nil
}

// checkLang refuses a language whose "/"-separated parts include an empty one, "." or "..", or that contains
// control characters or backslashes.
func checkLang(lang string) error {
	if lang == "" {
		return &ArgumentError{"lang", "must not be empty"}
	}
	for _, part := range strings.Split(lang, "/") {
		if part == "" || part == "." || part == ".." {
			return &ArgumentError{"lang", "must not have an empty, \".\" or \"..\" part"}
		}
	}
	if len(lang) > maxArgBytes {
		return &ArgumentError{"lang", "is longer than 1024 bytes"}
	}
	if unsafeText(lang) {
		return &ArgumentError{"lang", "must not contain control characters or backslashes"}
	}
	return nil
}

func checkID(id string) error {
	if id == "" || id == "." || id == ".." {
		return &ArgumentError{"id", "must not be empty, \".\" or \"..\""}
	}
	if len(id) > maxArgBytes {
		return &ArgumentError{"id", "is longer than 1024 bytes"}
	}
	if unsafeText(id) {
		return &ArgumentError{"id", "must not contain control characters or backslashes"}
	}
	return nil
}

func unsafeText(s string) bool {
	return strings.ContainsFunc(s, func(r rune) bool { return unicode.IsControl(r) || r == '\\' })
}

// GetFunction calls GET /v1/functions/{key}/{lang}. lang must not be empty; it may contain "/". Retried on 429,
// 502 and transport errors.
func (c *Client) GetFunction(ctx context.Context, key, lang string) (*FunctionResult, error) {
	if err := checkKey(key); err != nil {
		return nil, err
	}
	if err := checkLang(lang); err != nil {
		return nil, err
	}
	p, raw := paths("/v1/functions/" + escapeKey(key) + "/" + escapeSegments(lang))
	out := new(FunctionResult)
	if _, err := c.do(ctx, "GET /v1/functions/{key}/{lang}", http.MethodGet, p, raw, nil, c.timeouts.other, true, ok200, out); err != nil {
		return nil, err
	}
	return out, nil
}

// Vectors calls GET /v1/functions/{key}/vectors. Retried on 429, 502 and transport errors.
func (c *Client) Vectors(ctx context.Context, key string) (*VectorsResult, error) {
	if err := checkKey(key); err != nil {
		return nil, err
	}
	p, raw := paths("/v1/functions/" + escapeKey(key) + "/vectors")
	out := new(VectorsResult)
	if _, err := c.do(ctx, "GET /v1/functions/{key}/vectors", http.MethodGet, p, raw, nil, c.timeouts.other, true, ok200, out); err != nil {
		return nil, err
	}
	return out, nil
}

// ConfirmVectors calls POST /v1/functions/{key}/vectors/confirm with the digest read from Vectors. A repeat confirm
// answers 200, so it is retried on 429, 502 and transport errors.
func (c *Client) ConfirmVectors(ctx context.Context, key, suiteSHA256 string) (*ConfirmResult, error) {
	if err := checkKey(key); err != nil {
		return nil, err
	}
	p, raw := paths("/v1/functions/" + escapeKey(key) + "/vectors/confirm")
	body := struct {
		SuiteSHA256 string `json:"suite_sha256"`
	}{suiteSHA256}
	out := new(ConfirmResult)
	if _, err := c.do(ctx, "POST /v1/functions/{key}/vectors/confirm", http.MethodPost, p, raw, body, c.timeouts.other, true, ok200, out); err != nil {
		return nil, err
	}
	return out, nil
}

// Build calls POST /v1/build: translate the function's verified Go rendering into lang. 200 means verified on the
// spot, 202 a queued job. A repeat POST returns the existing job, so it is retried on 429, 502 and transport errors.
func (c *Client) Build(ctx context.Context, key, lang string) (*BuildStart, error) {
	body := struct {
		Key  string `json:"key"`
		Lang string `json:"lang"`
	}{key, lang}
	out := new(BuildStart)
	if _, err := c.do(ctx, "POST /v1/build", http.MethodPost, "/v1/build", "", body, c.timeouts.other, true, ok200202, out); err != nil {
		return nil, err
	}
	return out, nil
}

// Generate calls POST /v1/generate. Lang "" is sent as "go". A nil Vectors lets the model propose them; a non-nil
// empty suite is sent as [] (the server answers 400). Correlation "" and a nil Provenance are omitted; a malformed
// Provenance is an *ArgumentError with nothing sent. 200 means already verified, 202 a queued job; a repeat POST returns the existing job, so it is retried on 429, 502 and
// transport errors.
func (c *Client) Generate(ctx context.Context, req GenerateRequest) (*GenerateStart, error) {
	if err := checkProvenance(req.Provenance); err != nil {
		return nil, err
	}
	lang := req.Lang
	if lang == "" {
		lang = "go"
	}
	body := struct {
		Contract    contract.Contract `json:"contract"`
		Lang        string            `json:"lang"`
		Vectors     *vector.Suite     `json:"vectors,omitempty"`
		Correlation string            `json:"correlation,omitempty"`
		Provenance  *Provenance       `json:"provenance,omitempty"`
	}{Contract: wireContract(req.Contract), Lang: lang, Correlation: req.Correlation, Provenance: req.Provenance}
	if req.Vectors != nil {
		v := wireSuite(req.Vectors)
		body.Vectors = &v
	}
	out := new(GenerateStart)
	if _, err := c.do(ctx, "POST /v1/generate", http.MethodPost, "/v1/generate", "", body, c.timeouts.other, true, ok200202, out); err != nil {
		return nil, err
	}
	return out, nil
}

// BuildStatus calls GET /v1/builds/{id}. The id is path-escaped and not validated here. Retried on 429, 502 and
// transport errors.
func (c *Client) BuildStatus(ctx context.Context, id string) (*BuildStatus, error) {
	if err := checkID(id); err != nil {
		return nil, err
	}
	p, raw := paths("/v1/builds/" + url.PathEscape(id))
	out := new(BuildStatus)
	if _, err := c.do(ctx, "GET /v1/builds/{id}", http.MethodGet, p, raw, nil, c.timeouts.other, true, ok200, out); err != nil {
		return nil, err
	}
	return out, nil
}

// checkProvenance refuses a provenance the server would refuse, with the patterns of catalog/provenance.go.
func checkProvenance(p *Provenance) error {
	switch {
	case p == nil:
		return nil
	case !provNameRe.MatchString(p.Project):
		return &ArgumentError{"provenance", "project must be 1 to 64 of A-Z a-z 0-9 . _ - starting with a letter or digit"}
	case !provRunRe.MatchString(p.RunID):
		return &ArgumentError{"provenance", "run_id must be 1 to 64 of A-Z a-z 0-9 . _ : - starting with a letter or digit"}
	case !provNameRe.MatchString(p.LeafID):
		return &ArgumentError{"provenance", "leaf_id must be 1 to 64 of A-Z a-z 0-9 . _ - starting with a letter or digit"}
	}
	return nil
}

// ArgumentError is an argument that cannot be sent safely or that the server would refuse for its shape. Name is
// "key", "lang", "id", "vectors", "burrow", "pin" or "provenance"; the value is never repeated.
type ArgumentError struct{ Name, Reason string }

func (e *ArgumentError) Error() string { return "burrow: " + e.Name + " " + e.Reason }
