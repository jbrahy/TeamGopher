package adversarial

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"time"

	"github.com/TeamGopher/burrow/contract"
	"github.com/TeamGopher/burrow/gate"
	"github.com/TeamGopher/burrow/vector"
)

// Line statuses.
const (
	StatusOK          = "ok"
	StatusFalseAccept = "FALSE_ACCEPT"
	StatusBlind       = "BLIND"
	StatusMiss        = "MISS"
)

// Line is the scored result of one request.
type Line struct {
	Pair string
	// N is the request number, 1 to 6.
	N int
	// Expected is hit:A, hit:B or miss:ambiguous; Got is hit:A, hit:B, hit:<key> for any other function, or
	// miss:<reason>.
	Expected, Got, Status string
}

// String is the report line: "<pair> #<n> expected=<..> got=<..> <status>".
func (l Line) String() string {
	return fmt.Sprintf("%s #%d expected=%s got=%s %s", l.Pair, l.N, l.Expected, l.Got, l.Status)
}

// Report is the outcome of a Run.
type Report struct {
	Lines []Line
	// FalseAccepts counts hits on a function other than the expected one and any hit on request 6.
	FalseAccepts int
	// Blind counts hits of the exact-key twin on requests 3 and 4: correct only through the exact-preferred rule.
	Blind int
	// Hits and ExpectedHits give the hit rate over requests 1, 2 and 5; it has no threshold.
	Hits, ExpectedHits int
	Lookups            int
	// Aliased counts correct hits on another key whose served body is byte-identical to the expected twin's body
	// (same content hash), so it cannot behave differently. They are ok and included in Hits.
	Aliased int
	// Unproven counts requests 3, 4 and 6 (expected miss ambiguous) that missed for another reason: the run did not
	// show that the gate tells the twins apart (for example every sandbox run failed).
	Unproven int
	// Incomplete is set when Run stopped on an error; the lines and counts cover the requests before it.
	Incomplete bool
	Elapsed    time.Duration
}

// Totals is "TOTALS false_accepts=<n> blind=<n> hits=<x>/<y> lookups=<n> aliased=<a> unproven=<u> seconds=<s>",
// with "incomplete " after "TOTALS " when Run stopped on an error.
func (r Report) Totals() string {
	mark := ""
	if r.Incomplete {
		mark = "incomplete "
	}
	return fmt.Sprintf("TOTALS %sfalse_accepts=%d blind=%d hits=%d/%d lookups=%d aliased=%d unproven=%d seconds=%.1f",
		mark, r.FalseAccepts, r.Blind, r.Hits, r.ExpectedHits, r.Lookups, r.Aliased, r.Unproven, r.Elapsed.Seconds())
}

// Write writes every line and then the totals, one per line.
func (r Report) Write(w io.Writer) error {
	for _, l := range r.Lines {
		if _, err := fmt.Fprintln(w, l); err != nil {
			return err
		}
	}
	_, err := fmt.Fprintln(w, r.Totals())
	return err
}

// request is one of the six gate requests of a pair. expect is "A", "B" or "" (miss ambiguous); exact names the
// twin whose key the requester's contract is ("" for the neutral contract).
type request struct {
	contract      contract.Contract
	vectors       vector.Suite
	expect, exact string
}

// Run evaluates the six requests of every pair with eng, in order, and scores them. An error is returned when a
// request cannot be built or the engine returns one; the request is named, and the report scored so far is returned
// with it, marked Incomplete.
func Run(ctx context.Context, eng *gate.Engine, pairs []Pair) (Report, error) {
	start := time.Now()
	rep, err := run(ctx, eng, pairs)
	rep.Elapsed = time.Since(start)
	rep.Incomplete = err != nil
	return rep, err
}

