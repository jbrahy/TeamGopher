package server

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"os"
	"runtime/debug"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/TeamGopher/burrow/build"
	"github.com/TeamGopher/burrow/catalog"
	"github.com/TeamGopher/burrow/contract"
	"github.com/TeamGopher/burrow/gate"
	"github.com/TeamGopher/burrow/plugin/gocode"
	"github.com/TeamGopher/burrow/plugin/langs"
	"github.com/TeamGopher/burrow/sandbox"
	"github.com/TeamGopher/burrow/vector"
	"github.com/TeamGopher/burrow/verify"
)

const (
	// MaxBodyBytes is the largest request body the HTTP API accepts.
	MaxBodyBytes = 4 << 20

	handlerTimeout  = 6 * time.Minute
	shutdownGrace   = 10 * time.Second
	minTokenBytes   = 32
	maxTokenBytes   = 4096
	maxCompileBytes = 2048
	maxMessageBytes = 1024
	maxKeyBytes     = 512
	retryAfter      = "30"
	vectorsSuffix   = "/vectors"
	keyRoute        = "GET /v1/functions/{key}/{lang}"
	vectorsRoute    = "GET /v1/functions/{key}/vectors"
	confirmSuffix   = "/vectors/confirm"
	confirmRoute    = "POST /v1/functions/{key}/vectors/confirm"
)

// API is what the HTTP handler needs from the service. *Service implements it.
// An API that also has LangNames() []string decides which language suffixes
// GET /v1/functions accepts; otherwise the registered languages do.
type API interface {
	LookupExact(ctx context.Context, c contract.Contract, lang string) (LookupResult, error)
	LookupGate(ctx context.Context, in GateInput) (GateResult, error)
	Store(ctx context.Context, in StoreInput) (StoreResult, error)
	Get(ctx context.Context, ref, lang string) (key string, info RenderingInfo, found bool, err error)
	VectorsInfo(ctx context.Context, ref string) (key string, suite vector.Suite, info catalog.SuiteInfo, err error)
	StartGenerate(ctx context.Context, in GenerateInput) (GenerateStartInfo, error)
	ConfirmVectors(ctx context.Context, ref, digest, by string) (ConfirmInfo, error)
	StartBuild(ctx context.Context, ref, lang string) (BuildStart, error)
	BuildStatus(ctx context.Context, id string) (BuildInfo, error)
}

// NewHandler returns the HTTP API over api. Every route except GET /healthz
// requires the bearer token. One line per request goes to logger: route,
// status, duration, remote address and request id, never bodies, keys or the
// token.
func NewHandler(api API, token string, logger *log.Logger) http.Handler {
	h := &handler{api: api, logger: logger, digest: sha256.Sum256([]byte(token))}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", h.healthz)
	mux.HandleFunc("POST /v1/lookup", h.lookup)
	mux.HandleFunc("POST /v1/store", h.store)
	mux.HandleFunc("GET /v1/functions/{rest...}", h.get)
	mux.HandleFunc("POST /v1/build", h.build)
	mux.HandleFunc("GET /v1/builds/{id}", h.buildStatus)
	mux.HandleFunc("POST /v1/generate", h.generate)
	mux.HandleFunc("POST /v1/functions/{rest...}", h.postFunctions)
	mux.HandleFunc("/", h.fallback)
	h.mux = mux
	return h
}

type handler struct {
	api    API
	logger *log.Logger
	digest [sha256.Size]byte
	mux    *http.ServeMux
}

// recorder captures the status and error class of a response for the log.
type recorder struct {
	http.ResponseWriter
	status int
	class  string
}

func (r *recorder) WriteHeader(code int) {
	if r.status == 0 {
		r.status = code
	}
	r.ResponseWriter.WriteHeader(code)
}

func (r *recorder) Write(p []byte) (int, error) {
	if r.status == 0 {
		r.status = http.StatusOK
	}
	return r.ResponseWriter.Write(p)
}

func (r *recorder) Unwrap() http.ResponseWriter { return r.ResponseWriter }

func (h *handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	id := requestID()
	rec := &recorder{ResponseWriter: w}
	hd := w.Header()
	hd.Set("Content-Type", "application/json; charset=utf-8")
	hd.Set("Cache-Control", "no-store")
	hd.Set("X-Content-Type-Options", "nosniff")
	hd.Set("X-Request-Id", id)
	_, pattern := h.mux.Handler(r)
	label := routeLabel(pattern, r.Method, r.URL.Path)
	defer func() {
		if p := recover(); p != nil {
			rec.class = "panic"
			h.logger.Printf("panic id=%s route=%s\n%s", id, label, debug.Stack())
			if rec.status == 0 {
				writeError(rec, http.StatusInternalServerError, "internal", "internal error")
			}
		}
		class := ""
		if rec.class != "" {
			class = " class=" + rec.class
		}
		h.logger.Printf("%s %d %s %s id=%s%s", label, rec.status, time.Since(start).Round(time.Millisecond), r.RemoteAddr, id, class)
	}()
	if pattern != "GET /healthz" && !h.authorized(r) {
		rec.Header().Set("WWW-Authenticate", "Bearer")
		rec.class = "unauthorized"
		writeError(rec, http.StatusUnauthorized, "unauthorized", "missing or invalid bearer token")
		return
	}
	ctx, cancel := context.WithTimeout(WithRequestID(r.Context(), id), handlerTimeout)
	defer cancel()
	h.mux.ServeHTTP(rec, r.WithContext(ctx))
}

func routeLabel(pattern, method, path string) string {
	switch pattern {
	case "", "/":
		switch method {
		case "GET", "POST", "PUT", "PATCH", "DELETE", "HEAD", "OPTIONS":
			return method + " -"
		}
		return "OTHER -"
	case "GET /v1/functions/{rest...}":
		if strings.HasSuffix(path, vectorsSuffix) {
			return vectorsRoute
		}
		return keyRoute
	case "POST /v1/functions/{rest...}":
		if strings.HasSuffix(path, confirmSuffix) {
			return confirmRoute
		}
		return "POST -"
	}
	return pattern
}

func (h *handler) authorized(r *http.Request) bool {
	v := r.Header.Get("Authorization")
	i := strings.IndexAny(v, " \t")
	if i < 0 || !strings.EqualFold(v[:i], "Bearer") {
		return false
	}
	tok := v[i+1:]
	got := sha256.Sum256([]byte(tok))
	return subtle.ConstantTimeCompare(got[:], h.digest[:]) == 1
}

