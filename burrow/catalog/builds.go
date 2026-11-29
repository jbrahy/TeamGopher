package catalog

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// ErrActiveBuild is returned by CreateGenerateBuild when the function already
// has a queued or running generate build.
var ErrActiveBuild = errors.New("function already has an active generate build")

// ErrBuildLockTimeout is returned by LockBuild when the lock stayed held for
// the whole wait.
var ErrBuildLockTimeout = errors.New("build lock wait timed out")

// buildLockClass is the first int of the two-int advisory key LockBuild takes.
// The second int is hashtext('build/' || hash || '/' || lang).
//
// Postgres keeps the one-bigint and the two-int advisory forms in separate
// key spaces (the lock tag carries a form marker), so this key can never equal
// the one-bigint pg_advisory_xact_lock(hashtextextended(hash/lang, 0)) that
// PutRendering takes, whatever the hash values: a build holding its lock does
// not block its own rendering insert. Two different pairs can share a
// hashtext value; that only serializes them needlessly and is harmless.
const buildLockClass = 4242

// buildLockPoll is how often a waiting LockBuild retries.
var buildLockPoll = time.Second

const (
	maxDetailBytes  = 2048
	maxBuildAttempt = 4
)

var (
	buildIDRE    = regexp.MustCompile(`^[0-9a-f]{32}$`)
	errorClassRE = regexp.MustCompile(`^[a-z][a-z_]{0,39}$`)
	// CorrelationRE is the form of a correlation string.
	CorrelationRE = regexp.MustCompile(`^[!-~]{1,128}$`)
)

// Build is one recorded attempt to create a rendering in a language.
type Build struct {
	ID, IntentHash, Lang, Origin, Status, Translator, ErrorClass string
	// Kind is "translate" or "generate". VectorsSource and Correlation are
	// empty when null; for a generate build Translator holds the generator name.
	Kind, VectorsSource, Correlation string
	ReferenceVersion, Version        *int
	VectorsProposed, VectorsAccepted *int
	Attempts                         int
	CreatedAt                        time.Time
	StartedAt, FinishedAt            *time.Time
	// Provenance is who asked for a generate build, or nil. It is copied to the rendering's provenance (source
	// generate) when the build finishes verified or unconfirmed.
	Provenance *Provenance
}

// BuildAttempt is one translate-and-verify round of a build.
type BuildAttempt struct {
	Attempt          int
	Status           string
	RenderingVersion *int
	Detail           string
	Duration         time.Duration
}

func newBuildID() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("random build id: %w", err)
	}
	return hex.EncodeToString(b), nil
}

func validateBuildID(id string) error {
	if !buildIDRE.MatchString(id) {
		return fmt.Errorf("build id must be 32 lowercase hex characters")
	}
	return nil
}

func validateOrigin(origin string) error {
	if origin != "cli" && origin != "http" {
		return fmt.Errorf("origin %q must be cli or http", origin)
	}
	return nil
}

// cleanDetail drops control characters other than newline and tab and caps
// the result at 2048 bytes without splitting a rune.
func cleanDetail(s string) string {
	s = strings.ToValidUTF8(s, "")
	s = strings.Map(func(r rune) rune {
		if r == '\n' || r == '\t' {
			return r
		}
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r < 0xa0) {
			return -1
		}
		return r
	}, s)
	if len(s) <= maxDetailBytes {
		return s
	}
	cut := maxDetailBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

func isFKViolation(err error) bool {
	var pe *pgconn.PgError
	return errors.As(err, &pe) && pe.Code == "23503"
}

// CreateBuild records a queued build of (hash, lang) and returns its id. The
// error wraps ErrNotFound for an unknown function.
func (s *Store) CreateBuild(ctx context.Context, hash, lang, origin, translator string) (string, error) {
	if err := validateHash(hash); err != nil {
		return "", err
	}
	if err := validateLang(lang); err != nil {
		return "", err
	}
	if err := validateOrigin(origin); err != nil {
		return "", err
	}
	if translator == "" {
		return "", fmt.Errorf("translator must not be empty")
	}
	id, err := newBuildID()
	if err != nil {
		return "", err
	}
	_, err = s.pool.Exec(ctx,
		`insert into builds (id, intent_hash, lang, origin, status, translator)
		 values ($1, $2, $3, $4, 'queued', $5)`, id, hash, lang, origin, translator)
	if isFKViolation(err) {
		return "", fmt.Errorf("create build %s: %w", hash, ErrNotFound)
	}
	if err != nil {
		return "", fmt.Errorf("create build %s: %w", hash, err)
	}
	return id, nil
}

