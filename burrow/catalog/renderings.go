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
}

func validateHash(hash string) error {
	if !hexHashRE.MatchString(hash) {
		return fmt.Errorf("intent_hash must be 64 lowercase hex characters")
	}
	return nil
}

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
	default:
		return fmt.Errorf("status %q must be candidate, verified or retired", r.Status)
	}
	return nil
}

func isForeignKeyViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == pgForeignKeyCode
}

// PutVectors stores v for the function with the given intent hash. Vectors
// are write-once: identical vectors are a no-op, different vectors return
// ErrVectorsExist.
func (s *Store) PutVectors(ctx context.Context, hash string, v vector.Suite) error {
	if err := validateHash(hash); err != nil {
		return fmt.Errorf("put vectors: %w", err)
	}
	if len(v) == 0 {
		return errors.New("put vectors: vectors must not be empty")
	}
	body, err := json.Marshal(v)
	if err != nil {
		return fmt.Errorf("encode vectors: %w", err)
	}
	tag, err := s.pool.Exec(ctx,
		`insert into test_vectors (intent_hash, vectors) values ($1, $2)
		 on conflict (intent_hash) do nothing`, hash, body)
	if isForeignKeyViolation(err) {
		return fmt.Errorf("put vectors %s: unknown function", hash)
	}
	if err != nil {
		return fmt.Errorf("insert vectors: %w", err)
	}
	if tag.RowsAffected() == 1 {
		return nil
	}
	// jsonb equality ignores key order and whitespace and compares numbers by
	// value, so 1 and 1.0 count as identical.
	var same bool
	err = s.pool.QueryRow(ctx,
		`select vectors = $2::jsonb from test_vectors where intent_hash = $1`, hash, body).Scan(&same)
	if err != nil {
		return fmt.Errorf("compare vectors: %w", err)
	}
	if !same {
		return fmt.Errorf("put vectors %s: %w", hash, ErrVectorsExist)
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
// ignored: they are assigned here.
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
	if err := tx.Commit(ctx); err != nil {
		return 0, fmt.Errorf("commit rendering: %w", err)
	}
	return version, nil
}

// VerifiedBody returns the highest verified version of the rendering for
// (hash, lang), or an error wrapping ErrNotFound. Candidate and retired
// renderings are never returned.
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
		 from renderings
		 where intent_hash = $1 and lang = $2 and status = 'verified'
		 order by version desc limit 1`, hash, lang).
		Scan(&r.IntentHash, &r.Lang, &r.Version, &r.Body, &r.ContentHash, &r.BehaviorHash, &r.Status, &r.VerifiedAt, &r.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return Rendering{}, fmt.Errorf("verified body %s %s: %w", hash, lang, ErrNotFound)
	}
	if err != nil {
		return Rendering{}, fmt.Errorf("select verified rendering: %w", err)
	}
	return r, nil
}
