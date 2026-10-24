package catalog

import (
	"context"
	"errors"
	"fmt"
)

// ErrEmbedder marks a failure of the embedder itself, as opposed to the
// database or the stored contract.
var ErrEmbedder = errors.New("embedder error")

// EmbedFunction embeds the stored contract with the given hash as a document
// and records the vector together with e's model. Errors identify the
// function by the short form of its hash and never include contract text.
func EmbedFunction(ctx context.Context, st *Store, e Embedder, hash string) error {
	if err := validateHash(hash); err != nil {
		return err
	}
	if err := validateModel(e.Model()); err != nil {
		return err
	}
	short := hash[:12]
	c, err := st.Get(ctx, hash)
	if err != nil {
		return fmt.Errorf("embed %s: load contract: %w", short, err)
	}
	canon, err := c.Canonical()
	if err != nil {
		return fmt.Errorf("embed %s: canonical form: %w", short, err)
	}
	v, err := e.Embed(ctx, canon, RoleDocument)
	if err != nil {
		return fmt.Errorf("embed %s: %w: %w", short, ErrEmbedder, err)
	}
	if _, err := vectorText(v); err != nil {
		return fmt.Errorf("embed %s: %w: %w", short, ErrEmbedder, err)
	}
	if err := st.SetEmbedding(ctx, hash, v, e.Model()); err != nil {
		return fmt.Errorf("embed %s: store embedding: %w", short, err)
	}
	return nil
}

// NeedsEmbedding returns the intent hashes of functions that have no
// embedding or whose embedding came from a model other than model, ordered by
// creation time then hash.
func (s *Store) NeedsEmbedding(ctx context.Context, model string) ([]string, error) {
	if err := validateModel(model); err != nil {
		return nil, err
	}
	rows, err := s.pool.Query(ctx,
		`select intent_hash from functions
		 where embedding is null or embedding_model is distinct from $1
		 order by created_at, intent_hash`, model)
	if err != nil {
		return nil, fmt.Errorf("select stale embeddings: %w", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var h string
		if err := rows.Scan(&h); err != nil {
			return nil, fmt.Errorf("scan hash: %w", err)
		}
		out = append(out, h)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate stale embeddings: %w", err)
	}
	return out, nil
}
