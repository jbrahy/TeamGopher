package client

import (
	"time"

	"github.com/TeamGopher/burrow/contract"
	"github.com/TeamGopher/burrow/vector"
)

// Rendering is a verified rendering as served (api.md "rendering").
type Rendering struct {
	Lang         string    `json:"lang"`
	Version      int       `json:"version"`
	Body         string    `json:"body"`
	BehaviorHash string    `json:"behavior_hash"`
	ContentHash  string    `json:"content_hash"`
	VerifiedAt   time.Time `json:"verified_at"`
	// Helpers are the direct helper pins of a rendering that imports other Burrow functions, sorted by bundle id, and
	// BundleVersion its bundle version; both are absent for a self-contained rendering. A rendering never carries its
	// helpers' code: a pinned gate lookup returns it.
	Helpers       []HelperRef `json:"helpers,omitempty"`
	BundleVersion string      `json:"bundle_version,omitempty"`
}

// HelperRef names a helper function at a bundle version: a store declares its helpers with it, and a rendering lists
// its direct pins with it.
type HelperRef struct {
	Burrow string `json:"burrow"` // a bundle id, <intent path>@<64 lowercase hex>
	Pin    string `json:"pin"`    // a bundle version, bv1- and 64 lowercase hex
}

// LookupResult is the answer of POST /v1/lookup. Contract is the STORED contract: call the rendering with its
// inputs order and read results in its outputs order, which can differ from the contract you asked with. Gate is
// "legacy" for a lookup without vectors (Lookup) and "vectors" for a gate lookup (LookupWithVectors).
type LookupResult struct {
	Gate                 string             `json:"gate"`    // legacy, vectors
	Outcome              string             `json:"outcome"` // exact, similar, none
	Key                  *string            `json:"key"`
	Contract             *contract.Contract `json:"contract"`
	Rendering            *Rendering         `json:"rendering"`
	Considered           []string           `json:"considered"`
	Eligible             bool               `json:"eligible"`
	AwaitingConfirmation bool               `json:"awaiting_confirmation"`
}

// LookupRequest is the input of LookupWithVectors. Vectors holds 1 to 64 vectors in the stored suite shape with the
// inputs in Contract's input order; Name and Category may be empty (the server applies its defaults). Lang is "" or
// "go". Burrow (a bundle id) and Pin (a bundle version), as returned in an earlier hit, are both set or both empty.
type LookupRequest struct {
	Contract    contract.Contract
	Vectors     vector.Suite
	Lang        string
	Burrow, Pin string
}

// GateResult is the gate-mode answer of POST /v1/lookup. The legacy fields describe the winner of a hit. Result,
// Reason, Bundle and Trail are pointers because the same wire shape carries null for them in legacy mode; the
// decoder guarantees for a gate answer that Result and Trail are set, that Bundle is set exactly for a hit and
// Reason exactly for a miss.
type GateResult struct {
	LookupResult
	Result *string `json:"result"` // hit, miss
	Reason *string `json:"reason"` // null for a hit; not_eligible, no_candidate, all_failed, ambiguous for a miss
	Bundle *Bundle `json:"bundle"`
	Trail  *Trail  `json:"trail"`
}

// Bundle is the code of a gate hit. Call the root with ParamOrder (the stored input order): stored input i takes the
// requester's input InputMap[i], and stored output i is the requester's output OutputMap[i]. Helpers is the closure of
// the functions the root imports, each once and sorted by id (empty for a self-contained root); Version covers them.
// Write Files as they are, or through Relocate: the helper files live under h/<hash>/ and the root imports them as
// burrowfn/h/<hash>.
type Bundle struct {
	ID         string         `json:"id"`
	Version    string         `json:"version"`
	Root       BundleRoot     `json:"root"`
	Files      []BundleFile   `json:"files"`
	Helpers    []BundleHelper `json:"helpers"`
	ParamOrder []string       `json:"param_order"`
	InputMap   []int          `json:"input_map"`
	OutputMap  []int          `json:"output_map"`
}

