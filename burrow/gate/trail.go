package gate

import (
	"encoding/json"
	"fmt"
)

// MaxTrailBytes caps the JSON size of one trail.
const MaxTrailBytes = 64 << 10

// Trail is the record of one gate lookup. It holds keys, statuses, counts, indexes, hashes, the seed and timings,
// never an input, output or expected value or a body. ID and RequestID are set by the caller.
type Trail struct {
	ID        int64     `json:"id"`
	RequestID string    `json:"request_id"`
	Key       string    `json:"key"`
	KeyHash   string    `json:"key_hash"`
	Pinned    *TrailPin `json:"pinned"`
	Embedding string    `json:"embedding"` // used, skipped or unavailable
	// Note says why a lookup took a different path; empty (and left out) on the normal one. Today only
	// UnobservableNote: the contract's result cannot be observed, so nominees were not considered.
	Note       string           `json:"note,omitempty"`
	Candidates []TrailCandidate `json:"candidates"`
	CrossCheck *CrossCheck      `json:"cross_check"`
	Verdict    Verdict          `json:"verdict"`
	MS         int64            `json:"ms"`
}

// TrailPin records the pinned bundle and whether it resolved to the served rendering.
type TrailPin struct {
	ID       string `json:"id"`
	Version  string `json:"version"`
	Resolved bool   `json:"resolved"`
}

// TrailCandidate is one candidate's path through the gate.
type TrailCandidate struct {
	Key           string     `json:"key"`
	FoundBy       string     `json:"found_by"`
	Rank          int        `json:"rank"`
	Served        bool       `json:"served"`
	TypeGate      string     `json:"type_gate"`
	Prefilter     string     `json:"prefilter"`
	VectorGate    VectorGate `json:"vector_gate"`
	BundleVersion *string    `json:"bundle_version"`
	BodyBytes     *int       `json:"body_bytes"`
}

// VectorGate is a candidate's vector gate result. FirstFailed is the 0-based index of the first failing requester
// vector; Error is one of timeout, sandbox, compile, harness or budget.
type VectorGate struct {
	Status      string  `json:"status"`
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
	Status            string   `json:"status"` // agree, disagree or error
	FirstDisagreement *int     `json:"first_disagreement"`
	Error             *string  `json:"error"`
}

// Verdict is the gate's decision. Reason is null for a hit; Chosen and Rule are null for a miss.
type Verdict struct {
	Result string  `json:"result"`
	Reason *string `json:"reason"`
	Chosen *string `json:"chosen"`
	Rule   *string `json:"rule"`
}

// Marshal encodes the trail as JSON and refuses one over MaxTrailBytes rather than truncating it.
func (t Trail) Marshal() ([]byte, error) {
	if t.Candidates == nil {
		t.Candidates = []TrailCandidate{}
	}
	b, err := json.Marshal(t)
	if err != nil {
		return nil, fmt.Errorf("encode trail: %w", err)
	}
	if len(b) > MaxTrailBytes {
		return nil, fmt.Errorf("trail is %d bytes, the limit is %d bytes", len(b), MaxTrailBytes)
	}
	return b, nil
}
