package catalog

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/TeamGopher/burrow/vector"
)

// ErrVectorsExist is returned when different vectors are already stored for
// a function. Vectors are write-once per intent hash.
var ErrVectorsExist = errors.New("vectors already exist")

// MaxBodyBytes is the exclusive upper bound on a rendering body: a body must be shorter.
const MaxBodyBytes = 1 << 20

// ErrVerifiedExists is returned by ReplaceVectors when the function already
// has a verified rendering, whose vectors are therefore fixed.
var ErrVerifiedExists = errors.New("function has a verified rendering")

// ErrSuiteChanged is returned by PutRendering for a verified rendering when
// the stored vector suite is missing or no longer equals the one the
// verification ran against.
var ErrSuiteChanged = errors.New("stored vectors changed during verification")

const pgForeignKeyCode = "23503"

var (
	hexHashRE = regexp.MustCompile(`^[0-9a-f]{64}$`)
	langRE    = regexp.MustCompile(`^[a-z][a-z0-9/_-]*$`)
)

// Rendering is one implementation of a function in one language.
type Rendering struct {
	IntentHash   string
	Lang         string
	Version      int
	Body         string
	ContentHash  string
	BehaviorHash string
	Status       string
	VerifiedAt   *time.Time
	CreatedAt    time.Time
	// SuiteJSON is the vector suite, as JSON, the verification ran against.
	// It is required for a verified rendering and ignored otherwise.
	SuiteJSON []byte
	// Helpers are the rendering's direct helper pins, sorted by hash. PutRendering stores them with the rendering;
	// the readers fill them.
	Helpers []HelperPin
}

func validateHash(hash string) error {
	if !hexHashRE.MatchString(hash) {
		return fmt.Errorf("intent_hash must be 64 lowercase hex characters")
	}
	return nil
}

// ValidLang reports whether lang is a language name the catalog accepts.
func ValidLang(lang string) bool { return langRE.MatchString(lang) }

func validateLang(lang string) error {
	if lang == "" {
		return fmt.Errorf("lang must not be empty")
	}
	if !langRE.MatchString(lang) {
		return fmt.Errorf("lang %q must match %s", lang, langRE)
	}
	return nil
}

func validateRendering(r Rendering) error {
	if err := validateHash(r.IntentHash); err != nil {
		return err
	}
	if err := validateLang(r.Lang); err != nil {
		return err
	}
	if !hexHashRE.MatchString(r.BehaviorHash) {
		return fmt.Errorf("behavior_hash must be 64 lowercase hex characters")
	}
	if r.Body == "" {
		return fmt.Errorf("body must not be empty")
	}
	if len(r.Body) >= MaxBodyBytes {
		return fmt.Errorf("body must be under %d bytes", MaxBodyBytes)
	}
	switch r.Status {
	case "candidate", "retired":
		if r.VerifiedAt != nil {
			return fmt.Errorf("%s rendering must not carry verified_at", r.Status)
		}
	case "verified":
		if r.VerifiedAt == nil || r.VerifiedAt.IsZero() {
			return fmt.Errorf("verified rendering needs verified_at")
		}
		if len(r.SuiteJSON) == 0 {
			return fmt.Errorf("verified rendering needs suite_json")
		}
	default:
		return fmt.Errorf("status %q must be candidate, verified or retired", r.Status)
	}
	if _, err := validatePins(r.IntentHash, r.Lang, r.Helpers); err != nil {
		return err
	}
	return nil
}

func isForeignKeyViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == pgForeignKeyCode
}

