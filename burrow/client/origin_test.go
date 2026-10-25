package client

import "testing"

func TestOriginTable(t *testing.T) {
	rend := &Rendering{Lang: "go"}
	rows := []struct {
		name string
		r    LookupResult
		want Origin
	}{
		{"exact with rendering", LookupResult{Outcome: "exact", Rendering: rend, Eligible: true}, OriginReused},
		{"similar with rendering", LookupResult{Outcome: "similar", Rendering: rend, Eligible: true}, OriginReused},
		{"none", LookupResult{Outcome: "none", Eligible: true}, OriginLookupMissed},
		{"exact with nil rendering", LookupResult{Outcome: "exact", Eligible: true}, OriginLookupMissed},
		{"awaiting confirmation", LookupResult{Outcome: "exact", AwaitingConfirmation: true, Eligible: true}, OriginLookupMissed},
		{"ineligible with rendering", LookupResult{Outcome: "exact", Rendering: rend, Eligible: false}, OriginNotEligible},
		{"ineligible with none", LookupResult{Outcome: "none", Eligible: false}, OriginNotEligible},
	}
	for _, row := range rows {
		if got := row.r.Origin(); got != row.want {
			t.Errorf("%s: %q, want %q", row.name, got, row.want)
		}
	}
}

func TestOriginNeverBuilt(t *testing.T) {
	for _, o := range []string{"exact", "similar", "none"} {
		for _, el := range []bool{true, false} {
			for _, rend := range []*Rendering{nil, {Lang: "go"}} {
				r := LookupResult{Outcome: o, Eligible: el, Rendering: rend}
				if r.Origin() == OriginBuilt || r.Origin() == "" {
					t.Errorf("%+v gave %q", r, r.Origin())
				}
			}
		}
	}
}
