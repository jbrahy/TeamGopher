package catalog

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/TeamGopher/burrow/vector"
)

// maxProposerBytes bounds the proposer label stored with a model suite.
const maxProposerBytes = 64

// ErrSuiteDigest is returned by ConfirmVectors when the stored suite does not
// have the digest the confirmer named.
var ErrSuiteDigest = errors.New("stored vectors differ from the confirmed digest")

// SuiteInfo describes the stored suite of a function.
type SuiteInfo struct {
	Source      string // "caller" or "model"
	Proposer    string // model and prompt version, empty for caller
	Confirmed   bool   // caller suites are trusted and report true
	ConfirmedBy string // "http", "cli", "resubmit" or empty
	Digest      string // SuiteDigest of the stored suite
}

// SuiteDigest returns the sha256, in lowercase hex, of the JSON encoding of s.
// Taken from a suite decoded from the database it does not depend on the key
// order or whitespace of the JSON the suite was submitted as.
func SuiteDigest(s vector.Suite) (string, error) {
	b, err := json.Marshal(NormalizeSuite(s))
	if err != nil {
		return "", fmt.Errorf("encode suite: %w", err)
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:]), nil
}

// suiteRow is one test_vectors row as read inside a transaction.
type suiteRow struct {
	info SuiteInfo
	body []byte
}

func scanSuite(row pgx.Row) (suiteRow, error) {
	var (
		r                suiteRow
		proposer, by     *string
		confirmedAtIsSet bool
	)
	if err := row.Scan(&r.info.Source, &proposer, &confirmedAtIsSet, &by, &r.body); err != nil {
		return suiteRow{}, err
	}
	if proposer != nil {
		r.info.Proposer = *proposer
	}
	if by != nil {
		r.info.ConfirmedBy = *by
	}
	r.info.Confirmed = r.info.Source == "caller" || confirmedAtIsSet
	var suite vector.Suite
	if err := json.Unmarshal(r.body, &suite); err != nil {
		return suiteRow{}, fmt.Errorf("decode stored vectors: %w", err)
	}
	d, err := SuiteDigest(suite)
	if err != nil {
		return suiteRow{}, err
	}
	r.info.Digest = d
	return r, nil
}

const selectSuite = `select source, proposer, confirmed_at is not null, confirmed_by, vectors from test_vectors where intent_hash = $1`

// VectorsInfo returns the trust state and digest of the suite stored for
// hash, or an error wrapping ErrNotFound when there is none.
func (s *Store) VectorsInfo(ctx context.Context, hash string) (SuiteInfo, error) {
	if err := validateHash(hash); err != nil {
		return SuiteInfo{}, fmt.Errorf("vectors info: %w", err)
	}
	r, err := scanSuite(s.pool.QueryRow(ctx, selectSuite, hash))
	if errors.Is(err, pgx.ErrNoRows) {
		return SuiteInfo{}, fmt.Errorf("vectors info %s: %w", hash, ErrNotFound)
	}
	if err != nil {
		return SuiteInfo{}, fmt.Errorf("select vectors info: %w", err)
	}
	return r.info, nil
}