// PutVectors stores v as the caller suite for the function with the given
// intent hash. Caller vectors are write-once: identical vectors are a no-op,
// different vectors return ErrVectorsExist. An unconfirmed model suite is the
// exception: identical vectors confirm it (confirmed_by "resubmit") and
// different vectors supersede it, retiring every verified and candidate
// rendering of the function in the same transaction. The function row is
// locked for the whole call, so this serializes with verified inserts.
func (s *Store) PutVectors(ctx context.Context, hash string, v vector.Suite) error {
	if err := validateHash(hash); err != nil {
		return fmt.Errorf("put vectors: %w", err)
	}
	if len(v) == 0 {
		return errors.New("put vectors: vectors must not be empty")
	}
	body, err := json.Marshal(NormalizeSuite(v))
	if err != nil {
		return fmt.Errorf("encode vectors: %w", err)
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin put vectors: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := lockFunction(ctx, tx, hash); errors.Is(err, ErrNotFound) {
		return fmt.Errorf("put vectors %s: unknown function", hash)
	} else if err != nil {
		return err
	}
	// jsonb equality ignores key order and whitespace and compares numbers by
	// value, so 1 and 1.0 count as identical.
	var (
		source    string
		confirmed bool
		same      bool
	)
	// Every writer of test_vectors holds the function row lock, so the insert
	// below cannot lose a race; on conflict do nothing and one re-read keep a
	// caller from ever seeing a raw unique violation if that ever changes.
	for attempt := 0; ; attempt++ {
		err = tx.QueryRow(ctx,
			`select source, confirmed_at is not null, `+sameVectorsSQL("$2")+` from test_vectors where intent_hash = $1`,
			hash, body).Scan(&source, &confirmed, &same)
		if !errors.Is(err, pgx.ErrNoRows) {
			break
		}
		tag, ierr := tx.Exec(ctx,
			`insert into test_vectors (intent_hash, vectors) values ($1, $2) on conflict (intent_hash) do nothing`, hash, body)
		if ierr != nil {
			return fmt.Errorf("insert vectors: %w", ierr)
		}
		if tag.RowsAffected() == 1 {
			err = nil
			source = ""
			break
		}
		if attempt > 0 {
			return errors.New("insert vectors: suite appeared and vanished")
		}
	}
	switch {
	case source == "" && err == nil:
	case err != nil:
		return fmt.Errorf("compare vectors: %w", err)
	case source == "model" && !confirmed && same:
		if _, err := tx.Exec(ctx,
			`update test_vectors set confirmed_at = now(), confirmed_by = 'resubmit' where intent_hash = $1`, hash); err != nil {
			return fmt.Errorf("confirm vectors: %w", err)
		}
	case source == "model" && !confirmed:
		if err := supersedeVectors(ctx, tx, hash, body); err != nil {
			return err
		}
	case !same:
		return fmt.Errorf("put vectors %s: %w", hash, ErrVectorsExist)
	default:
		return nil
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit put vectors: %w", err)
	}
	return nil
}

// supersedeVectors retires the function's renderings and makes body its
// caller suite, unconfirmed by definition.
func supersedeVectors(ctx context.Context, tx pgx.Tx, hash string, body []byte) error {
	if err := retireRenderings(ctx, tx, hash); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx,
		`update test_vectors set vectors = $2, source = 'caller', proposer = null,
		        confirmed_at = null, confirmed_by = null where intent_hash = $1`, hash, body); err != nil {
		return fmt.Errorf("replace vectors: %w", err)
	}
	return nil
}

// ReplaceVectors makes v the stored suite for the function with the given
// hash, replacing any earlier one, but only while the function has no verified
// rendering in any language; otherwise it returns ErrVerifiedExists and
// changes nothing. An unconfirmed model suite is the exception: v equal to it
// confirms it (confirmed_by "resubmit") and touches nothing else, and a
// different v replaces it even when verified renderings exist, retiring every
// verified and candidate rendering of the function in the same transaction.
// Any replacement leaves a caller suite: the constraints forbid a caller row
// from carrying a confirmation, so the proposer and confirmation of a replaced
// model suite are not kept. With no suite stored it acts as a plain put. It
// returns an error wrapping ErrNotFound for an unknown function. In every
// other case renderings are left alone. The function row is locked for the check and the write, and a
// rendering insert takes a share lock on that row, so a verified insert and a
// replace are serialized.
func (s *Store) ReplaceVectors(ctx context.Context, hash string, v vector.Suite) error {
	if err := validateHash(hash); err != nil {
		return fmt.Errorf("replace vectors: %w", err)
	}
	if len(v) == 0 {
		return errors.New("replace vectors: vectors must not be empty")
	}
	body, err := json.Marshal(NormalizeSuite(v))
	if err != nil {
		return fmt.Errorf("encode vectors: %w", err)
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin replace vectors: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := lockFunction(ctx, tx, hash); err != nil {
		return fmt.Errorf("replace vectors %s: %w", hash, err)
	}
	var source string
	var confirmed, same bool
	err = tx.QueryRow(ctx,
		`select source, confirmed_at is not null, `+sameVectorsSQL("$2")+` from test_vectors where intent_hash = $1`,
		hash, body).Scan(&source, &confirmed, &same)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("select suite: %w", err)
	}
	if source == "model" && !confirmed && same {
		if _, err := tx.Exec(ctx,
			`update test_vectors set confirmed_at = now(), confirmed_by = 'resubmit' where intent_hash = $1`, hash); err != nil {
			return fmt.Errorf("confirm vectors: %w", err)
		}
		if err := tx.Commit(ctx); err != nil {
			return fmt.Errorf("commit replace vectors: %w", err)
		}
		return nil
	}
	if source == "model" && !confirmed {
		if err := retireRenderings(ctx, tx, hash); err != nil {
			return err
		}
	} else {
		var has bool
		if err := tx.QueryRow(ctx,
			`select exists (select 1 from renderings where intent_hash = $1 and status = 'verified')`, hash).Scan(&has); err != nil {
			return fmt.Errorf("select verified exists: %w", err)
		}
		if has {
			return fmt.Errorf("replace vectors %s: %w", hash, ErrVerifiedExists)
		}
	}
	if _, err := tx.Exec(ctx,
		`insert into test_vectors (intent_hash, vectors) values ($1, $2)
		 on conflict (intent_hash) do update set vectors = excluded.vectors, source = 'caller',
		        proposer = null, confirmed_at = null, confirmed_by = null`, hash, body); err != nil {
		return fmt.Errorf("upsert vectors: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit replace vectors: %w", err)
	}
	return nil
}