// CreateGenerateBuild records a queued generate build of (hash, go) and
// returns its id. generator (stored in the translator column) must not be
// empty. correlation is empty or matches ^[!-~]{1,128}$. The error wraps
// ErrNotFound for an unknown function and ErrActiveBuild when the function
// already has a queued or running generate build.
func (s *Store) CreateGenerateBuild(ctx context.Context, hash, origin, generator, correlation string) (string, error) {
	return s.CreateGenerateBuildWithProvenance(ctx, hash, origin, generator, correlation, nil)
}

// CreateGenerateBuildWithProvenance is CreateGenerateBuild that also records
// prov (nil for none) on the build; prov must be valid.
func (s *Store) CreateGenerateBuildWithProvenance(ctx context.Context, hash, origin, generator, correlation string, prov *Provenance) (string, error) {
	if err := validateHash(hash); err != nil {
		return "", err
	}
	if err := validateOrigin(origin); err != nil {
		return "", err
	}
	if generator == "" {
		return "", fmt.Errorf("generator must not be empty")
	}
	if correlation != "" && !CorrelationRE.MatchString(correlation) {
		return "", fmt.Errorf("correlation must match %s", CorrelationRE)
	}
	var pp Provenance
	if prov != nil {
		if err := prov.Validate(); err != nil {
			return "", err
		}
		pp = *prov
	}
	id, err := newBuildID()
	if err != nil {
		return "", err
	}
	// The function row lock serializes creators, so the check and the insert
	// cannot interleave with another creator for the same function.
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return "", fmt.Errorf("begin create generate build: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := lockFunction(ctx, tx, hash); errors.Is(err, ErrNotFound) {
		return "", fmt.Errorf("create generate build %s: %w", hash, ErrNotFound)
	} else if err != nil {
		return "", err
	}
	var active int
	if err := tx.QueryRow(ctx,
		`select count(*) from builds where intent_hash = $1 and lang = 'go' and kind = 'generate' and status in ('queued', 'running')`,
		hash).Scan(&active); err != nil {
		return "", fmt.Errorf("create generate build %s: %w", hash, err)
	}
	if active > 0 {
		return "", fmt.Errorf("create generate build %s: %w", hash, ErrActiveBuild)
	}
	if _, err := tx.Exec(ctx,
		`insert into builds (id, intent_hash, lang, origin, status, translator, kind, correlation,
		     prov_project, prov_run_id, prov_leaf_id)
		 values ($1, $2, 'go', $3, 'queued', $4, 'generate', nullif($5, ''), nullif($6, ''), nullif($7, ''), nullif($8, ''))`,
		id, hash, origin, generator, correlation, pp.Project, pp.RunID, pp.LeafID); err != nil {
		return "", fmt.Errorf("create generate build %s: %w", hash, err)
	}
	if err := tx.Commit(ctx); err != nil {
		return "", fmt.Errorf("commit create generate build %s: %w", hash, err)
	}
	return id, nil
}

// ActiveBuild returns the id and status (queued or running) of the build of
// the given kind that is waiting or running for (hash, go), or an error
// wrapping ErrNotFound when there is none. CreateGenerateBuild allows at most
// one such generate build per function.
func (s *Store) ActiveBuild(ctx context.Context, hash, kind string) (id, status string, err error) {
	if err := validateHash(hash); err != nil {
		return "", "", err
	}
	if kind != "translate" && kind != "generate" {
		return "", "", fmt.Errorf("kind %q must be translate or generate", kind)
	}
	err = s.pool.QueryRow(ctx,
		`select id, status from builds
		 where intent_hash = $1 and lang = 'go' and kind = $2 and status in ('queued', 'running')
		 order by created_at limit 1`, hash, kind).Scan(&id, &status)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", "", fmt.Errorf("active build %s: %w", hash, ErrNotFound)
	}
	if err != nil {
		return "", "", fmt.Errorf("active build %s: %w", hash, err)
	}
	return id, status, nil
}

// StartGenerate moves a queued generate build to running. It has no
// reference rendering, so reference_version stays null.
func (s *Store) StartGenerate(ctx context.Context, id string) error {
	if err := validateBuildID(id); err != nil {
		return err
	}
	tag, err := s.pool.Exec(ctx,
		`update builds set status = 'running', started_at = now()
		 where id = $1 and kind = 'generate' and status = 'queued'`, id)
	if err != nil {
		return fmt.Errorf("start generate %s: %w", id, err)
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("build %s not a queued generate build", id)
	}
	return nil
}