// BundleHelper is one function of a bundle's closure. Version is its own bundle version (the pin a parent stores),
// ContentHash the sha256 of its stored body, ImportPath the path the code imports it by, Direct whether the root
// imports it itself and Requires the ids of the helpers it imports.
type BundleHelper struct {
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

// BundleRoot describes the root function of a bundle. Contract is the stored contract.
type BundleRoot struct {
	Key              string             `json:"key"`
	Contract         *contract.Contract `json:"contract"`
	Lang             string             `json:"lang"`
	RenderingVersion int                `json:"rendering_version"`
	BehaviorHash     string             `json:"behavior_hash"`
	ContentHash      string             `json:"content_hash"`
}

// BundleFile is one code file of a bundle. Role is "root" for the stored body and "glue" for the generated
// declarations it needs; a helper's body is "helper" (package helper) and its generated declarations "helper_glue",
// both at h/<hash>/body.go and h/<hash>/types.go.
type BundleFile struct {
	Path    string `json:"path"`
	Role    string `json:"role"`
	Content string `json:"content"`
}

// Trail is the record of one gate lookup, as stored by the server. It never holds output or expected values.
type Trail struct {
	ID        int64     `json:"id"`
	RequestID string    `json:"request_id"`
	Key       string    `json:"key"`
	KeyHash   string    `json:"key_hash"`
	Pinned    *TrailPin `json:"pinned"`
	Embedding string    `json:"embedding"` // used, skipped, unavailable
	// Note says why the lookup took a different path; empty on the normal one. "unobservable_output: ..." means the
	// contract's result cannot be observed (every output is the empty record and no failure is declared), so only the
	// exact key was considered and no nominee was.
	Note       string           `json:"note,omitempty"`
	Candidates []TrailCandidate `json:"candidates"`
	CrossCheck *CrossCheck      `json:"cross_check"`
	Verdict    Verdict          `json:"verdict"`
	MS         int64            `json:"ms"`
}

// TrailPin is the pinned bundle of a pinned lookup; Resolved is false when it is not the served rendering.
type TrailPin struct {
	ID       string `json:"id"`
	Version  string `json:"version"`
	Resolved bool   `json:"resolved"`
}

// TrailCandidate is one candidate of a gate lookup. BundleVersion and BodyBytes are set only when it passed the
// vector gate.
type TrailCandidate struct {
	Key           string     `json:"key"`
	FoundBy       string     `json:"found_by"` // exact, embedding, pinned
	Rank          int        `json:"rank"`
	Served        bool       `json:"served"`
	TypeGate      string     `json:"type_gate"`
	Prefilter     string     `json:"prefilter"`
	VectorGate    VectorGate `json:"vector_gate"`
	BundleVersion *string    `json:"bundle_version"`
	BodyBytes     *int       `json:"body_bytes"`
}

// VectorGate is the vector gate result of one candidate. FirstFailed is the 0-based index of the first failing
// requester vector.
type VectorGate struct {
	Status      string  `json:"status"` // pass, fail, error, skipped
	Passed      int     `json:"passed"`
	Total       int     `json:"total"`
	FirstFailed *int    `json:"first_failed"`
	Error       *string `json:"error"`
	MS          int64   `json:"ms"`
}

// CrossCheck is the comparison of two or more passing candidates on generated inputs.
type CrossCheck struct {
	Generator         string   `json:"generator"`
	Seed              string   `json:"seed"`
	Inputs            int      `json:"inputs"`
	Candidates        []string `json:"candidates"`
	Status            string   `json:"status"` // agree, disagree, error
	FirstDisagreement *int     `json:"first_disagreement"`
	Error             *string  `json:"error"`
}

// Verdict is the decision of a gate lookup. Chosen and Rule are set for a hit, Reason for a miss.
type Verdict struct {
	Result string  `json:"result"`
	Reason *string `json:"reason"`
	Chosen *string `json:"chosen"`
	Rule   *string `json:"rule"`
}

// Provenance names the GopherMind project, run and leaf that stored or generated a function. All three fields are
// required.
type Provenance struct {
	Project string `json:"project"`
	RunID   string `json:"run_id"`
	LeafID  string `json:"leaf_id"`
}

// ProvenanceRecord is one recorded provenance of a served rendering.
type ProvenanceRecord struct {
	Project    string    `json:"project"`
	RunID      string    `json:"run_id"`
	LeafID     string    `json:"leaf_id"`
	RecordedAt time.Time `json:"recorded_at"`
}

// StoreRequest is the input of Store. Lang "" and a nil Provenance are omitted from the request.
type StoreRequest struct {
	Contract   contract.Contract
	Vectors    vector.Suite
	Body       string
	Lang       string
	Provenance *Provenance
	// Helpers declares the Burrow functions the Go body imports as burrowfn/h/<hash> (at most 8): each a bundle id and
	// the bundle version served now. The body's imports must be exactly these. Empty for a self-contained body.
	Helpers []HelperRef
}

// Failure is one failed vector of a store verification.
type Failure struct {
	Vector   string `json:"vector"`
	Expected string `json:"expected"`
	Actual   string `json:"actual"`
}

// StoreResult is the answer of POST /v1/store.
type StoreResult struct {
	Key      string    `json:"key"`
	Created  bool      `json:"created"`
	Status   string    `json:"status"` // verified, candidate
	Version  int       `json:"version"`
	Behavior string    `json:"behavior"`
	Embedded bool      `json:"embedded"`
	Reused   bool      `json:"reused"`
	Served   bool      `json:"served"`
	Failures []Failure `json:"failures"`
	// Provenance echoes the request's provenance, nil when it had none.
	Provenance *Provenance `json:"provenance"`
	// Helpers echoes the declared pins (sorted by bundle id) and BundleVersion is the stored rendering's bundle
	// version, also for a candidate. Both are absent for a store without helpers.
	Helpers       []HelperRef `json:"helpers,omitempty"`
	BundleVersion string      `json:"bundle_version,omitempty"`
}

// FunctionResult is the answer of GET /v1/functions/{key}/{lang}. Provenance lists the newest 20 provenance
// records of the served rendering, newest first, and is never nil.
type FunctionResult struct {
	Key        string             `json:"key"`
	Rendering  *Rendering         `json:"rendering"`
	Provenance []ProvenanceRecord `json:"provenance"`
}

// VectorsResult is the answer of GET /v1/functions/{key}/vectors.
type VectorsResult struct {
	Key         string       `json:"key"`
	Vectors     vector.Suite `json:"vectors"`
	Source      string       `json:"source"` // caller, model
	Confirmed   bool         `json:"confirmed"`
	SuiteSHA256 string       `json:"suite_sha256"`
}

// ConfirmResult is the answer of confirming a model-proposed vector suite.
type ConfirmResult struct {
	Key       string `json:"key"`
	Source    string `json:"source"`
	Confirmed bool   `json:"confirmed"`
	Served    bool   `json:"served"`
	Embedded  bool   `json:"embedded"`
}

// BuildStart is the answer of POST /v1/build. ID is nil when the rendering was verified on the spot.
type BuildStart struct {
	ID        *string    `json:"id"`
	Key       string     `json:"key"`
	Lang      string     `json:"lang"`
	Status    string     `json:"status"`
	Rendering *Rendering `json:"rendering"`
}

// GenerateRequest is the input of Generate. A nil Vectors lets the model propose them; Correlation "" and a nil
// Provenance are omitted.
type GenerateRequest struct {
	Contract    contract.Contract
	Lang        string
	Vectors     vector.Suite
	Correlation string
	Provenance  *Provenance
}

// GenerateStart is the answer of POST /v1/generate. ID is nil when the rendering was already verified.
type GenerateStart struct {
	ID            *string     `json:"id"`
	Key           string      `json:"key"`
	Lang          string      `json:"lang"`
	Kind          string      `json:"kind"`
	Status        string      `json:"status"`
	VectorsSource *string     `json:"vectors_source"`
	Rendering     *Rendering  `json:"rendering"`
	Correlation   *string     `json:"correlation"`
	Provenance    *Provenance `json:"provenance"`
}

// BuildError is the error class of a failed build. It never carries a message.
type BuildError struct {
	Class string `json:"class"`
}

// Attempt is one entry of a build's history.
type Attempt struct {
	Attempt    int    `json:"attempt"`
	Status     string `json:"status"`
	DurationMS int64  `json:"duration_ms"`
}

// BuildStatus is the answer of GET /v1/builds/{id}.
type BuildStatus struct {
	ID              string      `json:"id"`
	Key             string      `json:"key"`
	Lang            string      `json:"lang"`
	Status          string      `json:"status"`
	Attempts        int         `json:"attempts"`
	Error           *BuildError `json:"error"`
	Rendering       *Rendering  `json:"rendering"`
	CreatedAt       time.Time   `json:"created_at"`
	FinishedAt      *time.Time  `json:"finished_at"`
	Kind            string      `json:"kind"` // translate, generate
	VectorsSource   *string     `json:"vectors_source"`
	VectorsProposed *int        `json:"vectors_proposed"`
	VectorsAccepted *int        `json:"vectors_accepted"`
	Correlation     *string     `json:"correlation"`
	History         []Attempt   `json:"history"`
	Provenance      *Provenance `json:"provenance"` // the generate request's provenance, nil when it had none
}
