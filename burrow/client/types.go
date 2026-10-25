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
}

// LookupResult is the answer of POST /v1/lookup. Contract is the STORED contract: call the rendering with its
// inputs order and read results in its outputs order, which can differ from the contract you asked with.
type LookupResult struct {
	Outcome              string             `json:"outcome"` // exact, similar, none
	Key                  *string            `json:"key"`
	Contract             *contract.Contract `json:"contract"`
	Rendering            *Rendering         `json:"rendering"`
	Considered           []string           `json:"considered"`
	Eligible             bool               `json:"eligible"`
	AwaitingConfirmation bool               `json:"awaiting_confirmation"`
}

// StoreRequest is the input of Store. Lang "" is omitted from the request.
type StoreRequest struct {
	Contract contract.Contract
	Vectors  vector.Suite
	Body     string
	Lang     string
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
}

// FunctionResult is the answer of GET /v1/functions/{key}/{lang}.
type FunctionResult struct {
	Key       string     `json:"key"`
	Rendering *Rendering `json:"rendering"`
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

// GenerateRequest is the input of Generate. A nil Vectors lets the model propose them; Correlation "" is omitted.
type GenerateRequest struct {
	Contract    contract.Contract
	Lang        string
	Vectors     vector.Suite
	Correlation string
}

// GenerateStart is the answer of POST /v1/generate. ID is nil when the rendering was already verified.
type GenerateStart struct {
	ID            *string    `json:"id"`
	Key           string     `json:"key"`
	Lang          string     `json:"lang"`
	Kind          string     `json:"kind"`
	Status        string     `json:"status"`
	VectorsSource *string    `json:"vectors_source"`
	Rendering     *Rendering `json:"rendering"`
	Correlation   *string    `json:"correlation"`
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
}