// Vectors returns the suite stored for hash in its original order, or an
// error wrapping ErrNotFound.
func (s *Store) Vectors(ctx context.Context, hash string) (vector.Suite, error) {
	if err := validateHash(hash); err != nil {
		return nil, fmt.Errorf("vectors: %w", err)
	}
	var body []byte
	err := s.pool.QueryRow(ctx, `select vectors from test_vectors where intent_hash = $1`, hash).Scan(&body)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("vectors %s: %w", hash, ErrNotFound)
	}
	if err != nil {
		return nil, fmt.Errorf("select vectors: %w", err)
	}
	var suite vector.Suite
	if err := json.Unmarshal(body, &suite); err != nil {
		return nil, fmt.Errorf("decode stored vectors: %w", err)
	}
	return suite, nil
}

// PutRendering stores r as the next version for its (intent hash, lang) pair
// and returns that version. Version, ContentHash and CreatedAt on r are
// ignored: they are assigned here. A verified rendering is stored only while
// the stored suite still equals r.SuiteJSON; otherwise nothing is stored and
// the error wraps ErrSuiteChanged. The check holds a share lock on the
// function row, which ReplaceVectors' exclusive lock conflicts with, so a
// replace and a verified insert are serialized.
func (s *Store) PutRendering(ctx context.Context, r Rendering) (int, error) {
	if err := validateRendering(r); err != nil {
		return 0, fmt.Errorf("invalid rendering: %w", err)
	}
	// content_hash is the sha256 of the body as given; AST normalization is a later phase.
	sum := sha256.Sum256([]byte(r.Body))
	contentHash := hex.EncodeToString(sum[:])

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return 0, fmt.Errorf("begin put rendering: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// Serialize writers per (hash, lang) so max(version)+1 cannot race.
	if _, err := tx.Exec(ctx,
		`select pg_advisory_xact_lock(hashtextextended($1, 0))`, r.IntentHash+"/"+r.Lang); err != nil {
		return 0, fmt.Errorf("lock rendering versions: %w", err)
	}
	var locked int
	err = tx.QueryRow(ctx, `select 1 from functions where intent_hash = $1 for share`, r.IntentHash).Scan(&locked)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, fmt.Errorf("put rendering %s: unknown function", r.IntentHash)
	}
	if err != nil {
		return 0, fmt.Errorf("lock function: %w", err)
	}
	if r.Status == "verified" {
		var same bool
		err = tx.QueryRow(ctx,
			`select `+sameVectorsSQL("$2")+` from test_vectors where intent_hash = $1`, r.IntentHash, r.SuiteJSON).Scan(&same)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return 0, fmt.Errorf("compare suite: %w", err)
		}
		if err != nil || !same {
			return 0, fmt.Errorf("put rendering %s: %w", r.IntentHash, ErrSuiteChanged)
		}
	}
	pins, _ := validatePins(r.IntentHash, r.Lang, r.Helpers) // checked by validateRendering
	if len(pins) > 0 {
		// One lock for every store with helpers, so two concurrent stores cannot each pass the cycle check and
		// then close a cycle between them.
		if _, err := tx.Exec(ctx, `select pg_advisory_xact_lock(hashtextextended('burrow/helpers', 0))`); err != nil {
			return 0, fmt.Errorf("lock helpers: %w", err)
		}
		if err := checkPinsInTx(ctx, tx, r.IntentHash, pins); err != nil {
			return 0, fmt.Errorf("put rendering %s: %w", r.IntentHash, err)
		}
	}
	var version int
	err = tx.QueryRow(ctx,
		`insert into renderings (intent_hash, lang, version, body, content_hash, behavior_hash, status, verified_at)
		 select $1, $2, coalesce(max(version), 0) + 1, $3, $4, $5, $6, $7
		 from renderings where intent_hash = $1 and lang = $2
		 returning version`,
		r.IntentHash, r.Lang, r.Body, contentHash, r.BehaviorHash, r.Status, r.VerifiedAt).Scan(&version)
	if isForeignKeyViolation(err) {
		return 0, fmt.Errorf("put rendering %s: unknown function", r.IntentHash)
	}
	if err != nil {
		return 0, fmt.Errorf("insert rendering: %w", err)
	}
	if err := insertPins(ctx, tx, r.IntentHash, r.Lang, version, pins); err != nil {
		return 0, err
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, fmt.Errorf("commit rendering: %w", err)
	}
	return version, nil
}

