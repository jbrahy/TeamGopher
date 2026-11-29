package catalog

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/TeamGopher/burrow/contract"
)

const (
	maxVerifierNameBytes = 128
	maxReasonBytes       = 200
	storeTimeout         = 5 * time.Second
)

var verifierNameRE = regexp.MustCompile(`^[a-z0-9][a-z0-9._/-]*$`)

// ValidateVerifierName checks name against the verifier-name rule: a first
// lowercase letter or digit then lowercase letters, digits, dots, slashes
// and dashes, at most 128 bytes.
func ValidateVerifierName(name string) error {
	if len(name) > maxVerifierNameBytes || !verifierNameRE.MatchString(name) {
		return fmt.Errorf("verifier name must match %s and be at most %d bytes", verifierNameRE, maxVerifierNameBytes)
	}
	return nil
}

// ReasonVerifier is a Verifier that can also explain its verdict.
type ReasonVerifier interface {
	Verifier
	// VerifyWithReason is Verify plus a short reason for the verdict.
	VerifyWithReason(ctx context.Context, want, candidate contract.Contract) (bool, string, error)
}

// PreChecker is a Verifier with a cheap local check that is decided before the
// cache is read. The cache key ignores the order of outputs, so any check that
// depends on raw contract text must run first.
type PreChecker interface {
	// PreCheck reports whether the pair can match at all. A false answer is a
	// final verdict; an error is returned to the caller.
	PreCheck(want, candidate contract.Contract) (pass bool, err error)
}

// CachedVerifier remembers Inner's verdicts in the verifier_verdicts table,
// keyed by the want and candidate intent hashes and Name. A hit never calls
// Inner. Name should identify the model and prompt, so a change of either
// starts with an empty cache. The cache is an optimization: a database error
// falls back to Inner and never fails the call.
type CachedVerifier struct {
	Store *Store
	Inner Verifier
	Name  string
	// Log, when set, receives one line when the cache cannot be read or
	// written. The line names an error class only.
	Log func(line string)
}

// Verify runs Inner's pre-check, if it has one, then returns the stored
// verdict for the pair, else asks Inner and stores a successful answer. A
// failed pre-check is returned without touching the cache. Errors from Inner
// are not stored.
func (c *CachedVerifier) Verify(ctx context.Context, want, candidate contract.Contract) (bool, error) {
	if err := ValidateVerifierName(c.Name); err != nil {
		return false, err
	}
	if pc, ok := c.Inner.(PreChecker); ok {
		pass, err := pc.PreCheck(want, candidate)
		if err != nil {
			return false, err
		}
		if !pass {
			return false, nil
		}
	}
	wk, err := want.Key()
	if err != nil {
		return false, fmt.Errorf("cached verifier want key: %w", err)
	}
	ck, err := candidate.Key()
	if err != nil {
		return false, fmt.Errorf("cached verifier candidate key: %w", err)
	}
	var matched bool
	err = c.Store.pool.QueryRow(ctx,
		`select matched from verifier_verdicts where want_hash = $1 and candidate_hash = $2 and verifier = $3`,
		wk.Hash, ck.Hash, c.Name).Scan(&matched)
	switch {
	case err == nil:
		return matched, nil
	case !errors.Is(err, pgx.ErrNoRows) && ctx.Err() == nil:
		c.logf("verdict cache read failed: database error")
	}
	ok, reason, err := c.ask(ctx, want, candidate)
	if err != nil {
		return false, err
	}
	// The answer is already paid for, so the write outlives a cancelled
	// caller. A failed write (database error, or a candidate not in functions
	// so the foreign key refuses it) only means this verdict is not remembered.
	wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), storeTimeout)
	defer cancel()
	_, werr := c.Store.pool.Exec(wctx,
		`insert into verifier_verdicts (want_hash, candidate_hash, verifier, matched, reason)
		 values ($1, $2, $3, $4, $5) on conflict do nothing`,
		wk.Hash, ck.Hash, c.Name, ok, CleanReason(reason))
	var pgErr *pgconn.PgError
	if werr != nil && !(errors.As(werr, &pgErr) && pgErr.Code == "23503") {
		c.logf("verdict cache write failed: database error")
	}
	return ok, nil
}

func (c *CachedVerifier) logf(line string) {
	if c.Log != nil {
		c.Log(line)
	}
}

func (c *CachedVerifier) ask(ctx context.Context, want, candidate contract.Contract) (bool, string, error) {
	if rv, ok := c.Inner.(ReasonVerifier); ok {
		return rv.VerifyWithReason(ctx, want, candidate)
	}
	ok, err := c.Inner.Verify(ctx, want, candidate)
	return ok, "", err
}

// CleanReason removes control characters and Unicode format characters
// (including zero-width and bidi controls) from s and cuts it to at most 200
// bytes on a rune boundary.
func CleanReason(s string) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return -1
		}
		return r
	}, s)
	if len(s) <= maxReasonBytes {
		return s
	}
	cut := maxReasonBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

// Verdict is one stored verifier verdict.
type Verdict struct {
	WantHash      string
	CandidateHash string
	Verifier      string
	Matched       bool
	Reason        string
	Created       time.Time
	// WantPath and CandidatePath are the intent paths of the functions when
	// they are stored, else empty.
	WantPath      string
	CandidatePath string
}

// Verdicts lists stored verdicts newest first, at most limit, for one
// verifier name or for all when verifier is empty.
func (s *Store) Verdicts(ctx context.Context, verifier string, limit int) ([]Verdict, error) {
	rows, err := s.pool.Query(ctx,
		`select v.want_hash, v.candidate_hash, v.verifier, v.matched, v.reason, v.created_at,
		        coalesce(w.intent_path, ''), coalesce(c.intent_path, '')
		 from verifier_verdicts v
		 left join functions w on w.intent_hash = v.want_hash
		 left join functions c on c.intent_hash = v.candidate_hash
		 where ($1 = '' or v.verifier = $1)
		 order by v.created_at desc, v.want_hash, v.candidate_hash
		 limit $2`, verifier, limit)
	if err != nil {
		return nil, fmt.Errorf("list verdicts: %w", err)
	}
	defer rows.Close()
	var out []Verdict
	for rows.Next() {
		var v Verdict
		if err := rows.Scan(&v.WantHash, &v.CandidateHash, &v.Verifier, &v.Matched, &v.Reason, &v.Created, &v.WantPath, &v.CandidatePath); err != nil {
			return nil, fmt.Errorf("scan verdict: %w", err)
		}
		out = append(out, v)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list verdicts: %w", err)
	}
	return out, nil
}

// ClearVerdicts deletes the stored verdicts of one verifier name, or all of
// them when verifier is empty, and returns how many were deleted.
func (s *Store) ClearVerdicts(ctx context.Context, verifier string) (int64, error) {
	tag, err := s.pool.Exec(ctx,
		`delete from verifier_verdicts where ($1 = '' or verifier = $1)`, verifier)
	if err != nil {
		return 0, fmt.Errorf("clear verdicts: %w", err)
	}
	return tag.RowsAffected(), nil
}