func requestID() string {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return "0000000000000000"
	}
	return hex.EncodeToString(b)
}

type errorBody struct {
	Error struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	b, err := json.Marshal(v)
	if err != nil {
		panic(fmt.Sprintf("encode response: %v", err))
	}
	w.WriteHeader(status)
	w.Write(append(b, '\n'))
}

func writeError(w http.ResponseWriter, status int, code, msg string) {
	var e errorBody
	e.Error.Code, e.Error.Message = code, msg
	writeJSON(w, status, e)
}

func setClass(w http.ResponseWriter, class string) {
	if r, ok := w.(*recorder); ok {
		r.class = class
	}
}

func (h *handler) fallback(w http.ResponseWriter, r *http.Request) {
	allow := ""
	switch p := r.URL.Path; {
	case strings.HasPrefix(p, "/v1/functions/") && strings.HasSuffix(p, confirmSuffix):
		allow = "GET, POST"
	case p == "/healthz" || strings.HasPrefix(p, "/v1/functions/"):
		allow = "GET"
	case p == "/v1/lookup" || p == "/v1/store" || p == "/v1/build" || p == "/v1/generate":
		allow = "POST"
	case strings.HasPrefix(p, "/v1/builds/") && len(p) > len("/v1/builds/"):
		allow = "GET"
	}
	switch {
	case allow != "":
		w.Header().Set("Allow", allow)
		setClass(w, "method_not_allowed")
		writeError(w, http.StatusMethodNotAllowed, "invalid_request", "method not allowed")
	default:
		setClass(w, "not_found")
		writeError(w, http.StatusNotFound, "not_found", "not found")
	}
}

