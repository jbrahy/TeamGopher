package catalog

import (
	"context"
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/TeamGopher/burrow/contract"
)

// EmbeddingDim is the length of every stored embedding vector.
const EmbeddingDim = 768

// Embedder turns text into an embedding vector of length EmbeddingDim.
type Embedder interface {
	Embed(ctx context.Context, text string) ([]float32, error)
}

// Match is one nearest-neighbour result: a function key and its cosine
// distance from the query (0 identical direction, 1 orthogonal, 2 opposite).
type Match struct {
	Key      contract.IntentKey
	Distance float64
}

// vectorText validates v and renders it in pgvector's text form.
func vectorText(v []float32) (string, error) {
	if len(v) != EmbeddingDim {
		return "", fmt.Errorf("embedding length %d, want %d", len(v), EmbeddingDim)
	}
	var b strings.Builder
	b.WriteByte('[')
	for i, x := range v {
		f := float64(x)
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return "", fmt.Errorf("embedding value %d is not finite", i)
		}
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(strconv.FormatFloat(f, 'g', -1, 32))
	}
	b.WriteByte(']')
	return b.String(), nil
}

// SetEmbedding stores v as the embedding for the function with the given
// hash, replacing any previous one. It returns an error wrapping ErrNotFound
// when no such function exists.
func (s *Store) SetEmbedding(ctx context.Context, hash string, v []float32) error {
	text, err := vectorText(v)
	if err != nil {
		return err
	}
	tag, err := s.pool.Exec(ctx,
		`update functions set embedding = $1::vector where intent_hash = $2`, text, hash)
	if err != nil {
		return fmt.Errorf("update embedding: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("set embedding %s: %w", hash, ErrNotFound)
	}
	return nil
}

// Nearest returns at most n functions closest to v by cosine distance,
// nearest first, ties broken by hash ascending. Functions without an
// embedding are skipped. n must be positive.
func (s *Store) Nearest(ctx context.Context, v []float32, n int) ([]Match, error) {
	if n <= 0 {
		return nil, fmt.Errorf("nearest: n must be positive, got %d", n)
	}
	text, err := vectorText(v)
	if err != nil {
		return nil, err
	}
	rows, err := s.pool.Query(ctx,
		`select intent_path, intent_hash, (embedding <=> $1::vector)::float8 as dist
		 from functions
		 where embedding is not null
		 order by embedding <=> $1::vector, intent_hash
		 limit $2`, text, n)
	if err != nil {
		return nil, fmt.Errorf("select nearest: %w", err)
	}
	defer rows.Close()
	var out []Match
	for rows.Next() {
		var m Match
		if err := rows.Scan(&m.Key.Path, &m.Key.Hash, &m.Distance); err != nil {
			return nil, fmt.Errorf("scan match: %w", err)
		}
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate matches: %w", err)
	}
	return out, nil
}
