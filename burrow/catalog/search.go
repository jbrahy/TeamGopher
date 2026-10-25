package catalog

import (
	"context"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"

	"github.com/TeamGopher/burrow/contract"
)

// EmbeddingDim is the length of every stored embedding vector.
const EmbeddingDim = 768

// maxModelBytes is the longest accepted embedding model name.
const maxModelBytes = 64

var modelRE = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]*$`)

// Role says what an embedded text is for, since some models embed documents
// and queries differently. The zero Role is invalid.
type Role int

// Embedding roles.
const (
	// RoleDocument embeds a text that will be stored and searched.
	RoleDocument Role = iota + 1
	// RoleQuery embeds a text that is used to search.
	RoleQuery
)

// Embedder turns text into an embedding vector of length EmbeddingDim.
// Vectors are only comparable when they come from the same Model.
type Embedder interface {
	// Model names the embedding model, matching ^[a-z0-9][a-z0-9._-]*$ and at most 64 bytes.
	Model() string
	// Embed returns the vector for text in the given role.
	Embed(ctx context.Context, text string, role Role) ([]float32, error)
}

// ValidModel reports whether model is an acceptable embedding model name.
func ValidModel(model string) bool {
	return validateModel(model) == nil
}

func validateModel(model string) error {
	if len(model) > maxModelBytes || !modelRE.MatchString(model) {
		return fmt.Errorf("embedding model %q must match %s and be at most %d bytes", model, modelRE, maxModelBytes)
	}
	return nil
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
// hash, replacing any previous one, and records the model that produced it.
// It returns an error wrapping ErrNotFound when no such function exists.
func (s *Store) SetEmbedding(ctx context.Context, hash string, v []float32, model string) error {
	if err := validateHash(hash); err != nil {
		return err
	}
	if err := validateModel(model); err != nil {
		return err
	}
	text, err := vectorText(v)
	if err != nil {
		return err
	}
	tag, err := s.pool.Exec(ctx,
		`update functions set embedding = $1::vector, embedding_model = $2 where intent_hash = $3`,
		text, model, hash)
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
// embedding, embedded by a model other than model, or without a verified
// rendering in any language, or whose suite is an unconfirmed model suite, are
// skipped. n must be positive.
func (s *Store) Nearest(ctx context.Context, v []float32, n int, model string) ([]Match, error) {
	return s.nearest(ctx, v, n, model, "", "")
}

// NearestLang is Nearest restricted to functions with a verified rendering in lang (under a trusted suite), so
// functions served only in another language neither appear nor take one of the n places, and ranked so that
// functions with the requester's verb and object (compared canonically, as in the intent path) come before every
// other function whatever their distance; each group is ordered by distance, then hash. So unrelated functions
// cannot crowd the requester's own twins out of the n places (ruling R-crowd).
func (s *Store) NearestLang(ctx context.Context, v []float32, n int,
	model, lang, verb, object string) ([]Match, error) {
	if err := validateLang(lang); err != nil {
		return nil, err
	}
	if verb == "" || object == "" {
		return nil, fmt.Errorf("nearest: verb and object must not be empty")
	}
	return s.nearest(ctx, v, n, model, lang, contract.IntentPath(verb, object))
}

// nearest is Nearest over renderings in lang, or in any language when lang is empty, with functions whose intent path
// is path first (none when path is empty).
func (s *Store) nearest(ctx context.Context, v []float32, n int, model, lang, path string) ([]Match, error) {
	if n <= 0 {
		return nil, fmt.Errorf("nearest: n must be positive, got %d", n)
	}
	if err := validateModel(model); err != nil {
		return nil, err
	}
	text, err := vectorText(v)
	if err != nil {
		return nil, err
	}
	// Two capped branches, one per rank, so each keeps its own index (intent_path, embedding) and n caps the union.
	where := `embedding_model = $3 and embedding is not null
		   and exists (select 1 from renderings r where r.intent_hash = functions.intent_hash and r.status = 'verified'
		        and ($4 = '' or r.lang = $4) and ` + fmt.Sprintf(servedSQL, "r") + `)`
	rows, err := s.pool.Query(ctx,
		`select intent_path, intent_hash, dist from (
		   (select 0 as rank, intent_path, intent_hash, (embedding <=> $1::vector)::float8 as dist
		    from functions where intent_path = $5 and `+where+`
		    order by embedding <=> $1::vector, intent_hash limit $2)
		   union all
		   (select 1, intent_path, intent_hash, (embedding <=> $1::vector)::float8
		    from functions where intent_path <> $5 and `+where+`
		    order by embedding <=> $1::vector, intent_hash limit $2)
		 ) ranked
		 order by rank, dist, intent_hash
		 limit $2`, text, n, model, lang, path)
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