func (h *handler) healthz(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

type renderingJSON struct {
	Lang         string `json:"lang"`
	Version      int    `json:"version"`
	Body         string `json:"body"`
	BehaviorHash string `json:"behavior_hash"`
	ContentHash  string `json:"content_hash"`
	VerifiedAt   string `json:"verified_at"`
	// Helpers are the direct helper pins and BundleVersion the bundle version, both only for a rendering with
	// helpers. The helpers' code is never part of a rendering object; a pinned gate lookup returns it.
	Helpers       []HelperRef `json:"helpers,omitempty"`
	BundleVersion string      `json:"bundle_version,omitempty"`
}

func renderingOf(r *RenderingInfo) *renderingJSON {
	if r == nil {
		return nil
	}
	return &renderingJSON{
		Lang: r.Lang, Version: r.Version, Body: r.Body, BehaviorHash: r.BehaviorHash, ContentHash: r.ContentHash,
		VerifiedAt: r.VerifiedAt.UTC().Format(time.RFC3339), Helpers: r.Helpers, BundleVersion: r.BundleVersion,
	}
}

// suiteOf copies s with a nil Input turned into an empty one, so a zero-input
// vector serves "input":[] and never null.
func suiteOf(s vector.Suite) vector.Suite {
	if s == nil {
		return nil
	}
	out := make(vector.Suite, len(s))
	copy(out, s)
	for i := range out {
		if out[i].Input == nil {
			out[i].Input = []json.RawMessage{}
		}
	}
	return out
}

// contractOf copies c with nil lists turned into empty ones, so the JSON has
// arrays, never null.
func contractOf(c *contract.Contract) *contract.Contract {
	if c == nil {
		return nil
	}
	out := *c
	if out.Inputs == nil {
		out.Inputs = []contract.Param{}
	}
	for _, p := range []*[]string{&out.Outputs, &out.Effects, &out.Traits, &out.Failures} {
		if *p == nil {
			*p = []string{}
		}
	}
	return &out
}

// lookupRequest is the body of POST /v1/lookup. Vectors absent or null is the legacy mode.
type lookupRequest struct {
	Contract json.RawMessage `json:"contract"`
	Lang     *string         `json:"lang"`
	Vectors  json.RawMessage `json:"vectors"`
	Burrow   *string         `json:"burrow"`
	Pin      *string         `json:"pin"`
}

// lookupResponse is the answer of POST /v1/lookup in both modes. Gate is legacy or vectors; Result, Reason, Bundle
// and Trail are null in the legacy mode.
type lookupResponse struct {
	Gate       string             `json:"gate"`
	Result     *string            `json:"result"`
	Reason     *string            `json:"reason"`
	Bundle     *bundleJSON        `json:"bundle"`
	Trail      *gate.Trail        `json:"trail"`
	Outcome    string             `json:"outcome"`
	Key        *string            `json:"key"`
	Contract   *contract.Contract `json:"contract"`
	Rendering  *renderingJSON     `json:"rendering"`
	Considered []string           `json:"considered"`
	Eligible   bool               `json:"eligible"`

	AwaitingConfirmation bool `json:"awaiting_confirmation"`
}

// bundleJSON is the hit's bundle. Helpers is empty for a self-contained body.
type bundleJSON struct {
	ID         string             `json:"id"`
	Version    string             `json:"version"`
	Root       bundleRootJSON     `json:"root"`
	Files      []bundleFileJSON   `json:"files"`
	Helpers    []bundleHelperJSON `json:"helpers"`
	ParamOrder []string           `json:"param_order"`
	InputMap   []int              `json:"input_map"`
	OutputMap  []int              `json:"output_map"`
}

// bundleHelperJSON is one function of a bundle's closure.
type bundleHelperJSON struct {
	ID               string             `json:"id"`
	Version          string             `json:"version"`
	Key              string             `json:"key"`
	Contract         *contract.Contract `json:"contract"`
	Lang             string             `json:"lang"`
	RenderingVersion int                `json:"rendering_version"`
	BehaviorHash     string             `json:"behavior_hash"`
	ContentHash      string             `json:"content_hash"`
	ImportPath       string             `json:"import_path"`
	Direct           bool               `json:"direct"`
	Requires         []string           `json:"requires"`
}

type bundleRootJSON struct {
	Key              string             `json:"key"`
	Contract         *contract.Contract `json:"contract"`
	Lang             string             `json:"lang"`
	RenderingVersion int                `json:"rendering_version"`
	BehaviorHash     string             `json:"behavior_hash"`
	ContentHash      string             `json:"content_hash"`
}

type bundleFileJSON struct {
	Path    string `json:"path"`
	Role    string `json:"role"`
	Content string `json:"content"`
}

func (h *handler) lookup(w http.ResponseWriter, r *http.Request) {
	var req lookupRequest
	if !decodeExact(w, r, &req, "contract", "lang", "vectors", "burrow", "pin") {
		return
	}
	if len(req.Vectors) == 0 || string(req.Vectors) == "null" {
		if req.Burrow != nil || req.Pin != nil {
			writeInvalid(w, "burrow and pin require vectors")
			return
		}
		h.lookupLegacy(w, r, req)
		return
	}
	h.lookupGate(w, r, req)
}

// lookupLegacy answers a lookup without vectors: exact intent key only, never similar, considered always [].
func (h *handler) lookupLegacy(w http.ResponseWriter, r *http.Request, req lookupRequest) {
	lang, ok := requestLang(w, req.Lang)
	if !ok {
		return
	}
	c, ok := loadContract(w, req.Contract)
	if !ok {
		return
	}
	res, err := h.api.LookupExact(r.Context(), c, lang)
	if err != nil {
		replyError(w, r, err)
		return
	}
	out, err := legacyResponse(c, res)
	if err != nil {
		setClass(w, "upstream:inconsistent_state")
		writeError(w, http.StatusBadGateway, "upstream", "upstream failure")
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// legacyResponse builds the legacy-mode answer for the requester's contract c. An outcome other than exact or none
// is an error: the legacy mode has no other answer.
func legacyResponse(c contract.Contract, res LookupResult) (lookupResponse, error) {
	if res.Outcome != "exact" && res.Outcome != "none" {
		return lookupResponse{}, fmt.Errorf("legacy lookup outcome %q", res.Outcome)
	}
	out := lookupResponse{
		Gate: "legacy", Outcome: res.Outcome, Contract: contractOf(res.Contract), Rendering: renderingOf(res.Rendering),
		Considered: []string{}, Eligible: len(c.Effects) == 0 && (res.Contract == nil || len(res.Contract.Effects) == 0),
		AwaitingConfirmation: res.AwaitingConfirmation,
	}
	if res.Key != "" {
		out.Key = &res.Key
	}
	return out, nil
}

// LegacyLookupJSON returns the POST /v1/lookup answer for a legacy lookup of the requester's contract c, built by the
// handler's own builder (without the handler's trailing newline).
func LegacyLookupJSON(c contract.Contract, res LookupResult) ([]byte, error) {
	out, err := legacyResponse(c, res)
	if err != nil {
		return nil, err
	}
	return json.Marshal(out)
}

// GateLookupJSON returns the POST /v1/lookup answer for a gate result, built by the handler's own builder (without
// the handler's trailing newline).
func GateLookupJSON(res GateResult) ([]byte, error) {
	out, err := gateResponse(res)
	if err != nil {
		return nil, err
	}
	return json.Marshal(out)
}

// lookupGate answers a lookup with vectors: everything the request carries is validated before the service runs.
func (h *handler) lookupGate(w http.ResponseWriter, r *http.Request, req lookupRequest) {
	if req.Lang != nil && *req.Lang != langs.Default {
		writeInvalid(w, `vectors require lang "go"`)
		return
	}
	c, ok := loadContract(w, req.Contract)
	if !ok {
		return
	}
	var pin *gate.Pin
	if (req.Burrow == nil) != (req.Pin == nil) {
		writeInvalid(w, "burrow and pin must be given together")
		return
	}
	if req.Burrow != nil {
		p, err := gate.ParsePin(*req.Burrow, *req.Pin)
		if err != nil {
			replyError(w, r, err)
			return
		}
		pin = p
	}
	suite, err := gate.PrepareVectors(c, req.Vectors)
	if err != nil {
		replyError(w, r, err)
		return
	}
	res, err := h.api.LookupGate(r.Context(), GateInput{Contract: c, Vectors: suite, Pin: pin})
	if err != nil {
		replyError(w, r, err)
		return
	}
	out, err := gateResponse(res)
	if err != nil {
		setClass(w, "internal:gate_response")
		writeError(w, http.StatusInternalServerError, "internal", "internal error")
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// gateResponse builds the gate-mode answer: the trail with its stored id, considered in trail order, and for a hit
// the bundle and the legacy fields describing the winner.
func gateResponse(res GateResult) (lookupResponse, error) {
	o := res.Outcome
	tr := o.Trail
	tr.ID = res.TrailID
	if tr.Candidates == nil {
		tr.Candidates = []gate.TrailCandidate{}
	}
	if tr.CrossCheck != nil && tr.CrossCheck.Candidates == nil {
		cc := *tr.CrossCheck
		cc.Candidates = []string{}
		tr.CrossCheck = &cc
	}
	result := o.Result
	out := lookupResponse{
		Gate: "vectors", Result: &result, Trail: &tr, Outcome: "none", Considered: make([]string, 0, len(tr.Candidates)),
		Eligible: true, AwaitingConfirmation: res.AwaitingConfirmation,
	}
	for _, c := range tr.Candidates {
		out.Considered = append(out.Considered, c.Key)
	}
	switch o.Result {
	case "miss":
		reason := o.Reason
		out.Reason, out.Eligible = &reason, reason != "not_eligible"
		return out, nil
	case "hit":
	default:
		return lookupResponse{}, fmt.Errorf("gate result %q", o.Result)
	}
	if o.Winner == nil || o.Rendering == nil || o.BundleVersion == "" {
		return lookupResponse{}, errors.New("gate hit without a winner")
	}
	stored := contractOf(&o.Winner.Contract)
	files, err := gate.BundleFiles(o.Winner.Contract, []byte(o.Rendering.Body), o.Rendering.Helpers)
	if err != nil {
		return lookupResponse{}, err
	}
	key := o.Winner.Key.String()
	b := &bundleJSON{
		ID: gate.BundleID(o.Winner.Key), Version: o.BundleVersion,
		Root: bundleRootJSON{Key: key, Contract: stored, Lang: langs.Default, RenderingVersion: o.Rendering.Version,
			BehaviorHash: o.Rendering.BehaviorHash, ContentHash: o.Rendering.ContentHash},
		Files: make([]bundleFileJSON, 0, len(files)), Helpers: []bundleHelperJSON{}, ParamOrder: make([]string, 0, len(stored.Inputs)),
		InputMap: append([]int{}, o.Mapping.Input...), OutputMap: append([]int{}, o.Mapping.Output...),
	}
	for _, f := range files {
		b.Files = append(b.Files, bundleFileJSON{Path: f.Path, Role: f.Role, Content: string(f.Content)})
	}
	for _, in := range stored.Inputs {
		b.ParamOrder = append(b.ParamOrder, in.Name)
	}
	info := RenderingInfo{Lang: langs.Default, Version: o.Rendering.Version, Body: o.Rendering.Body,
		BehaviorHash: o.Rendering.BehaviorHash, ContentHash: o.Rendering.ContentHash, VerifiedAt: o.Rendering.VerifiedAt}
	if len(o.Rendering.Helpers) > 0 {
		b.Helpers = bundleHelpers(o.Rendering.Helpers)
		for _, hj := range b.Helpers {
			if hj.Direct {
				info.Helpers = append(info.Helpers, HelperRef{Burrow: hj.ID, Pin: hj.Version})
			}
		}
		info.BundleVersion = o.BundleVersion
	}
	out.Reason, out.Bundle, out.Key, out.Contract = nil, b, &key, stored
	out.Rendering = renderingOf(&info)
	if o.Winner.FoundBy == "exact" || (o.Winner.FoundBy == "pinned" && o.Winner.Key.Hash == tr.KeyHash) {
		out.Outcome = "exact"
	} else {
		out.Outcome = "similar"
	}
	return out, nil
}

// bundleHelpers describes the closure of a hit, sorted by bundle id.
func bundleHelpers(hs []gate.Helper) []bundleHelperJSON {
	ids := make(map[string]string, len(hs))
	for _, h := range hs {
		ids[h.Key.Hash] = gate.BundleID(h.Key)
	}
	out := make([]bundleHelperJSON, 0, len(hs))
	for _, h := range hs {
		e := bundleHelperJSON{ID: gate.BundleID(h.Key), Version: h.Pin, Key: h.Key.String(), Contract: contractOf(&h.Contract),
			Lang: langs.Default, RenderingVersion: h.Version, BehaviorHash: h.BehaviorHash, ContentHash: h.ContentHash,
			ImportPath: gocode.HelperImportPrefix + h.Key.Hash, Direct: h.Direct, Requires: []string{}}
		for _, r := range h.Requires {
			e.Requires = append(e.Requires, ids[r])
		}
		sort.Strings(e.Requires)
		out = append(out, e)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// provenanceJSON is the provenance object of store and generate requests and of their answers.
type provenanceJSON struct {
	Project string `json:"project"`
	RunID   string `json:"run_id"`
	LeafID  string `json:"leaf_id"`
}

// provenanceRecordJSON is one recorded provenance of a served rendering.
type provenanceRecordJSON struct {
	Project    string `json:"project"`
	RunID      string `json:"run_id"`
	LeafID     string `json:"leaf_id"`
	RecordedAt string `json:"recorded_at"`
}

func provenanceOf(p *catalog.Provenance) *provenanceJSON {
	if p == nil {
		return nil
	}
	return &provenanceJSON{Project: p.Project, RunID: p.RunID, LeafID: p.LeafID}
}

// loadProvenance parses the optional provenance object: absent or null is nil; otherwise exactly the three fields,
// each a string matching its pattern. Field names are exact. It writes a 400 and returns false on any problem.
func loadProvenance(w http.ResponseWriter, raw json.RawMessage) (*catalog.Provenance, bool) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, true
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil || fields == nil {
		writeInvalid(w, "provenance must be an object with project, run_id and leaf_id")
		return nil, false
	}
	for k := range fields {
		if k != "project" && k != "run_id" && k != "leaf_id" {
			writeInvalid(w, "provenance has an unknown field")
			return nil, false
		}
	}
	var p catalog.Provenance
	for _, f := range []struct {
		name string
		dst  *string
	}{{"project", &p.Project}, {"run_id", &p.RunID}, {"leaf_id", &p.LeafID}} {
		v, ok := fields[f.name]
		if !ok || json.Unmarshal(v, f.dst) != nil {
			writeInvalid(w, "provenance."+f.name+" is invalid")
			return nil, false
		}
	}
	if err := p.Validate(); err != nil {
		writeInvalid(w, err.Error())
		return nil, false
	}
	return &p, true
}

// loadHelpers parses the optional helpers array: absent, null and [] are no helpers; otherwise at most the service's
// cap of objects with exactly the string fields burrow and pin, names exact and each once. It writes a 400 and returns
// false on any problem. What the ids and pins mean is the service's to check.
func loadHelpers(w http.ResponseWriter, raw json.RawMessage) ([]HelperRef, bool) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, true
	}
	var entries []json.RawMessage
	if err := json.Unmarshal(raw, &entries); err != nil {
		writeInvalid(w, "helpers must be an array of objects with burrow and pin")
		return nil, false
	}
	if len(entries) > gate.MaxDirectHelpers {
		writeInvalid(w, fmt.Sprintf("helpers has more than %d entries", gate.MaxDirectHelpers))
		return nil, false
	}
	var out []HelperRef
	for i, e := range entries {
		var f map[string]json.RawMessage
		if err := json.Unmarshal(e, &f); err != nil || f == nil {
			writeInvalid(w, fmt.Sprintf("helpers[%d] must be an object with burrow and pin", i))
			return nil, false
		}
		if err := checkTopKeys(e, []string{"burrow", "pin"}); err != nil {
			writeInvalid(w, fmt.Sprintf("helpers[%d]: %v", i, err))
			return nil, false
		}
		var ref HelperRef
		for _, fld := range []struct {
			name string
			dst  *string
		}{{"burrow", &ref.Burrow}, {"pin", &ref.Pin}} {
			v, ok := f[fld.name]
			if !ok || json.Unmarshal(v, fld.dst) != nil {
				writeInvalid(w, fmt.Sprintf("helpers[%d].%s is malformed", i, fld.name))
				return nil, false
			}
		}
		out = append(out, ref)
	}
	return out, true
}

type failureJSON struct {
	Vector   string `json:"vector"`
	Expected string `json:"expected"`
	Actual   string `json:"actual"`
}

type storeResponse struct {
	Key        string          `json:"key"`
	Created    bool            `json:"created"`
	Status     string          `json:"status"`
	Version    int             `json:"version"`
	Behavior   string          `json:"behavior"`
	Embedded   bool            `json:"embedded"`
	Reused     bool            `json:"reused"`
	Served     bool            `json:"served"`
	Failures   []failureJSON   `json:"failures"`
	Provenance *provenanceJSON `json:"provenance"`
	// Helpers and BundleVersion are present only when the request declared helpers.
	Helpers       []HelperRef `json:"helpers,omitempty"`
	BundleVersion string      `json:"bundle_version,omitempty"`
}

func (h *handler) store(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Contract   json.RawMessage `json:"contract"`
		Vectors    json.RawMessage `json:"vectors"`
		Body       *string         `json:"body"`
		Lang       *string         `json:"lang"`
		Provenance json.RawMessage `json:"provenance"`
		Helpers    json.RawMessage `json:"helpers"`
	}
	if !decodeExact(w, r, &req, "contract", "vectors", "body", "lang", "provenance", "helpers") {
		return
	}
	lang, ok := requestLang(w, req.Lang)
	if !ok {
		return
	}
	c, ok := loadContract(w, req.Contract)
	if !ok {
		return
	}
	if len(req.Vectors) == 0 {
		writeInvalid(w, "vectors is required")
		return
	}
	suite, err := vector.Load(bytes.NewReader(req.Vectors))
	if err != nil {
		writeInvalid(w, "vectors: "+err.Error())
		return
	}
	if req.Body == nil {
		writeInvalid(w, "body is required")
		return
	}
	prov, ok := loadProvenance(w, req.Provenance)
	if !ok {
		return
	}
	helpers, ok := loadHelpers(w, req.Helpers)
	if !ok {
		return
	}
	res, err := h.api.Store(r.Context(), StoreInput{Contract: c, Vectors: suite, Body: []byte(*req.Body), Lang: lang, Provenance: prov, Helpers: helpers})
	if err != nil {
		replyError(w, r, err)
		return
	}
	if res.EmbedError != "" {
		setClass(w, "embed_failed:"+strings.ReplaceAll(res.EmbedError, " ", "_"))
	}
	out := storeResponse{
		Key: res.Key, Created: res.Created, Status: res.Status, Version: res.Version,
		Behavior: res.Behavior, Embedded: res.Embedded, Reused: res.Reused, Served: res.Served, Failures: []failureJSON{},
		Provenance: provenanceOf(res.Provenance), Helpers: res.Helpers, BundleVersion: res.BundleVersion,
	}
	for _, f := range res.Failures {
		out.Failures = append(out.Failures, failureJSON(f))
	}
	writeJSON(w, http.StatusOK, out)
}

func (h *handler) get(w http.ResponseWriter, r *http.Request) {
	rest := r.PathValue("rest")
	if _, ok := strings.CutSuffix(rest, vectorsSuffix); ok {
		h.vectors(w, r, rest)
		return
	}
	key, lang, ok := splitLangSuffix(rest, h.langNames())
	if !ok || key == "" || strings.Contains(key, "%") || !validKeyText(key) {
		setClass(w, "invalid_request")
		writeInvalid(w, badKeyMessage)
		return
	}
	k, info, found, err := h.api.Get(r.Context(), key, lang)
	if err != nil {
		replyError(w, r, err)
		return
	}
	if !found {
		setClass(w, "not_found")
		writeError(w, http.StatusNotFound, "not_found", "no verified "+lang+" rendering")
		return
	}
	out := getResponse{Key: k, Rendering: renderingOf(&info), Provenance: make([]provenanceRecordJSON, 0, len(info.Provenance))}
	for _, p := range info.Provenance {
		out.Provenance = append(out.Provenance, provenanceRecordJSON{Project: p.Project, RunID: p.RunID, LeafID: p.LeafID,
			RecordedAt: p.RecordedAt.UTC().Format(time.RFC3339)})
	}
	writeJSON(w, http.StatusOK, out)
}

// getResponse is the answer of GET /v1/functions/{key}/{lang}. Provenance is never null.
type getResponse struct {
	Key        string                 `json:"key"`
	Rendering  *renderingJSON         `json:"rendering"`
	Provenance []provenanceRecordJSON `json:"provenance"`
}

const badKeyMessage = "key must be path@prefix or a full hash, URL-encoded once, followed by /<lang> or /vectors"

// langNames returns the language names GET /v1/functions accepts. A name
// that is or ends in "/vectors" would collide with the vectors route and is
// never accepted.
func (h *handler) langNames() []string {
	names := langs.Names()
	if n, ok := h.api.(langNamer); ok {
		names = n.LangNames()
	}
	out := make([]string, 0, len(names))
	for _, n := range names {
		if n != "vectors" && !strings.HasSuffix(n, vectorsSuffix) {
			out = append(out, n)
		}
	}
	return out
}

// requestLang returns the request's language, "go" when absent. It writes a
// 400 and returns false for an empty one.
func requestLang(w http.ResponseWriter, lang *string) (string, bool) {
	if lang == nil {
		return langs.Default, true
	}
	if *lang == "" {
		writeInvalid(w, "lang must not be empty")
		return "", false
	}
	return *lang, true
}

type buildResponse struct {
	ID        *string        `json:"id"`
	Key       string         `json:"key"`
	Lang      string         `json:"lang"`
	Status    string         `json:"status"`
	Rendering *renderingJSON `json:"rendering"`
}

func (h *handler) build(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Key  *string `json:"key"`
		Lang *string `json:"lang"`
	}
	if !decodeRequest(w, r, &req) {
		return
	}
	if req.Key == nil || *req.Key == "" {
		writeInvalid(w, "key is required")
		return
	}
	if req.Lang == nil || *req.Lang == "" {
		writeInvalid(w, "lang is required")
		return
	}
	res, err := h.api.StartBuild(r.Context(), *req.Key, *req.Lang)
	if errors.Is(err, verify.ErrNoReference) {
		setClass(w, "conflict")
		writeError(w, http.StatusConflict, "conflict", "function has no verified go rendering to translate from")
		return
	}
	if err != nil {
		replyError(w, r, err)
		return
	}
	out := buildResponse{Key: res.Key, Lang: res.Lang, Status: res.Status, Rendering: renderingOf(res.Rendering)}
	if res.ID == "" {
		writeJSON(w, http.StatusOK, out)
		return
	}
	out.ID = &res.ID
	w.Header().Set("Location", "/v1/builds/"+res.ID)
	writeJSON(w, http.StatusAccepted, out)
}

type buildStatusResponse struct {
	ID         string         `json:"id"`
	Key        string         `json:"key"`
	Lang       string         `json:"lang"`
	Status     string         `json:"status"`
	Attempts   int            `json:"attempts"`
	Error      *buildError    `json:"error"`
	Rendering  *renderingJSON `json:"rendering"`
	CreatedAt  string         `json:"created_at"`
	FinishedAt *string        `json:"finished_at"`

	Kind            string          `json:"kind"`
	VectorsSource   *string         `json:"vectors_source"`
	VectorsProposed *int            `json:"vectors_proposed"`
	VectorsAccepted *int            `json:"vectors_accepted"`
	Correlation     *string         `json:"correlation"`
	History         []historyJSON   `json:"history"`
	Provenance      *provenanceJSON `json:"provenance"`
}

type historyJSON struct {
	Attempt    int    `json:"attempt"`
	Status     string `json:"status"`
	DurationMS int64  `json:"duration_ms"`
}

// nullable returns nil for an empty string, so the JSON has null.
func nullable(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

type buildError struct {
	Class string `json:"class"`
}

func (h *handler) buildStatus(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !buildIDRE.MatchString(id) {
		writeInvalid(w, "build id must be 32 lowercase hex characters")
		return
	}
	info, err := h.api.BuildStatus(r.Context(), id)
	if err != nil {
		replyError(w, r, err)
		return
	}
	out := buildStatusResponse{
		ID: info.ID, Key: info.Key, Lang: info.Lang, Status: info.Status, Attempts: info.Attempts,
		Rendering: renderingOf(info.Rendering), CreatedAt: info.CreatedAt.UTC().Format(time.RFC3339),
		Kind: info.Kind, VectorsSource: nullable(info.VectorsSource), Correlation: nullable(info.Correlation),
		VectorsProposed: info.VectorsProposed, VectorsAccepted: info.VectorsAccepted, History: []historyJSON{},
		Provenance: provenanceOf(info.Provenance),
	}
	for _, a := range info.History {
		out.History = append(out.History, historyJSON{Attempt: a.Attempt, Status: a.Status, DurationMS: a.Duration.Milliseconds()})
	}
	if info.Status == "failed" {
		class := info.ErrorClass
		if class == "" {
			class = "internal"
		}
		out.Error = &buildError{Class: class}
	}
	if info.FinishedAt != nil {
		f := info.FinishedAt.UTC().Format(time.RFC3339)
		out.FinishedAt = &f
	}
	writeJSON(w, http.StatusOK, out)
}

func (h *handler) vectors(w http.ResponseWriter, r *http.Request, rest string) {
	key, _ := strings.CutSuffix(rest, vectorsSuffix)
	if key == "" || strings.Contains(key, "%") || !validKeyText(key) {
		setClass(w, "invalid_request")
		writeInvalid(w, badKeyMessage)
		return
	}
	k, suite, info, err := h.api.VectorsInfo(r.Context(), key)
	if err != nil {
		replyError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, struct {
		Key         string       `json:"key"`
		Vectors     vector.Suite `json:"vectors"`
		Source      string       `json:"source"`
		Confirmed   bool         `json:"confirmed"`
		SuiteSHA256 string       `json:"suite_sha256"`
	}{k, suiteOf(suite), info.Source, info.Confirmed, info.Digest})
}

type generateResponse struct {
	ID            *string         `json:"id"`
	Key           string          `json:"key"`
	Lang          string          `json:"lang"`
	Kind          string          `json:"kind"`
	Status        string          `json:"status"`
	VectorsSource *string         `json:"vectors_source"`
	Rendering     *renderingJSON  `json:"rendering"`
	Correlation   *string         `json:"correlation"`
	Provenance    *provenanceJSON `json:"provenance"`
}

func (h *handler) generate(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Contract    json.RawMessage `json:"contract"`
		Lang        *string         `json:"lang"`
		Vectors     json.RawMessage `json:"vectors"`
		Correlation *string         `json:"correlation"`
		Provenance  json.RawMessage `json:"provenance"`
	}
	if !decodeExact(w, r, &req, "contract", "lang", "vectors", "correlation", "provenance") {
		return
	}
	if req.Lang == nil || *req.Lang == "" {
		writeInvalid(w, "lang is required")
		return
	}
	if *req.Lang != langs.Default {
		writeInvalid(w, "only go can be generated")
		return
	}
	c, ok := loadContract(w, req.Contract)
	if !ok {
		return
	}
	in := GenerateInput{Contract: c, Lang: *req.Lang}
	if len(req.Vectors) != 0 && string(req.Vectors) != "null" {
		suite, err := vector.Load(bytes.NewReader(req.Vectors))
		if err != nil {
			writeInvalid(w, "vectors: "+err.Error())
			return
		}
		if len(suite) == 0 {
			writeInvalid(w, "vectors must not be empty; omit them to let burrow propose vectors")
			return
		}
		in.Vectors = suite
	}
	if req.Correlation != nil {
		if *req.Correlation == "" {
			writeInvalid(w, "correlation must be 1 to 128 printable ascii characters without spaces")
			return
		}
		in.Correlation = *req.Correlation
	}
	if in.Provenance, ok = loadProvenance(w, req.Provenance); !ok {
		return
	}
	res, err := h.api.StartGenerate(r.Context(), in)
	if err != nil {
		replyError(w, r, err)
		return
	}
	out := generateResponse{
		Key: res.Key, Lang: res.Lang, Kind: "generate", Status: res.Status, VectorsSource: nullable(res.VectorsSource),
		Correlation: nullable(res.Correlation), Provenance: provenanceOf(in.Provenance),
	}
	if res.ID != "" {
		out.ID = &res.ID
	}
	switch {
	case res.ID != "" && (res.Status == "queued" || res.Status == "running"):
		w.Header().Set("Location", "/v1/builds/"+res.ID)
		writeJSON(w, http.StatusAccepted, out)
	case res.Status == "verified" && res.Rendering != nil:
		out.Rendering = renderingOf(res.Rendering)
		writeJSON(w, http.StatusOK, out)
	case res.Status == "unconfirmed":
		// never a body before confirmation
		writeJSON(w, http.StatusOK, out)
	default:
		// the service returned a state this route has no answer for
		setClass(w, "upstream:inconsistent_state")
		writeError(w, http.StatusBadGateway, "upstream", "upstream failure")
	}
}

// postFunctions serves POST /v1/functions/...: only the /vectors/confirm
// suffix is a route; any other path is a 405 with Allow: GET.
func (h *handler) postFunctions(w http.ResponseWriter, r *http.Request) {
	key, ok := strings.CutSuffix(r.PathValue("rest"), confirmSuffix)
	if !ok {
		h.fallback(w, r)
		return
	}
	if key == "" || strings.Contains(key, "%") || !validKeyText(key) {
		writeInvalid(w, badKeyMessage)
		return
	}
	var req struct {
		SuiteSHA256 *string `json:"suite_sha256"`
	}
	if !decodeRequest(w, r, &req) {
		return
	}
	if req.SuiteSHA256 == nil || !behaviorHashRE.MatchString(*req.SuiteSHA256) {
		writeInvalid(w, "suite_sha256 must be 64 lowercase hex characters")
		return
	}
	res, err := h.api.ConfirmVectors(r.Context(), key, *req.SuiteSHA256, "http")
	if err != nil {
		replyError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, struct {
		Key       string `json:"key"`
		Source    string `json:"source"`
		Confirmed bool   `json:"confirmed"`
		Served    bool   `json:"served"`
		Embedded  bool   `json:"embedded"`
	}{res.Key, res.Source, res.Confirmed, res.Served, res.Embedded})
}

// validKeyText reports whether ref is valid UTF-8 of at most 512 bytes with no
// control characters.
func validKeyText(ref string) bool {
	if len(ref) > maxKeyBytes || !utf8.ValidString(ref) {
		return false
	}
	for _, r := range ref {
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r < 0xa0) {
			return false
		}
	}
	return true
}

func writeInvalid(w http.ResponseWriter, msg string) {
	setClass(w, "invalid_request")
	writeError(w, http.StatusBadRequest, "invalid_request", clean(msg, maxMessageBytes))
}

func writeCompileFailure(w http.ResponseWriter, output string) {
	setClass(w, "compile_error")
	writeError(w, http.StatusBadRequest, "invalid_request", "body failed to compile: "+clean(output, maxCompileBytes))
}

func loadContract(w http.ResponseWriter, raw json.RawMessage) (contract.Contract, bool) {
	if len(raw) == 0 || string(raw) == "null" {
		writeInvalid(w, "contract is required")
		return contract.Contract{}, false
	}
	c, err := contract.Load(bytes.NewReader(raw))
	if err != nil {
		writeInvalid(w, err.Error())
		return contract.Contract{}, false
	}
	return c, true
}

// decodeRequest checks the content type, reads at most MaxBodyBytes and
// decodes one JSON object strictly into dst. It writes the error response and
// returns false on any problem.
func decodeRequest(w http.ResponseWriter, r *http.Request, dst any) bool {
	return decodeExact(w, r, dst)
}

// decodeExact is decodeRequest that, given the field names of dst, also refuses a top-level key that appears twice
// or is not exactly one of fields (encoding/json takes the last duplicate and matches names case-insensitively).
func decodeExact(w http.ResponseWriter, r *http.Request, dst any, fields ...string) bool {
	if !jsonContentType(r.Header.Get("Content-Type")) {
		setClass(w, "unsupported_media_type")
		writeError(w, http.StatusUnsupportedMediaType, "invalid_request", "content type must be application/json")
		return false
	}
	b, err := io.ReadAll(http.MaxBytesReader(w, r.Body, MaxBodyBytes))
	if err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			setClass(w, "too_large")
			writeError(w, http.StatusRequestEntityTooLarge, "invalid_request", fmt.Sprintf("request body must not exceed %d bytes", MaxBodyBytes))
			return false
		}
		writeInvalid(w, "could not read request body")
		return false
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		writeInvalid(w, "decode request: "+err.Error())
		return false
	}
	if _, err := dec.Token(); err != io.EOF {
		writeInvalid(w, "decode request: unexpected data after json object")
		return false
	}
	if len(fields) > 0 {
		if err := checkTopKeys(b, fields); err != nil {
			writeInvalid(w, "decode request: "+err.Error())
			return false
		}
	}
	return true
}

