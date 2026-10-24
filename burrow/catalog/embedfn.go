package catalog

import (
	"context"
	"errors"
	"fmt"
	"net"

	"github.com/TeamGopher/burrow/contract"
)

// ErrEmbedder marks a failure of the embedder itself, as opposed to the
// database or the stored contract.
var ErrEmbedder = errors.New("embedder error")

// ErrEmbedderTimeout marks an embedder call that ran out of time or was
// cancelled.
var ErrEmbedderTimeout = errors.New("embedder timeout")

// EmbedFunction embeds the stored contract with the given hash as a document
// and records the vector together with e's model. Errors identify the
// function by the short form of its hash and never include contract text.
// When the embedder fails the error wraps only ErrEmbedder, or
// ErrEmbedderTimeout for a deadline or cancellation; the embedder's own error
// is dropped because its text may echo the contract.
func EmbedFunction(ctx context.Context, st *Store, e Embedder, hash string) error {
	if err := validateHash(hash); err != nil {
		return err
	}
	if err := validateModel(e.Model()); err != nil {
		return err
	}
	c, err := st.Get(ctx, hash)
	if err != nil {
		return fmt.Errorf("embed %s: load contract: %w", hash[:12], err)
	}
	return EmbedContract(ctx, st, e, hash, c)
}

// EmbedContract is EmbedFunction for a caller that already holds the stored
// contract c for hash, so it loads nothing.
func EmbedContract(ctx context.Context, st *Store, e Embedder, hash string, c contract.Contract) error {
	if err := validateHash(hash); err != nil {
		return err
	}
	if err := validateModel(e.Model()); err != nil {
		return err
	}
	short := hash[:12]
	canon, err := c.Canonical()
	if err != nil {
		return fmt.Errorf("embed %s: canonical form: %w", short, err)
	}
	v, err := e.Embed(ctx, canon, RoleDocument)
	if err != nil {
		var ne net.Error
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) || (errors.As(err, &ne) && ne.Timeout()) {
			return fmt.Errorf("embed %s: %w", short, ErrEmbedderTimeout)
		}
		return fmt.Errorf("embed %s: %w", short, ErrEmbedder)
	}
	if _, err := vectorText(v); err != nil {
		return fmt.Errorf("embed %s: %w", short, ErrEmbedder)
	}
	if err := st.SetEmbedding(ctx, hash, v, e.Model()); err != nil {
		return fmt.Errorf("embed %s: store embedding: %w", short, err)
	}
	return nil
}

// NeedsEmbedding returns the intent hashes of functions that have at least one
// verified rendering in some language and no embedding or an embedding from a
// model other than model, ordered by creation time then hash. Functions
// without a served verified rendering (one whose suite is a caller suite or a
// confirmed model suite) are never searched, so they are not embedded.
func (s *Store) NeedsEmbedding(ctx context.Context, model string) ([]string, error) {
	if err := validateModel(model); err != nil {
		return nil, err
	}
	rows, err := s.pool.Query(ctx,
		`select intent_hash from functions
		 where (embedding is null or embedding_model is distinct from $1)
		   and exists (select 1 from renderings r where r.intent_hash = functions.intent_hash and r.status = 'verified'
		        and `+fmt.Sprintf(servedSQL, "r")+`)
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

// HasEmbedding reports whether the function with the given hash has an
// embedding made by model.
func (s *Store) HasEmbedding(ctx context.Context, hash, model string) (bool, error) {
	if err := validateHash(hash); err != nil {
		return false, err
	}
	if err := validateModel(model); err != nil {
		return false, err
	}
	var has bool
	err := s.pool.QueryRow(ctx,
		`select exists (select 1 from functions
		 where intent_hash = $1 and embedding is not null and embedding_model = $2)`, hash, model).Scan(&has)
	if err != nil {
		return false, fmt.Errorf("select embedding: %w", err)
	}
	return has, nil
}
