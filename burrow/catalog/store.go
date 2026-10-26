package catalog

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/TeamGopher/burrow/contract"
)

// ErrNotFound is returned when no function exists for the requested hash.
var ErrNotFound = errors.New("function not found")

// Store reads and writes function contracts in the catalog.
type Store struct {
	pool *pgxpool.Pool
}

// NewStore returns a Store backed by pool.
func NewStore(pool *pgxpool.Pool) *Store {
	return &Store{pool: pool}
}

// Pool returns the pool the store reads and writes through, for callers that run their own read-only queries.
func (s *Store) Pool() *pgxpool.Pool { return s.pool }

// Put stores c under its intent key. Contracts are immutable: if the key
// already exists the stored row is left untouched and created is false.
func (s *Store) Put(ctx context.Context, c contract.Contract) (contract.IntentKey, bool, error) {
	key, err := c.Key()
	if err != nil {
		return contract.IntentKey{}, false, fmt.Errorf("compute key: %w", err)
	}
	canonical, err := c.Canonical()
	if err != nil {
		return contract.IntentKey{}, false, fmt.Errorf("compute canonical form: %w", err)
	}
	body, err := json.Marshal(c)
	if err != nil {
		return contract.IntentKey{}, false, fmt.Errorf("encode contract: %w", err)
	}
	tag, err := s.pool.Exec(ctx,
		`insert into functions (intent_hash, intent_path, canonical, contract)
		 values ($1, $2, $3, $4)
		 on conflict (intent_hash) do nothing`,
		key.Hash, key.Path, canonical, body)
	if err != nil {
		return contract.IntentKey{}, false, fmt.Errorf("insert function: %w", err)
	}
	return key, tag.RowsAffected() == 1, nil
}

// Get returns the contract stored under hash, or an error wrapping ErrNotFound.
func (s *Store) Get(ctx context.Context, hash string) (contract.Contract, error) {
	var body []byte
	err := s.pool.QueryRow(ctx, `select contract from functions where intent_hash = $1`, hash).Scan(&body)
	if errors.Is(err, pgx.ErrNoRows) {
		return contract.Contract{}, fmt.Errorf("get %s: %w", hash, ErrNotFound)
	}
	if err != nil {
		return contract.Contract{}, fmt.Errorf("select function: %w", err)
	}
	var c contract.Contract
	if err := json.Unmarshal(body, &c); err != nil {
		return contract.Contract{}, fmt.Errorf("decode stored contract: %w", err)
	}
	return c, nil
}

// ByPath returns the keys of every function with the given intent path,
// ordered by hash ascending.
func (s *Store) ByPath(ctx context.Context, path string) ([]contract.IntentKey, error) {
	rows, err := s.pool.Query(ctx,
		`select intent_path, intent_hash from functions where intent_path = $1 order by intent_hash`, path)
	if err != nil {
		return nil, fmt.Errorf("select by path: %w", err)
	}
	defer rows.Close()
	var keys []contract.IntentKey
	for rows.Next() {
		var k contract.IntentKey
		if err := rows.Scan(&k.Path, &k.Hash); err != nil {
			return nil, fmt.Errorf("scan key: %w", err)
		}
		keys = append(keys, k)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate keys: %w", err)
	}
	return keys, nil
}
