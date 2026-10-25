package client

import (
	"testing"
	"time"

	"github.com/TeamGopher/burrow/contract"
	"github.com/TeamGopher/burrow/vector"
)

func sp(s string) *string { return &s }
func ip(i int) *int       { return &i }

func TestValidateTable(t *testing.T) {
	ok := rend(nil)
	k := sp(keyVal)
	c := &contract.Contract{}
	fin := time.Now()
	suite := vector.Suite{{Name: "n"}}
	type row struct {
		name string
		v    validator
		ok   bool
	}
	lookup := func(m func(*LookupResult)) *LookupResult {
		l := &LookupResult{Outcome: "exact", Key: k, Contract: c, Rendering: ok, Considered: []string{}}
		m(l)
		return l
	}
	store := func(m func(*StoreResult)) *StoreResult {
		s := &StoreResult{Key: keyVal, Status: "verified", Version: 1, Failures: []Failure{}, Served: true}
		m(s)
		return s
	}
	vec := func(m func(*VectorsResult)) *VectorsResult {
		v := &VectorsResult{Key: keyVal, Vectors: suite, Source: "caller", Confirmed: true, SuiteSHA256: h64a}
		m(v)
		return v
	}
	conf := func(m func(*ConfirmResult)) *ConfirmResult {
		v := &ConfirmResult{Key: keyVal, Source: "model", Confirmed: true}
		m(v)
		return v
	}
	bs := func(m func(*BuildStart)) *BuildStart {
		v := &BuildStart{ID: sp(id32v), Key: keyVal, Lang: "go", Status: "queued"}
		m(v)
		return v
	}
	gs := func(m func(*GenerateStart)) *GenerateStart {
		v := &GenerateStart{ID: sp(id32v), Key: keyVal, Lang: "go", Kind: "generate", Status: "queued"}
		m(v)
		return v
	}
	st := func(m func(*BuildStatus)) *BuildStatus {
		v := &BuildStatus{ID: id32v, Key: keyVal, Lang: "go", Status: "verified", Attempts: 1, Rendering: ok,
			CreatedAt: fin, FinishedAt: &fin, Kind: "translate", History: []Attempt{}}
		m(v)
		return v
	}
	none := func(*LookupResult) {}
	rows := []row{
		// Rendering
		{"rendering valid", rend(nil), true},
		{"rendering lang", rend(func(r *Rendering) { r.Lang = "" }), false},
		{"rendering version", rend(func(r *Rendering) { r.Version = 0 }), false},
		{"rendering body", rend(func(r *Rendering) { r.Body = "" }), false},
		{"rendering behavior hash upper", rend(func(r *Rendering) {
			r.BehaviorHash = "ABCDEF0123456789abcdef0123456789abcdef0123456789abcdef0123456789"
		}), false},
		{"rendering content hash short", rend(func(r *Rendering) { r.ContentHash = "ab" }), false},
		{"rendering verified_at", rend(func(r *Rendering) { r.VerifiedAt = time.Time{} }), false},
		// Lookup
		{"lookup exact", lookup(none), true},
		{"lookup outcome", lookup(func(l *LookupResult) { l.Outcome = "maybe" }), false},
		{"lookup considered nil", lookup(func(l *LookupResult) { l.Considered = nil }), false},
		{"lookup none clean", lookup(func(l *LookupResult) { l.Outcome, l.Key, l.Contract, l.Rendering = "none", nil, nil, nil }), true},
		{"lookup none key", lookup(func(l *LookupResult) { l.Outcome, l.Contract, l.Rendering = "none", nil, nil }), false},
		{"lookup none contract", lookup(func(l *LookupResult) { l.Outcome, l.Key, l.Rendering = "none", nil, nil }), false},
		{"lookup none rendering", lookup(func(l *LookupResult) { l.Outcome, l.Key, l.Contract = "none", nil, nil }), false},
		{"lookup hit no key", lookup(func(l *LookupResult) { l.Key = nil }), false},
		{"lookup hit bad key", lookup(func(l *LookupResult) { l.Key = sp("nokey") }), false},
		{"lookup hit no contract", lookup(func(l *LookupResult) { l.Contract = nil }), false},
		{"lookup similar awaiting", lookup(func(l *LookupResult) { l.Outcome, l.Rendering, l.AwaitingConfirmation = "similar", nil, true }), true},
		{"lookup awaiting with rendering", lookup(func(l *LookupResult) { l.AwaitingConfirmation = true }), false},
		{"lookup bad rendering", lookup(func(l *LookupResult) { l.Rendering = rend(func(r *Rendering) { r.Version = 0 }) }), false},
		// Store
		{"store valid", store(func(*StoreResult) {}), true},
		{"store key", store(func(s *StoreResult) { s.Key = "x" }), false},
		{"store status", store(func(s *StoreResult) { s.Status = "failed" }), false},
		{"store version", store(func(s *StoreResult) { s.Version = 0 }), false},
		{"store failures nil", store(func(s *StoreResult) { s.Failures = nil }), false},
		{"store 10 failures", store(func(s *StoreResult) { s.Failures = make([]Failure, 10) }), true},
		{"store 11 failures", store(func(s *StoreResult) { s.Failures = make([]Failure, 11) }), false},
		{"store served candidate", store(func(s *StoreResult) { s.Status = "candidate" }), false},
		{"store candidate unserved", store(func(s *StoreResult) { s.Status, s.Served = "candidate", false }), true},
		// Function
		{"function valid", &FunctionResult{Key: keyVal, Rendering: ok, Provenance: []ProvenanceRecord{}}, true},
		{"function key", &FunctionResult{Key: "x", Rendering: ok}, false},
		{"function no rendering", &FunctionResult{Key: keyVal}, false},
		{"function bad rendering", &FunctionResult{Key: keyVal, Rendering: rend(func(r *Rendering) { r.Body = "" }), Provenance: []ProvenanceRecord{}}, false},
		// Vectors
		{"vectors valid", vec(func(*VectorsResult) {}), true},
		{"vectors key", vec(func(v *VectorsResult) { v.Key = "x" }), false},
		{"vectors empty", vec(func(v *VectorsResult) { v.Vectors = vector.Suite{} }), false},
		{"vectors source", vec(func(v *VectorsResult) { v.Source = "human" }), false},
		{"vectors sha", vec(func(v *VectorsResult) { v.SuiteSHA256 = "z" }), false},
		{"vectors caller unconfirmed", vec(func(v *VectorsResult) { v.Confirmed = false }), false},
		{"vectors model unconfirmed", vec(func(v *VectorsResult) { v.Source, v.Confirmed = "model", false }), true},
		// Confirm
		{"confirm valid", conf(func(*ConfirmResult) {}), true},
		{"confirm key", conf(func(v *ConfirmResult) { v.Key = "x" }), false},
		{"confirm source", conf(func(v *ConfirmResult) { v.Source = "" }), false},
		{"confirm not confirmed", conf(func(v *ConfirmResult) { v.Confirmed = false }), false},
		// BuildStart
		{"build queued", bs(func(*BuildStart) {}), true},
		{"build status", bs(func(v *BuildStart) { v.Status = "unconfirmed" }), false},
		{"build verified", bs(func(v *BuildStart) { v.Status, v.ID, v.Rendering = "verified", nil, ok }), true},
		{"build verified with id", bs(func(v *BuildStart) { v.Status, v.Rendering = "verified", ok }), false},
		{"build verified no rendering", bs(func(v *BuildStart) { v.Status, v.ID = "verified", nil }), false},
		{"build queued no id", bs(func(v *BuildStart) { v.ID = nil }), false},
		{"build queued bad id", bs(func(v *BuildStart) { v.ID = sp("zz") }), false},
		{"build queued rendering", bs(func(v *BuildStart) { v.Rendering = ok }), false},
		{"build failed", bs(func(v *BuildStart) { v.Status = "failed" }), true},
		// GenerateStart
		{"generate queued", gs(func(*GenerateStart) {}), true},
		{"generate kind", gs(func(v *GenerateStart) { v.Kind = "translate" }), false},
		{"generate lang", gs(func(v *GenerateStart) { v.Lang = "python" }), false},
		{"generate status", gs(func(v *GenerateStart) { v.Status = "weird" }), false},
		{"generate verified", gs(func(v *GenerateStart) { v.Status, v.ID, v.Rendering = "verified", nil, ok }), true},
		{"generate verified with id", gs(func(v *GenerateStart) { v.Status, v.Rendering = "verified", ok }), false},
		{"generate verified no rendering", gs(func(v *GenerateStart) { v.Status, v.ID = "verified", nil }), false},
		{"generate unconfirmed", gs(func(v *GenerateStart) { v.Status, v.ID = "unconfirmed", nil }), true},
		{"generate unconfirmed rendering", gs(func(v *GenerateStart) { v.Status, v.Rendering = "unconfirmed", ok }), false},
		{"generate failed rendering", gs(func(v *GenerateStart) { v.Status, v.Rendering = "failed", ok }), false},
		{"generate running no id", gs(func(v *GenerateStart) { v.Status, v.ID = "running", nil }), false},
		{"generate queued bad id", gs(func(v *GenerateStart) { v.ID = sp("x") }), false},
		{"generate source caller", gs(func(v *GenerateStart) { v.VectorsSource = sp("caller") }), true},
		{"generate source bad", gs(func(v *GenerateStart) { v.VectorsSource = sp("llm") }), false},
		// BuildStatus
		{"status verified translate", st(func(*BuildStatus) {}), true},
		{"status id", st(func(v *BuildStatus) { v.ID = "x" }), false},
		{"status bad status", st(func(v *BuildStatus) { v.Status = "done" }), false},
		{"status kind", st(func(v *BuildStatus) { v.Kind = "other" }), false},
		{"status unconfirmed translate", st(func(v *BuildStatus) { v.Status = "unconfirmed" }), false},
		{"status unconfirmed generate", st(func(v *BuildStatus) { v.Status, v.Kind = "unconfirmed", "generate" }), true},
		{"status attempts 4", st(func(v *BuildStatus) { v.Attempts = 4 }), true},
		{"status attempts 5", st(func(v *BuildStatus) { v.Attempts = 5 }), false},
		{"status attempts -1", st(func(v *BuildStatus) { v.Attempts = -1 }), false},
		{"status history nil", st(func(v *BuildStatus) { v.History = nil }), false},
		{"status failed ok", st(func(v *BuildStatus) {
			v.Status, v.Rendering, v.Error = "failed", nil, &BuildError{Class: "compile_error"}
		}), true},
		{"status failed no error", st(func(v *BuildStatus) { v.Status, v.Rendering = "failed", nil }), false},
		{"status error on verified", st(func(v *BuildStatus) { v.Error = &BuildError{Class: "x"} }), false},
		{"status empty class", st(func(v *BuildStatus) { v.Status, v.Rendering, v.Error = "failed", nil, &BuildError{} }), false},
		{"status bad class", st(func(v *BuildStatus) { v.Status, v.Rendering, v.Error = "failed", nil, &BuildError{Class: "Bad Class"} }), false},
		{"status running finished", st(func(v *BuildStatus) { v.Status, v.Rendering = "running", nil }), false},
		{"status running ok", st(func(v *BuildStatus) { v.Status, v.Rendering, v.FinishedAt = "running", nil, nil }), true},
		{"status verified unfinished", st(func(v *BuildStatus) { v.FinishedAt = nil }), false},
		{"status translate source", st(func(v *BuildStatus) { v.VectorsSource = sp("model") }), false},
		{"status translate proposed", st(func(v *BuildStatus) { v.VectorsProposed = ip(1) }), false},
		{"status translate accepted", st(func(v *BuildStatus) { v.VectorsAccepted = ip(1) }), false},
		{"status translate correlation", st(func(v *BuildStatus) { v.Correlation = sp("c") }), false},
		{"status generate fields", st(func(v *BuildStatus) { v.Kind, v.VectorsSource, v.VectorsProposed = "generate", sp("model"), ip(2) }), true},
		{"status rendering on queued", st(func(v *BuildStatus) { v.Status, v.FinishedAt = "queued", nil }), false},
		{"status rendering on failed", st(func(v *BuildStatus) { v.Status, v.Error = "failed", &BuildError{Class: "x"} }), false},
		{"status bad rendering", st(func(v *BuildStatus) { v.Rendering = rend(func(r *Rendering) { r.Lang = "" }) }), false},
	}
	for _, r := range rows {
		err := r.v.validate()
		if r.ok && err != nil {
			t.Errorf("%s: unexpected %v", r.name, err)
		}
		if !r.ok && err == nil {
			t.Errorf("%s: accepted", r.name)
		}
	}
}