// PutModelVectors stores v as an unconfirmed model-proposed suite for the
// function, holding the function row lock like every other write. inserted is false, and nothing changes, when a suite already
// exists (a caller may have won the race). proposer names the model and
// prompt version and is at most 64 bytes.
func (s *Store) PutModelVectors(ctx context.Context, hash string, v vector.Suite, proposer string) (bool, error) {
	if err := validateHash(hash); err != nil {
		return false, fmt.Errorf("put model vectors: %w", err)
	}
	if len(v) == 0 {
		return false, errors.New("put model vectors: vectors must not be empty")
	}
	if proposer == "" || len(proposer) > maxProposerBytes {
		return false, fmt.Errorf("put model vectors: proposer must be 1 to %d bytes", maxProposerBytes)
	}
	body, err := json.Marshal(NormalizeSuite(v))
	if err != nil {
		return false, fmt.Errorf("encode vectors: %w", err)
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return false, fmt.Errorf("begin put model vectors: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := lockFunction(ctx, tx, hash); errors.Is(err, ErrNotFound) {
		return false, fmt.Errorf("put model vectors %s: unknown function", hash)
	} else if err != nil {
		return false, err
	}
	tag, err := tx.Exec(ctx,
		`insert into test_vectors (intent_hash, vectors, source, proposer) values ($1, $2, 'model', $3)
		 on conflict (intent_hash) do nothing`, hash, body, proposer)
	if err != nil {
		return false, fmt.Errorf("insert model vectors: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return false, fmt.Errorf("commit put model vectors: %w", err)
	}
	return tag.RowsAffected() == 1, nil
}

// ConfirmVectors marks the model suite stored for hash as confirmed by the
// given path ("http" or "cli"), provided its digest is digest. The function
// row is locked, so a confirm is serialized with verified inserts and suite
// changes. A caller suite or an already confirmed one is left as it is. A
// digest mismatch wraps ErrSuiteDigest; no suite wraps ErrNotFound.
func (s *Store) ConfirmVectors(ctx context.Context, hash, digest, by string) (SuiteInfo, error) {
	if err := validateHash(hash); err != nil {
		return SuiteInfo{}, fmt.Errorf("confirm vectors: %w", err)
	}
	if !hexHashRE.MatchString(digest) {
		return SuiteInfo{}, errors.New("confirm vectors: digest must be 64 lowercase hex characters")
	}
	if by != "http" && by != "cli" {
		return SuiteInfo{}, errors.New("confirm vectors: by must be http or cli")
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return SuiteInfo{}, fmt.Errorf("begin confirm vectors: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := lockFunction(ctx, tx, hash); err != nil {
		return SuiteInfo{}, fmt.Errorf("confirm vectors %s: %w", hash, err)
	}
	r, err := scanSuite(tx.QueryRow(ctx, selectSuite, hash))
	if errors.Is(err, pgx.ErrNoRows) {
		return SuiteInfo{}, fmt.Errorf("confirm vectors %s: %w", hash, ErrNotFound)
	}
	if err != nil {
		return SuiteInfo{}, fmt.Errorf("select vectors: %w", err)
	}
	if r.info.Digest != digest {
		return SuiteInfo{}, fmt.Errorf("confirm vectors %s: %w", hash, ErrSuiteDigest)
	}
	if r.info.Confirmed {
		return r.info, nil
	}
	if _, err := tx.Exec(ctx,
		`update test_vectors set confirmed_at = now(), confirmed_by = $2 where intent_hash = $1`, hash, by); err != nil {
		return SuiteInfo{}, fmt.Errorf("confirm vectors: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return SuiteInfo{}, fmt.Errorf("commit confirm vectors: %w", err)
	}
	r.info.Confirmed, r.info.ConfirmedBy = true, by
	return r.info, nil
}

// lockFunction takes the exclusive row lock on the function, which a verified
// rendering insert's share lock conflicts with. It wraps ErrNotFound when the
// function is unknown.
func lockFunction(ctx context.Context, tx pgx.Tx, hash string) error {
	var locked string
	err := tx.QueryRow(ctx, `select intent_hash from functions where intent_hash = $1 for update`, hash).Scan(&locked)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return fmt.Errorf("lock function: %w", err)
	}
	return nil
}

// retireRenderings retires every verified and candidate rendering of the
// function. verified_at is kept as history. It refuses with ErrPinnedHelper while a live rendering pins one of them.
func retireRenderings(ctx context.Context, tx pgx.Tx, hash string) error {
	pinned, err := pinnedAmong(ctx, tx, hash)
	if err != nil {
		return err
	}
	if pinned {
		return fmt.Errorf("retire renderings %s: %w", hash, ErrPinnedHelper)
	}
	if _, err := tx.Exec(ctx,
		`update renderings set status = 'retired' where intent_hash = $1 and status in ('verified','candidate')`, hash); err != nil {
		return fmt.Errorf("retire renderings: %w", err)
	}
	return nil
}

// NormalizeSuite returns a copy of s in canonical form: a vector with a nil
// Input (which encodes as null) gets an empty one (which encodes as []). A
// zero-input vector can arrive either way, and jsonb treats null and [] as
// different values, so every path that persists, digests or compares a suite
// goes through this form. s is not modified.
func NormalizeSuite(s vector.Suite) vector.Suite {
	if s == nil {
		return nil
	}
	out := make(vector.Suite, len(s))
	copy(out, s)
	for i := range out {
		if out[i].Input == nil {
			out[i].Input = []json.RawMessage{}
		}
	}
	return out
}

// normalizedVectorsSQL wraps a jsonb expression so that a null "input" reads
// as []. It canonicalizes rows stored before NormalizeSuite existed, and
// suite JSON that was encoded from a nil Input, at comparison time.
func normalizedVectorsSQL(expr string) string {
	return `coalesce((select jsonb_agg(case when jsonb_typeof(e->'input') = 'null'
		then jsonb_set(e, '{input}', '[]'::jsonb) else e end order by o)
		from jsonb_array_elements(` + expr + `) with ordinality as t(e, o)), '[]'::jsonb)`
}

// sameVectorsSQL is a boolean expression: the stored vectors column equals
// the given jsonb parameter, with null inputs read as [] on both sides.
func sameVectorsSQL(param string) string {
	return normalizedVectorsSQL("vectors") + " = " + normalizedVectorsSQL(param+"::jsonb")
}