// checkTopKeys scans the top-level object of the valid JSON b: every key must be one of fields, exact-case, at most
// once. Anything but an object is left to the caller.
func checkTopKeys(b []byte, fields []string) error {
	dec := json.NewDecoder(bytes.NewReader(b))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return err
	}
	seen := map[string]bool{}
	for dec.More() {
		kt, err := dec.Token()
		if err != nil {
			return err
		}
		key := kt.(string)
		if seen[key] {
			return fmt.Errorf("duplicate key %q", key)
		}
		seen[key] = true
		if !slices.Contains(fields, key) {
			return fmt.Errorf("unknown field %q (field names are lowercase and exact)", key)
		}
		var skip json.RawMessage
		if err := dec.Decode(&skip); err != nil {
			return err
		}
	}
	return nil
}

func jsonContentType(v string) bool {
	mt, params, err := mime.ParseMediaType(v)
	if err != nil || mt != "application/json" {
		return false
	}
	for k, val := range params {
		if k != "charset" || !strings.EqualFold(val, "utf-8") {
			return false
		}
	}
	return true
}

// replyError maps a service error to a status and envelope. Upstream failures
// get a generic message and are logged by class only.
func replyError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, context.Canceled) && errors.Is(r.Context().Err(), context.Canceled):
		// The client went away; there is nobody to answer.
		if rec, ok := w.(*recorder); ok {
			rec.status, rec.class = 499, "canceled"
		}
	case errors.Is(err, ErrInvalid):
		msg := strings.TrimPrefix(err.Error(), ErrInvalid.Error()+": ")
		writeInvalid(w, msg)
	case errors.Is(err, gate.ErrInvalid):
		text := err.Error()
		if i := strings.Index(text, gate.ErrInvalid.Error()+": "); i >= 0 {
			text = text[i+len(gate.ErrInvalid.Error())+2:]
		}
		writeInvalid(w, text)
	case errors.Is(err, ErrGateTrail):
		setClass(w, "gate_trail_failed")
		writeError(w, http.StatusInternalServerError, "internal", ErrGateTrail.Error())
	case errors.Is(err, sandbox.ErrCompile):
		text := err.Error()
		if i := strings.Index(text, sandbox.ErrCompile.Error()+": "); i >= 0 {
			text = text[i+len(sandbox.ErrCompile.Error())+2:]
		}
		writeCompileFailure(w, text)
	case errors.Is(err, catalog.ErrVectorsExist):
		setClass(w, "conflict")
		writeError(w, http.StatusConflict, "conflict", "vectors differ from the stored suite")
	case errors.Is(err, errBuildRunning):
		setClass(w, "conflict")
		writeError(w, http.StatusConflict, "conflict", errBuildRunning.Error())
	case errors.Is(err, errGenerateRunning), errors.Is(err, catalog.ErrActiveBuild):
		setClass(w, "conflict")
		writeError(w, http.StatusConflict, "conflict", errGenerateRunning.Error())
	case errors.Is(err, catalog.ErrSuiteDigest):
		setClass(w, "conflict")
		writeError(w, http.StatusConflict, "conflict", "stored vectors differ from suite_sha256; fetch them again")
	case errors.Is(err, verify.ErrNoReference):
		setClass(w, "conflict")
		writeError(w, http.StatusConflict, "conflict", "function has no verified go rendering; store the go body first")
	case errors.Is(err, ErrHelperPinStale):
		setClass(w, "conflict")
		msg := strings.TrimPrefix(err.Error(), ErrHelperPinStale.Error()+": ")
		writeError(w, http.StatusConflict, "conflict", clean(msg, maxMessageBytes))
	case errors.Is(err, catalog.ErrHelperChanged):
		setClass(w, "conflict")
		writeError(w, http.StatusConflict, "conflict", "a helper changed during verification; retry")
	case errors.Is(err, build.ErrBundleNotTranslatable):
		setClass(w, "conflict")
		writeError(w, http.StatusConflict, "conflict", build.ErrBundleNotTranslatable.Error())
	case errors.Is(err, gate.ErrCorruptRendering):
		setClass(w, "internal:corrupt_rendering")
		writeError(w, http.StatusInternalServerError, "internal", "internal error")
	case errors.Is(err, catalog.ErrSuiteChanged):
		setClass(w, "conflict")
		writeError(w, http.StatusConflict, "conflict", "stored vectors changed during verification; retry")
	case errors.Is(err, catalog.ErrMatchedMissing):
		setClass(w, "internal:matched_function_missing")
		writeError(w, http.StatusInternalServerError, "internal", "internal error")
	case errors.Is(err, catalog.ErrNotFound):
		setClass(w, "not_found")
		writeError(w, http.StatusNotFound, "not_found", "not found")
	case errors.Is(err, errBuildsBusy):
		setClass(w, "busy")
		w.Header().Set("Retry-After", retryAfter)
		writeError(w, http.StatusTooManyRequests, "busy", "too many builds queued, retry later")
	case errors.Is(err, errGatesBusy):
		setClass(w, "busy")
		w.Header().Set("Retry-After", retryAfter)
		writeError(w, http.StatusTooManyRequests, "busy", "too many gate lookups in flight, retry later")
	case errors.Is(err, ErrBusy):
		setClass(w, "busy")
		w.Header().Set("Retry-After", retryAfter)
		writeError(w, http.StatusTooManyRequests, "busy", "too many stores in flight, retry later")
	default:
		setClass(w, "upstream:"+upstreamClass(err))
		writeError(w, http.StatusBadGateway, "upstream", "upstream failure")
	}
}