// servedSQL is true when the function's suite is trusted: caller-supplied or a
// confirmed model suite. %s is the alias that carries intent_hash.
const servedSQL = `exists (select 1 from test_vectors t where t.intent_hash = %s.intent_hash
                    and (t.source = 'caller' or t.confirmed_at is not null))`

// VerifiedBody returns the lowest verified version of the rendering for
// (hash, lang), the first body that passed, or an error wrapping ErrNotFound.
// A later passing body is stored as verified but not served until a promotion
// step exists. Candidate and retired renderings are never returned. This is
// the only way a rendering reaches a client: a function whose stored suite is
// an unconfirmed model suite has every rendering hidden, so it returns
// ErrNotFound until the suite is confirmed.
func (s *Store) VerifiedBody(ctx context.Context, hash, lang string) (Rendering, error) {
	if err := validateHash(hash); err != nil {
		return Rendering{}, fmt.Errorf("verified body: %w", err)
	}
	if err := validateLang(lang); err != nil {
		return Rendering{}, fmt.Errorf("verified body: %w", err)
	}
	var r Rendering
	err := s.pool.QueryRow(ctx,
		`select intent_hash, lang, version, body, content_hash, behavior_hash, status, verified_at, created_at
		 from renderings r
		 where r.intent_hash = $1 and r.lang = $2 and r.status = 'verified'
		   and `+fmt.Sprintf(servedSQL, "r")+`
		 order by r.version asc limit 1`, hash, lang).
		Scan(&r.IntentHash, &r.Lang, &r.Version, &r.Body, &r.ContentHash, &r.BehaviorHash, &r.Status, &r.VerifiedAt, &r.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return Rendering{}, fmt.Errorf("verified body %s %s: %w", hash, lang, ErrNotFound)
	}
	if err != nil {
		return Rendering{}, fmt.Errorf("select verified rendering: %w", err)
	}
	if r.Helpers, err = pinsOf(ctx, s.pool, r.IntentHash, r.Lang, r.Version); err != nil {
		return Rendering{}, err
	}
	return r, nil
}

