package client

import (
	"context"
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

// Lookup calls POST /v1/lookup. lang "" is omitted (the server defaults to go). The result's Contract is the stored
// one. Retried on 429, 502 and transport errors.
func (c *Client) Lookup(ctx context.Context, ct contract.Contract, lang string) (*LookupResult, error) {
	body := struct {
		Contract contract.Contract `json:"contract"`
		Lang     string            `json:"lang,omitempty"`
	}{wireContract(ct), lang}
	out := new(LookupResult)
	if _, err := c.do(ctx, "POST /v1/lookup", http.MethodPost, "/v1/lookup", "", body, c.timeouts.lookup, true, ok200, out); err != nil {
		return nil, err
	}
	return out, nil
}

// Store calls POST /v1/store. It is never retried: a store can run a sandbox verification and a 502 can follow a
// partial write. Lang "" is omitted.
func (c *Client) Store(ctx context.Context, req StoreRequest) (*StoreResult, error) {
	body := struct {
		Contract contract.Contract `json:"contract"`
		Vectors  vector.Suite      `json:"vectors"`
		Body     string            `json:"body"`
		Lang     string            `json:"lang,omitempty"`
	}{wireContract(req.Contract), wireSuite(req.Vectors), req.Body, req.Lang}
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
// empty suite is sent as [] (the server answers 400). Correlation "" is omitted. 200 means already verified, 202 a
// queued job; a repeat POST returns the existing job, so it is retried on 429, 502 and transport errors.
func (c *Client) Generate(ctx context.Context, req GenerateRequest) (*GenerateStart, error) {
	lang := req.Lang
	if lang == "" {
		lang = "go"
	}
	body := struct {
		Contract    contract.Contract `json:"contract"`
		Lang        string            `json:"lang"`
		Vectors     *vector.Suite     `json:"vectors,omitempty"`
		Correlation string            `json:"correlation,omitempty"`
	}{Contract: wireContract(req.Contract), Lang: lang, Correlation: req.Correlation}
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

// ArgumentError is a key, language or id that cannot be sent safely. Name is "key", "lang" or "id"; the value is
// never repeated.
type ArgumentError struct{ Name, Reason string }

func (e *ArgumentError) Error() string { return "burrow: " + e.Name + " " + e.Reason }
