package catalog

import (
	"context"
	"fmt"
	"regexp"
	"time"
)

var (
	provNameRE  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
	provRunIDRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,63}$`)
)

// Provenance is who stored a rendering. RunID has no "@", so "<project>@<run id>" stays parseable.
type Provenance struct{ Project, RunID, LeafID string }

// ProvenanceRecord is one recorded provenance of a rendering. Source is store or generate; RecordedAt is UTC.
type ProvenanceRecord struct {
	Provenance
	Source     string
	RecordedAt time.Time
}

// Validate reports the first field that does not match its pattern, as "provenance.<field> is invalid".
func (p Provenance) Validate() error {
	switch {
	case !provNameRE.MatchString(p.Project):
		return fmt.Errorf("provenance.project is invalid")
	case !provRunIDRE.MatchString(p.RunID):
		return fmt.Errorf("provenance.run_id is invalid")
	case !provNameRE.MatchString(p.LeafID):
		return fmt.Errorf("provenance.leaf_id is invalid")
	}
	return nil
}

// AddProvenance records p for the rendering (hash, lang, version) with source store or generate. A record with the
// same rendering and triple already stored is kept as it is. The error wraps ErrNotFound for an unknown rendering.
func (s *Store) AddProvenance(ctx context.Context, hash, lang string, version int, p Provenance, source string) error {
	if err := validateHash(hash); err != nil {
		return fmt.Errorf("add provenance: %w", err)
	}
	if err := validateLang(lang); err != nil {
		return fmt.Errorf("add provenance: %w", err)
	}
	if version < 1 {
		return fmt.Errorf("add provenance: version %d must be positive", version)
	}
	if err := p.Validate(); err != nil {
		return err
	}
	if source != "store" && source != "generate" {
		return fmt.Errorf("add provenance: source %q must be store or generate", source)
	}
	_, err := s.pool.Exec(ctx,
		`insert into rendering_provenance (intent_hash, lang, version, project, run_id, leaf_id, source)
		 values ($1, $2, $3, $4, $5, $6, $7) on conflict do nothing`,
		hash, lang, version, p.Project, p.RunID, p.LeafID, source)
	if isFKViolation(err) {
		return fmt.Errorf("add provenance %s %s v%d: %w", hash, lang, version, ErrNotFound)
	}
	if err != nil {
		return fmt.Errorf("add provenance %s %s v%d: %w", hash, lang, version, err)
	}
	return nil
}

// ProvenanceOf returns at most limit provenance records of the rendering (hash, lang, version), newest first. It
// returns an empty slice, never nil, when there are none. limit must be positive.
func (s *Store) ProvenanceOf(ctx context.Context, hash, lang string, version, limit int) ([]ProvenanceRecord, error) {
	if err := validateHash(hash); err != nil {
		return nil, fmt.Errorf("provenance of: %w", err)
	}
	if err := validateLang(lang); err != nil {
		return nil, fmt.Errorf("provenance of: %w", err)
	}
	if limit < 1 {
		return nil, fmt.Errorf("provenance of: limit %d must be positive", limit)
	}
	rows, err := s.pool.Query(ctx,
		`select project, run_id, leaf_id, source, recorded_at from rendering_provenance
		 where intent_hash = $1 and lang = $2 and version = $3
		 order by recorded_at desc, project, run_id, leaf_id limit $4`, hash, lang, version, limit)
	if err != nil {
		return nil, fmt.Errorf("provenance of %s: %w", hash, err)
	}
	defer rows.Close()
	out := []ProvenanceRecord{}
	for rows.Next() {
		var r ProvenanceRecord
		if err := rows.Scan(&r.Project, &r.RunID, &r.LeafID, &r.Source, &r.RecordedAt); err != nil {
			return nil, fmt.Errorf("provenance of %s: %w", hash, err)
		}
		r.RecordedAt = r.RecordedAt.UTC()
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("provenance of %s: %w", hash, err)
	}
	return out, nil
}