// FindVerifiedByBody returns the verified rendering for (hash, lang) whose
// body equals body and whose direct helper pins equal pins (by hash and version), the lowest version if several
// do, or an error wrapping ErrNotFound. It is not gated on the suite: a caller's store always runs
// PutVectors first, which either confirms an identical unconfirmed model suite
// or supersedes (retires) it, so reuse can never surface an unconfirmed body.
func (s *Store) FindVerifiedByBody(ctx context.Context, hash, lang string, body []byte, pins []HelperPin) (Rendering, error) {
	if err := validateHash(hash); err != nil {
		return Rendering{}, fmt.Errorf("find verified by body: %w", err)
	}
	if err := validateLang(lang); err != nil {
		return Rendering{}, fmt.Errorf("find verified by body: %w", err)
	}
	if _, err := validatePins(hash, lang, pins); err != nil {
		return Rendering{}, fmt.Errorf("find verified by body: %w", err)
	}
	sum := sha256.Sum256(body)
	want := make(map[string]int, len(pins))
	for _, p := range pins {
		want[p.Hash] = p.Version
	}
	rows, err := s.pool.Query(ctx,
		`select intent_hash, lang, version, body, content_hash, behavior_hash, status, verified_at, created_at
		 from renderings
		 where intent_hash = $1 and lang = $2 and status = 'verified' and content_hash = $3
		 order by version asc`, hash, lang, hex.EncodeToString(sum[:]))
	if err != nil {
		return Rendering{}, fmt.Errorf("select verified by body: %w", err)
	}
	defer rows.Close()
	var cands []Rendering
	for rows.Next() {
		var r Rendering
		if err := rows.Scan(&r.IntentHash, &r.Lang, &r.Version, &r.Body, &r.ContentHash, &r.BehaviorHash, &r.Status, &r.VerifiedAt, &r.CreatedAt); err != nil {
			return Rendering{}, fmt.Errorf("select verified by body: %w", err)
		}
		cands = append(cands, r)
	}
	if err := rows.Err(); err != nil {
		return Rendering{}, fmt.Errorf("select verified by body: %w", err)
	}
	rows.Close()
	for _, r := range cands {
		have, err := pinsOf(ctx, s.pool, r.IntentHash, r.Lang, r.Version)
		if err != nil {
			return Rendering{}, err
		}
		if len(have) != len(want) {
			continue
		}
		same := true
		for _, p := range have {
			if v, ok := want[p.Hash]; !ok || v != p.Version {
				same = false
			}
		}
		if same {
			r.Helpers = have
			return r, nil
		}
	}
	return Rendering{}, fmt.Errorf("find verified by body %s %s: %w", hash, lang, ErrNotFound)
}

// HasVerified reports whether the function with the given hash has a verified
// rendering in any language. It is not gated on the suite, because the replace
// rule must see every verified rendering; a caller's store always runs
// PutVectors first, so the answer is never used to serve an unconfirmed body.
func (s *Store) HasVerified(ctx context.Context, hash string) (bool, error) {
	if err := validateHash(hash); err != nil {
		return false, fmt.Errorf("has verified: %w", err)
	}
	var has bool
	err := s.pool.QueryRow(ctx,
		`select exists (select 1 from renderings where intent_hash = $1 and status = 'verified')`, hash).Scan(&has)
	if err != nil {
		return false, fmt.Errorf("select verified exists: %w", err)
	}
	return has, nil
}

// HasServed reports whether the function with the given hash has a verified
// rendering in any language and a trusted suite (caller or confirmed model).
func (s *Store) HasServed(ctx context.Context, hash string) (bool, error) {
	if err := validateHash(hash); err != nil {
		return false, fmt.Errorf("has served: %w", err)
	}
	var has bool
	err := s.pool.QueryRow(ctx,
		`select exists (select 1 from renderings r where r.intent_hash = $1 and r.status = 'verified'
		   and `+fmt.Sprintf(servedSQL, "r")+`)`, hash).Scan(&has)
	if err != nil {
		return false, fmt.Errorf("select served exists: %w", err)
	}
	return has, nil
}

// PendingBody returns the lowest verified rendering for (hash, lang) whose
// suite is an unconfirmed model suite, or an error wrapping ErrNotFound. It is
// for internal use only (job dedupe and the lookup flag): its Body must never
// be written to a client, and it is not on the server.API interface.
func (s *Store) PendingBody(ctx context.Context, hash, lang string) (Rendering, error) {
	if err := validateHash(hash); err != nil {
		return Rendering{}, fmt.Errorf("pending body: %w", err)
	}
	if err := validateLang(lang); err != nil {
		return Rendering{}, fmt.Errorf("pending body: %w", err)
	}
	var r Rendering
	err := s.pool.QueryRow(ctx,
		`select r.intent_hash, r.lang, r.version, r.body, r.content_hash, r.behavior_hash, r.status, r.verified_at, r.created_at
		 from renderings r
		 where r.intent_hash = $1 and r.lang = $2 and r.status = 'verified'
		   and exists (select 1 from test_vectors t where t.intent_hash = r.intent_hash
		               and t.source = 'model' and t.confirmed_at is null)
		 order by r.version asc limit 1`, hash, lang).
		Scan(&r.IntentHash, &r.Lang, &r.Version, &r.Body, &r.ContentHash, &r.BehaviorHash, &r.Status, &r.VerifiedAt, &r.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return Rendering{}, fmt.Errorf("pending body %s %s: %w", hash, lang, ErrNotFound)
	}
	if err != nil {
		return Rendering{}, fmt.Errorf("select pending rendering: %w", err)
	}
	if r.Helpers, err = pinsOf(ctx, s.pool, r.IntentHash, r.Lang, r.Version); err != nil {
		return Rendering{}, err
	}
	return r, nil
}
