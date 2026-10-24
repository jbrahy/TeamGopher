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

	"github.com/TeamGopher/burrow/contract"
)

const (
	maxVerifierNameBytes = 128
	maxReasonBytes       = 200
	// PrecheckReasonPrefix starts the reason of a verdict decided locally
	// without the model. Such verdicts are never cached.
	PrecheckReasonPrefix = "precheck:"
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

// CachedVerifier remembers Inner's verdicts in the verifier_verdicts table,
// keyed by the want and candidate intent hashes and Name. A hit never calls
// Inner. Name should identify the model and prompt, so a change of either
// starts with an empty cache. The cache is an optimization: a database error
// falls back to Inner and never fails the call.
type CachedVerifier struct {
	Store *Store
	Inner Verifier
	Name  string
}

// Verify returns the stored verdict for the pair, else asks Inner and stores
// a successful answer. Verdicts decided by local pre-checks and errors from
// Inner are not stored.
func (c *CachedVerifier) Verify(ctx context.Context, want, candidate contract.Contract) (bool, error) {
	if err := ValidateVerifierName(c.Name); err != nil {
		return false, err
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
	case !errors.Is(err, pgx.ErrNoRows):
		return c.inner(ctx, want, candidate)
	}
	ok, reason, err := c.ask(ctx, want, candidate)
	if err != nil {
		return false, err
	}
	if strings.HasPrefix(reason, PrecheckReasonPrefix) {
		return ok, nil
	}
	// A failed write (database error, or a candidate not in functions so the
	// foreign key refuses it) only means this verdict is not remembered.
	_, _ = c.Store.pool.Exec(ctx,
		`insert into verifier_verdicts (want_hash, candidate_hash, verifier, matched, reason)
		 values ($1, $2, $3, $4, $5) on conflict do nothing`,
		wk.Hash, ck.Hash, c.Name, ok, CleanReason(reason))
	return ok, nil
}

func (c *CachedVerifier) inner(ctx context.Context, want, candidate contract.Contract) (bool, error) {
	ok, _, err := c.ask(ctx, want, candidate)
	return ok, err
}

func (c *CachedVerifier) ask(ctx context.Context, want, candidate contract.Contract) (bool, string, error) {
	if rv, ok := c.Inner.(ReasonVerifier); ok {
		return rv.VerifyWithReason(ctx, want, candidate)
	}
	ok, err := c.Inner.Verify(ctx, want, candidate)
	return ok, "", err
}

// CleanReason removes control characters from s and cuts it to at most 200
// bytes on a rune boundary.
func CleanReason(s string) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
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