func upstreamClass(err error) string {
	switch {
	case errors.Is(err, errBuildsNotConfigured):
		return "builds_not_configured"
	case errors.Is(err, catalog.ErrEmbedderTimeout):
		return "embedder_timeout"
	case errors.Is(err, catalog.ErrEmbedder):
		return "embedder"
	case errors.Is(err, sandbox.ErrTimeout):
		return "sandbox_timeout"
	case errors.Is(err, sandbox.ErrOutputTooLarge):
		return "sandbox_output"
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, context.Canceled):
		return "canceled"
	}
	return "other"
}

// clean drops control characters other than newline and tab and caps the
// result at max bytes without splitting a rune.
func clean(s string, max int) string {
	s = strings.ToValidUTF8(s, "")
	s = strings.Map(func(r rune) rune {
		if r == '\n' || r == '\t' {
			return r
		}
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r < 0xa0) {
			return -1
		}
		return r
	}, s)
	if len(s) <= max {
		return s
	}
	cut := max
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

// ReadToken reads the bearer token from path. It refuses a symlink, anything
// but a regular file, a world-readable file, and a token that is empty after
// trimming or shorter than 32 bytes. Errors never include the token.
func ReadToken(path string) (string, error) {
	if path == "" {
		return "", errors.New("token file path is empty")
	}
	fi, err := os.Lstat(path)
	if err != nil {
		return "", fmt.Errorf("token file: %w", errors.Unwrap(err))
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		return "", errors.New("token file must not be a symlink")
	}
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return "", fmt.Errorf("token file: %w", errors.Unwrap(err))
	}
	defer f.Close()
	fi, err = f.Stat()
	if err != nil {
		return "", errors.New("token file: cannot stat")
	}
	if !fi.Mode().IsRegular() {
		return "", errors.New("token file must be a regular file")
	}
	if fi.Mode().Perm()&0o007 != 0 {
		return "", errors.New("token file must not be accessible to other users")
	}
	b, err := io.ReadAll(io.LimitReader(f, maxTokenBytes+1))
	if err != nil {
		return "", errors.New("token file: read failed")
	}
	if len(b) > maxTokenBytes {
		return "", fmt.Errorf("token file must be at most %d bytes", maxTokenBytes)
	}
	tok := strings.TrimSpace(string(b))
	if tok == "" {
		return "", errors.New("token file is empty")
	}
	if len(tok) < minTokenBytes {
		return "", fmt.Errorf("token must be at least %d bytes", minTokenBytes)
	}
	return tok, nil
}

