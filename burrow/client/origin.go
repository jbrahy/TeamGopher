package client

// Origin is GopherMind's per-leaf origin value.
type Origin string

const (
	OriginBuilt        Origin = "built"         // set by the caller for a leaf it wrote itself; never returned by Origin()
	OriginReused       Origin = "reused"        // a verified rendering was served
	OriginLookupMissed Origin = "lookup_missed" // nothing usable was served
	OriginNotEligible  Origin = "not_eligible"  // the contract has effects
)

// Origin maps a lookup result to an origin per docs/api.md: not_eligible when Eligible is false (wins over the
// rest), reused for an exact or similar hit with a rendering, lookup_missed otherwise (none, a hit with no
// rendering, awaiting_confirmation, a nil result).
func (r *LookupResult) Origin() Origin {
	if r == nil {
		return OriginLookupMissed
	}
	switch {
	case !r.Eligible:
		return OriginNotEligible
	case (r.Outcome == "exact" || r.Outcome == "similar") && r.Rendering != nil && !r.AwaitingConfirmation:
		return OriginReused
	}
	return OriginLookupMissed
}

// Origin maps a gate answer to an origin: not_eligible when Eligible is false, reused for a hit, lookup_missed
// otherwise. A hit is reused even when AwaitingConfirmation is set (the exact-key function waits for a model suite
// while another function passed the requester's vectors).
func (g *GateResult) Origin() Origin {
	switch {
	case g == nil:
		return OriginLookupMissed
	case !g.Eligible:
		return OriginNotEligible
	case g.Result != nil && *g.Result == "hit" && g.Rendering != nil:
		return OriginReused
	}
	return OriginLookupMissed
}