// SetBuildVectors records where a running generate build got its vectors
// ("caller" or "model") and, when known, how many the proposer returned and
// how many survived validation (0 to 12 each, nil for unknown).
func (s *Store) SetBuildVectors(ctx context.Context, id, source string, proposed, accepted *int) error {
	if err := validateBuildID(id); err != nil {
		return err
	}
	if source != "caller" && source != "model" {
		return fmt.Errorf("vectors source %q must be caller or model", source)
	}
	for _, n := range []*int{proposed, accepted} {
		if n != nil && (*n < 0 || *n > 12) {
			return fmt.Errorf("vector count %d out of range 0 to 12", *n)
		}
	}
	if proposed != nil && accepted != nil && *accepted > *proposed {
		return fmt.Errorf("accepted vectors %d exceed proposed %d", *accepted, *proposed)
	}
	tag, err := s.pool.Exec(ctx,
		`update builds set vectors_source = $2, vectors_proposed = $3, vectors_accepted = $4
		 where id = $1 and kind = 'generate' and status = 'running'`, id, source, proposed, accepted)
	if err != nil {
		return fmt.Errorf("set build vectors %s: %w", id, err)
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("build %s not a running generate build", id)
	}
	return nil
}

// LatestBuild returns the id of the newest build (by finished_at) of the given
// function, language, kind and status, or an error wrapping ErrNotFound.
func (s *Store) LatestBuild(ctx context.Context, hash, lang, kind, status string) (string, error) {
	if err := validateHash(hash); err != nil {
		return "", err
	}
	if err := validateLang(lang); err != nil {
		return "", err
	}
	if kind != "translate" && kind != "generate" {
		return "", fmt.Errorf("kind %q must be translate or generate", kind)
	}
	var id string
	err := s.pool.QueryRow(ctx,
		`select id from builds
		 where intent_hash = $1 and lang = $2 and kind = $3 and status = $4 and finished_at is not null
		 order by finished_at desc, created_at desc limit 1`, hash, lang, kind, status).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", fmt.Errorf("latest build %s: %w", hash, ErrNotFound)
	}
	if err != nil {
		return "", fmt.Errorf("latest build %s: %w", hash, err)
	}
	return id, nil
}

// StartBuild moves a queued build to running against the given reference
// rendering version.
func (s *Store) StartBuild(ctx context.Context, id string, referenceVersion int) error {
	if err := validateBuildID(id); err != nil {
		return err
	}
	tag, err := s.pool.Exec(ctx,
		`update builds set status = 'running', reference_version = $2, started_at = now()
		 where id = $1 and status = 'queued'`, id, referenceVersion)
	if err != nil {
		return fmt.Errorf("start build %s: %w", id, err)
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("build %s not in state queued", id)
	}
	return nil
}

// PutBuildAttempt records one attempt of a build. Detail is stripped of
// control characters and capped at 2048 bytes. The error wraps ErrNotFound for
// an unknown build.
func (s *Store) PutBuildAttempt(ctx context.Context, id string, a BuildAttempt) error {
	if err := validateBuildID(id); err != nil {
		return err
	}
	if a.Attempt < 1 || a.Attempt > maxBuildAttempt {
		return fmt.Errorf("attempt %d out of range 1 to %d", a.Attempt, maxBuildAttempt)
	}
	if a.Duration < 0 {
		return fmt.Errorf("attempt duration must not be negative")
	}
	_, err := s.pool.Exec(ctx,
		`insert into build_attempts (build_id, attempt, status, rendering_version, detail, duration_ms)
		 values ($1, $2, $3, $4, $5, $6)`,
		id, a.Attempt, a.Status, a.RenderingVersion, cleanDetail(a.Detail), a.Duration.Milliseconds())
	if isFKViolation(err) {
		return fmt.Errorf("put build attempt %s: %w", id, ErrNotFound)
	}
	if err != nil {
		return fmt.Errorf("put build attempt %s: %w", id, err)
	}
	return nil
}