// CheckListenAddr refuses addr unless it is host:port with a numeric port
// from 1 to 65535 and, unless allowNonLoopback is set, a loopback IP literal.
func CheckListenAddr(addr string, allowNonLoopback bool) error {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return errors.New("listen address must be host:port")
	}
	n, err := strconv.Atoi(port)
	if err != nil || n < 1 || n > 65535 || port != strconv.Itoa(n) {
		return errors.New("listen address port must be a number from 1 to 65535")
	}
	if allowNonLoopback {
		if host == "" {
			return errors.New("listen address host must not be empty")
		}
		return nil
	}
	ip, err := netip.ParseAddr(host)
	if err != nil || ip.Zone() != "" || !ip.IsLoopback() {
		return errors.New("listen address must be a loopback IP literal (set BURROW_ALLOW_NONLOOPBACK=1 to override)")
	}
	return nil
}

// NewServer returns an http.Server for h with the API's timeouts.
func NewServer(h http.Handler) *http.Server {
	return &http.Server{
		Handler:           h,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      7 * time.Minute,
		IdleTimeout:       60 * time.Second,
	}
}

// Serve serves h on ln until ctx is done, then shuts down gracefully,
// giving in-flight requests 10 seconds to finish.
func Serve(ctx context.Context, ln net.Listener, h http.Handler, logger *log.Logger) error {
	srv := NewServer(h)
	srv.ErrorLog = logger
	errc := make(chan error, 1)
	go func() { errc <- srv.Serve(ln) }()
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	sctx, cancel := context.WithTimeout(context.Background(), shutdownGrace)
	defer cancel()
	if err := srv.Shutdown(sctx); err != nil {
		srv.Close()
		return fmt.Errorf("shutdown: %w", err)
	}
	<-errc
	return nil
}