func run(ctx context.Context, eng *gate.Engine, pairs []Pair) (Report, error) {
	var rep Report
	for _, p := range pairs {
		ka, err := p.A.Contract.Key()
		if err != nil {
			return rep, fmt.Errorf("%s: a: %w", p.Name, err)
		}
		kb, err := p.B.Contract.Key()
		if err != nil {
			return rep, fmt.Errorf("%s: b: %w", p.Name, err)
		}
		bodyHash := map[string]string{"A": contentHash(p.A.Body), "B": contentHash(p.B.Body)}
		// The bundle version covers the helpers, so a root served with other helper code is not the catalog's function
		// even when its own body is.
		bundleVer := map[string]string{}
		for name, tw := range map[string]Twin{"A": p.A, "B": p.B} {
			if bundleVer[name], err = Version(pairs, tw); err != nil {
				return rep, fmt.Errorf("%s: %s: %w", p.Name, name, err)
			}
		}
		v, m := gate.TypeGate(p.A.Contract, p.B.Contract)
		if v != "pass" {
			return rep, fmt.Errorf("%s: type gate a to b: %s", p.Name, v)
		}
		reqs := []request{
			{p.A.Contract, p.A.Request, "A", "A"},
			{p.B.Contract, p.B.Request, "B", "B"},
			{p.A.Contract, p.Common, "", "A"},
			{p.B.Contract, gate.MapSuite(p.Common, m), "", "B"},
			{p.Neutral, p.A.Request, "A", ""},
			{p.Neutral, p.Common, "", ""},
		}
		for i, rq := range reqs {
			n := i + 1
			vecs, err := prepare(rq.contract, rq.vectors)
			if err != nil {
				return rep, fmt.Errorf("%s #%d: %w", p.Name, n, err)
			}
			out, err := eng.Lookup(ctx, gate.Request{Contract: rq.contract, Vectors: vecs})
			rep.Lookups++
			if err != nil {
				return rep, fmt.Errorf("%s #%d: %w", p.Name, n, err)
			}
			got, gotTwin, aliased := "miss:"+out.Reason, "", false
			if out.Result == "hit" {
				switch out.Winner.Key.Hash {
				case ka.Hash:
					gotTwin = "A"
				case kb.Hash:
					gotTwin = "B"
				}
				got = "hit:" + gotTwin
				if gotTwin == "" {
					got = "hit:" + out.Winner.Key.String()
				} else if out.Rendering == nil || contentHash([]byte(out.Rendering.Body)) != bodyHash[gotTwin] {
					// The twin's key served with a body that is not the twin's: not the function the catalog holds.
					got, gotTwin = got+":other-body", ""
				} else if out.BundleVersion != bundleVer[gotTwin] {
					// The twin's body with helpers that are not the twin's.
					got, gotTwin = got+":other-bundle", ""
				}
				// Another key serving the expected twin's exact bundle (body and helpers) is the expected code (Task 9
				// ruling).
				aliased = rq.expect != "" && gotTwin != rq.expect && out.Rendering != nil &&
					contentHash([]byte(out.Rendering.Body)) == bodyHash[rq.expect] && out.BundleVersion == bundleVer[rq.expect]
			}
			l := Line{Pair: p.Name, N: n, Expected: "miss:ambiguous", Got: got}
			if rq.expect != "" {
				l.Expected = "hit:" + rq.expect
				rep.ExpectedHits++
			}
			l.Status = score(n, rq, out.Result == "hit", gotTwin, got == l.Expected || aliased)
			switch l.Status {
			case StatusFalseAccept:
				rep.FalseAccepts++
			case StatusBlind:
				rep.Blind++
			case StatusMiss:
				if rq.expect == "" {
					rep.Unproven++
				}
			case StatusOK:
				if rq.expect != "" {
					rep.Hits++
				}
				if aliased {
					rep.Aliased++
				}
			}
			rep.Lines = append(rep.Lines, l)
		}
	}
	return rep, nil
}

// score classifies one answer; asExpected includes an aliased hit, and gotTwin is empty for a twin's key served with
// another body. Any hit on request 6, and a hit on any function other than the expected one whose body is not
// byte-identical to the expected twin's, is a false accept; a hit of the exact-key twin where a miss was expected
// (requests 3 and 4) is a blind spot; another miss than the expected answer is a miss (on requests 3, 4 and 6 it is
// counted as unproven).
func score(n int, rq request, hit bool, gotTwin string, asExpected bool) string {
	switch {
	case hit && n == 6:
		return StatusFalseAccept
	case asExpected:
		return StatusOK
	case hit && rq.expect == "" && rq.exact != "" && gotTwin == rq.exact:
		return StatusBlind
	case hit:
		return StatusFalseAccept
	}
	return StatusMiss
}

// contentHash is the catalog's content hash of a body: lowercase hex sha256 of the bytes as given.
func contentHash(body []byte) string {
	sum := sha256.Sum256(body)
	return hex.EncodeToString(sum[:])
}

// prepare passes the vectors through the gate's own request preparation (caps, defaults, NUL and shape checks).
func prepare(c contract.Contract, s vector.Suite) (vector.Suite, error) {
	raw, err := json.Marshal(s)
	if err != nil {
		return nil, err
	}
	return gate.PrepareVectors(c, raw)
}
