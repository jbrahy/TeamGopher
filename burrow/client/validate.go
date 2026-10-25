package client

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
)

var (
	hex64   = regexp.MustCompile(`^[0-9a-f]{64}$`)
	id32    = regexp.MustCompile(`^[0-9a-f]{32}$`)
	keyRe   = regexp.MustCompile(`^.+@[0-9a-f]{12}$`)
	classRe = regexp.MustCompile(`^[a-z_]{1,64}$`)
)

// validator is a response type that checks the rules of docs/api.md after decoding. Reasons name fields, never
// values, because they end up in a ProtocolError.
type validator interface{ validate() error }

func bad(format string, a ...any) error { return fmt.Errorf(format, a...) }

func (r *Rendering) validate() error {
	switch {
	case r.Lang == "":
		return bad("rendering.lang is empty")
	case r.Version < 1:
		return bad("rendering.version is below 1")
	case r.Body == "":
		return bad("rendering.body is empty")
	case !hex64.MatchString(r.BehaviorHash):
		return bad("rendering.behavior_hash is not 64 lowercase hex characters")
	case !hex64.MatchString(r.ContentHash):
		return bad("rendering.content_hash is not 64 lowercase hex characters")
	case r.VerifiedAt.IsZero():
		return bad("rendering.verified_at is zero")
	}
	return nil
}

func (r *LookupResult) validate() error {
	if !slices.Contains([]string{"exact", "similar", "none"}, r.Outcome) {
		return bad("outcome is not exact, similar or none")
	}
	if r.Considered == nil {
		return bad("considered is null")
	}
	if r.Outcome == "none" {
		if r.Key != nil || r.Contract != nil || r.Rendering != nil {
			return bad("outcome none carries key, contract or rendering")
		}
	} else {
		if r.Key == nil || !keyRe.MatchString(*r.Key) {
			return bad("key is missing or malformed for a hit")
		}
		if r.Contract == nil {
			return bad("contract is null for a hit")
		}
	}
	if r.AwaitingConfirmation && r.Rendering != nil {
		return bad("awaiting_confirmation with a rendering")
	}
	if r.Rendering != nil {
		return r.Rendering.validate()
	}
	return nil
}

func (r *StoreResult) validate() error {
	switch {
	case !keyRe.MatchString(r.Key):
		return bad("key is malformed")
	case r.Status != "verified" && r.Status != "candidate":
		return bad("status is not verified or candidate")
	case r.Version < 1:
		return bad("version is below 1")
	case r.Failures == nil:
		return bad("failures is null")
	case len(r.Failures) > 10:
		return bad("failures has more than 10 entries")
	case r.Served && r.Status != "verified":
		return bad("served without status verified")
	}
	return nil
}

func (r *FunctionResult) validate() error {
	if !keyRe.MatchString(r.Key) {
		return bad("key is malformed")
	}
	if r.Rendering == nil {
		return bad("rendering is null")
	}
	return r.Rendering.validate()
}

// normalize turns a nil vector Input, which the decoder accepts from "input":null, into an empty list.
func (r *VectorsResult) normalize() {
	for i := range r.Vectors {
		if r.Vectors[i].Input == nil {
			r.Vectors[i].Input = []json.RawMessage{}
		}
	}
}

func (r *VectorsResult) validate() error {
	switch {
	case !keyRe.MatchString(r.Key):
		return bad("key is malformed")
	case len(r.Vectors) == 0:
		return bad("vectors is empty")
	case r.Source != "caller" && r.Source != "model":
		return bad("source is not caller or model")
	case !hex64.MatchString(r.SuiteSHA256):
		return bad("suite_sha256 is not 64 lowercase hex characters")
	case r.Source == "caller" && !r.Confirmed:
		return bad("caller vectors are not confirmed")
	}
	return nil
}

func (r *ConfirmResult) validate() error {
	switch {
	case !keyRe.MatchString(r.Key):
		return bad("key is malformed")
	case r.Source != "caller" && r.Source != "model":
		return bad("source is not caller or model")
	case !r.Confirmed:
		return bad("confirmed is false")
	}
	return nil
}

func (r *BuildStart) validate() error {
	if !slices.Contains([]string{"queued", "running", "verified", "failed"}, r.Status) {
		return bad("status is not queued, running, verified or failed")
	}
	if r.Status == "verified" {
		if r.ID != nil {
			return bad("verified with an id")
		}
		if r.Rendering == nil {
			return bad("verified without a rendering")
		}
		return r.Rendering.validate()
	}
	if r.ID == nil || !id32.MatchString(*r.ID) {
		return bad("id is missing or malformed")
	}
	if r.Rendering != nil {
		return bad("rendering on a status other than verified")
	}
	return nil
}

func (r *GenerateStart) validate() error {
	switch {
	case r.Kind != "generate":
		return bad("kind is not generate")
	case r.Lang != "go":
		return bad("lang is not go")
	case !slices.Contains([]string{"queued", "running", "verified", "unconfirmed", "failed"}, r.Status):
		return bad("status is not a generate status")
	case r.VectorsSource != nil && *r.VectorsSource != "caller" && *r.VectorsSource != "model":
		return bad("vectors_source is not caller or model")
	}
	if r.Status == "verified" {
		if r.ID != nil {
			return bad("verified with an id")
		}
		if r.Rendering == nil {
			return bad("verified without a rendering")
		}
		return r.Rendering.validate()
	}
	if r.Rendering != nil {
		return bad("rendering on a status other than verified")
	}
	if (r.Status == "queued" || r.Status == "running") && (r.ID == nil || !id32.MatchString(*r.ID)) {
		return bad("id is missing or malformed")
	}
	return nil
}

func (r *BuildStatus) validate() error {
	switch {
	case !id32.MatchString(r.ID):
		return bad("id is malformed")
	case !slices.Contains([]string{"queued", "running", "verified", "unconfirmed", "failed"}, r.Status):
		return bad("status is not a build status")
	case r.Kind != "translate" && r.Kind != "generate":
		return bad("kind is not translate or generate")
	case r.Status == "unconfirmed" && r.Kind != "generate":
		return bad("unconfirmed on a translate build")
	case r.Attempts < 0 || r.Attempts > 4:
		return bad("attempts is outside 0 to 4")
	case r.History == nil:
		return bad("history is null")
	}
	if (r.Status == "failed") != (r.Error != nil) {
		return bad("error must be present exactly when failed")
	}
	if r.Error != nil && !classRe.MatchString(r.Error.Class) {
		return bad("error.class is malformed")
	}
	running := r.Status == "queued" || r.Status == "running"
	if running != (r.FinishedAt == nil) {
		return bad("finished_at must be null exactly when queued or running")
	}
	if r.Kind == "translate" && (r.VectorsSource != nil || r.VectorsProposed != nil || r.VectorsAccepted != nil || r.Correlation != nil) {
		return bad("translate build carries generate fields")
	}
	if r.Rendering != nil {
		if r.Status != "verified" && r.Status != "unconfirmed" {
			return bad("rendering on a status other than verified or unconfirmed")
		}
		return r.Rendering.validate()
	}
	return nil
}

var errNotPointer = errors.New("decodeStrict needs a pointer to a struct")