// FinishBuild moves a running or queued build to verified (version required,
// no error class), unconfirmed (generate builds only: version required, no
// error class) or failed (no version). errorClass is a short machine word
// matching ^[a-z][a-z_]{0,39}$, or empty for none; free text belongs in an
// attempt's detail. A build with provenance that finishes with a version
// records that provenance on the rendering (source generate), in the same
// transaction; when that version has no rendering nothing is recorded.
func (s *Store) FinishBuild(ctx context.Context, id, status string, version *int, errorClass string) error {
	if err := validateBuildID(id); err != nil {
		return err
	}
	if errorClass != "" && !errorClassRE.MatchString(errorClass) {
		return fmt.Errorf("error class must match %s", errorClassRE)
	}
	switch status {
	case "verified":
		if version == nil {
			return fmt.Errorf("a verified build needs a version")
		}
		if errorClass != "" {
			return fmt.Errorf("a verified build cannot have an error class")
		}
	case "unconfirmed":
		if version == nil {
			return fmt.Errorf("an unconfirmed build needs a version")
		}
		if errorClass != "" {
			return fmt.Errorf("an unconfirmed build cannot have an error class")
		}
	case "failed":
		if version != nil {
			return fmt.Errorf("a failed build cannot have a version")
		}
	default:
		return fmt.Errorf("finish status %q must be verified, unconfirmed or failed", status)
	}
	// The build's provenance is copied to the stored rendering in the same transaction as the finish.
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin finish build %s: %w", id, err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var hash, lang string
	var project, runID, leafID *string
	err = tx.QueryRow(ctx,
		`update builds set status = $2, version = $3, error_class = nullif($4, ''), finished_at = now()
		 where id = $1 and status in ('running', 'queued') and ($2 <> 'unconfirmed' or kind = 'generate')
		 returning intent_hash, lang, prov_project, prov_run_id, prov_leaf_id`,
		id, status, version, errorClass).Scan(&hash, &lang, &project, &runID, &leafID)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("finish build %s: %w", id, err)
	}
	if err == nil {
		if version != nil && project != nil && runID != nil && leafID != nil {
			// Inserts nothing when (hash, lang, version) has no rendering, so a missing rendering never fails the finish.
			if _, err := tx.Exec(ctx,
				`insert into rendering_provenance (intent_hash, lang, version, project, run_id, leaf_id, source)
				 select $1, $2, $3, $4, $5, $6, 'generate'
				 where exists (select 1 from renderings where intent_hash = $1 and lang = $2 and version = $3)
				 on conflict do nothing`,
				hash, lang, *version, *project, *runID, *leafID); err != nil {
				return fmt.Errorf("finish build %s: copy provenance: %w", id, err)
			}
		}
		if err := tx.Commit(ctx); err != nil {
			return fmt.Errorf("commit finish build %s: %w", id, err)
		}
		return nil
	}
	_ = tx.Rollback(ctx)
	if status == "unconfirmed" {
		if b, gerr := s.GetBuild(ctx, id); gerr == nil && b.Kind != "generate" {
			return fmt.Errorf("build %s is a %s build; status unconfirmed is only valid for generate builds", id, b.Kind)
		}
	}
	return fmt.Errorf("build %s not in state running or queued", id)
}

// GetBuild returns the build with its attempt count, or an error wrapping
// ErrNotFound.
func (s *Store) GetBuild(ctx context.Context, id string) (Build, error) {
	if err := validateBuildID(id); err != nil {
		return Build{}, err
	}
	var b Build
	var project, runID, leafID *string
	err := s.pool.QueryRow(ctx,
		`select b.id, b.intent_hash, b.lang, b.origin, b.status, b.translator, coalesce(b.error_class, ''),
		        b.kind, coalesce(b.vectors_source, ''), coalesce(b.correlation, ''),
		        b.reference_version, b.version, b.vectors_proposed, b.vectors_accepted,
		        (select count(*) from build_attempts a where a.build_id = b.id),
		        b.created_at, b.started_at, b.finished_at, b.prov_project, b.prov_run_id, b.prov_leaf_id
		 from builds b where b.id = $1`, id).Scan(
		&b.ID, &b.IntentHash, &b.Lang, &b.Origin, &b.Status, &b.Translator, &b.ErrorClass,
		&b.Kind, &b.VectorsSource, &b.Correlation,
		&b.ReferenceVersion, &b.Version, &b.VectorsProposed, &b.VectorsAccepted, &b.Attempts, &b.CreatedAt, &b.StartedAt, &b.FinishedAt,
		&project, &runID, &leafID)
	if errors.Is(err, pgx.ErrNoRows) {
		return Build{}, fmt.Errorf("get build %s: %w", id, ErrNotFound)
	}
	if err != nil {
		return Build{}, fmt.Errorf("get build %s: %w", id, err)
	}
	if project != nil && runID != nil && leafID != nil {
		b.Provenance = &Provenance{Project: *project, RunID: *runID, LeafID: *leafID}
	}
	return b, nil
}

