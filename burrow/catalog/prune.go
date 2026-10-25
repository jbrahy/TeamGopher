package catalog

import (
	"context"
	"errors"
	"fmt"
)

const pruneSQL = `
	delete from renderings r
	using (
		select intent_hash, lang, version,
		       row_number() over (partition by intent_hash, lang order by version desc) as rn
		from renderings
		where status = 'candidate' and ($1 = '' or intent_hash = $1) and ($2 = '' or lang = $2)
	) c
	where r.intent_hash = c.intent_hash and r.lang = c.lang and r.version = c.version
	  and r.status = 'candidate' and c.rn > $3
	  and not exists (select 1 from rendering_helpers h
	                  where h.helper_hash = r.intent_hash and h.helper_lang = r.lang and h.helper_version = r.version)`

var errKeep = errors.New("keep must be at least 1")

// PruneCandidates deletes every candidate rendering for (hash, lang) except
// the newest keep by version and returns how many it deleted. Verified and
// retired renderings are never touched. keep must be at least 1.
func (s *Store) PruneCandidates(ctx context.Context, hash, lang string, keep int) (int, error) {
	if err := validateHash(hash); err != nil {
		return 0, fmt.Errorf("prune candidates: %w", err)
	}
	if err := validateLang(lang); err != nil {
		return 0, fmt.Errorf("prune candidates: %w", err)
	}
	return s.prune(ctx, hash, lang, keep)
}

// PruneAllCandidates is PruneCandidates for every language of the function
// with the given intent hash, or for every function when hash is empty.
func (s *Store) PruneAllCandidates(ctx context.Context, hash string, keep int) (int, error) {
	if hash != "" {
		if err := validateHash(hash); err != nil {
			return 0, fmt.Errorf("prune candidates: %w", err)
		}
	}
	return s.prune(ctx, hash, "", keep)
}

func (s *Store) prune(ctx context.Context, hash, lang string, keep int) (int, error) {
	if keep < 1 {
		return 0, fmt.Errorf("prune candidates: %w", errKeep)
	}
	tag, err := s.pool.Exec(ctx, pruneSQL, hash, lang, keep)
	if err != nil {
		return 0, fmt.Errorf("delete candidates: %w", err)
	}
	return int(tag.RowsAffected()), nil
}