// FailInterruptedBuilds marks every queued or running build of the given
// origin failed with error class "interrupted" and returns how many it
// changed. It is only correct at single-instance startup for one origin: it
// cannot tell a build another live process is still running from an
// interrupted one. The service startup code must call it, once, before it
// accepts work.
func (s *Store) FailInterruptedBuilds(ctx context.Context, origin string) (int, error) {
	if err := validateOrigin(origin); err != nil {
		return 0, err
	}
	tag, err := s.pool.Exec(ctx,
		`update builds set status = 'failed', error_class = 'interrupted', finished_at = now()
		 where origin = $1 and status in ('queued', 'running')`, origin)
	if err != nil {
		return 0, fmt.Errorf("fail interrupted builds: %w", err)
	}
	return int(tag.RowsAffected()), nil
}

// LockBuild takes the session advisory lock for (hash, lang) on one dedicated
// pooled connection and returns the function that releases it. It polls every
// second until the lock is free, wait has passed or ctx ends; a timeout wraps
// ErrBuildLockTimeout and a done ctx wraps the context error. unlock is safe
// to call more than once and does not depend on ctx: it unlocks with a fresh
// 5 second context and, if that fails, closes the connection so the session
// lock dies with it. The caller must always run unlock, normally with defer.
// A waiter holds no pooled connection between polls (each poll acquires one
// and returns it when the lock was not granted), so waiters cannot exhaust the
// pool and starve the holder; only the holder keeps a connection.
// The lock spans processes and a crashed holder loses it with its connection.
func (s *Store) LockBuild(ctx context.Context, hash, lang string, wait time.Duration) (unlock func(), err error) {
	if err := validateHash(hash); err != nil {
		return nil, err
	}
	if err := validateLang(lang); err != nil {
		return nil, err
	}
	name := "build/" + hash + "/" + lang
	deadline := time.Now().Add(wait)
	var conn *pgxpool.Conn
	for {
		if err := ctx.Err(); err != nil {
			return nil, fmt.Errorf("lock build %s %s: %w", hash, lang, err)
		}
		c, err := s.pool.Acquire(ctx)
		if err != nil {
			return nil, fmt.Errorf("lock build %s %s: %w", hash, lang, err)
		}
		if err := ctx.Err(); err != nil {
			c.Release() // nothing was sent: the connection is healthy
			return nil, fmt.Errorf("lock build %s %s: %w", hash, lang, err)
		}
		var got bool
		if err := c.QueryRow(ctx, `select pg_try_advisory_lock($1, hashtext($2))`,
			buildLockClass, name).Scan(&got); err != nil {
			// the lock may have been granted before the error: drop the session
			_ = c.Conn().Close(context.Background())
			c.Release()
			return nil, fmt.Errorf("lock build %s %s: %w", hash, lang, err)
		}
		if got {
			conn = c
			break
		}
		c.Release() // not granted: a waiter keeps no connection between polls
		if afterBuildLockPoll != nil {
			afterBuildLockPoll()
		}
		left := time.Until(deadline)
		if left <= 0 {
			return nil, fmt.Errorf("lock build %s %s: %w", hash, lang, ErrBuildLockTimeout)
		}
		timer := time.NewTimer(min(buildLockPoll, left))
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, fmt.Errorf("lock build %s %s: %w", hash, lang, ctx.Err())
		case <-timer.C:
		}
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			uctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			var ok bool
			if err := conn.QueryRow(uctx, `select pg_advisory_unlock($1, hashtext($2))`,
				buildLockClass, name).Scan(&ok); err != nil || !ok {
				_ = conn.Conn().Close(context.Background())
			}
			conn.Release()
		})
	}, nil
}

// afterBuildLockPoll is a test hook called after each poll that did not get the lock.
var afterBuildLockPoll func()

// BuildAttempts returns the recorded attempts of a build in attempt order. An
// unknown build has none.
func (s *Store) BuildAttempts(ctx context.Context, id string) ([]BuildAttempt, error) {
	if err := validateBuildID(id); err != nil {
		return nil, err
	}
	rows, err := s.pool.Query(ctx,
		`select attempt, status, rendering_version, detail, duration_ms
		 from build_attempts where build_id = $1 order by attempt`, id)
	if err != nil {
		return nil, fmt.Errorf("build attempts %s: %w", id, err)
	}
	defer rows.Close()
	var out []BuildAttempt
	for rows.Next() {
		var a BuildAttempt
		var ms int64
		if err := rows.Scan(&a.Attempt, &a.Status, &a.RenderingVersion, &a.Detail, &ms); err != nil {
			return nil, fmt.Errorf("build attempts %s: %w", id, err)
		}
		a.Duration = time.Duration(ms) * time.Millisecond
		out = append(out, a)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("build attempts %s: %w", id, err)
	}
	return out, nil
}
