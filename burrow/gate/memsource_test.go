package gate

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/TeamGopher/burrow/contract"
)

// memSource is an in-memory Source for engine tests. Functions are added with add; nearest lists what Nearest
// nominates, in order. Every call is counted.
type memSource struct {
	mu         sync.Mutex
	cands      map[string]Candidate // by hash
	served     map[string]*Served   // by hash; absent means not served
	awaiting   map[string]bool
	nearest    []string // hashes
	nearestErr error
	exactErr   error
	ignoreK    bool // Nearest returns every nominated key, more than k

	exactCalls, nearestCalls, servedCalls, awaitCalls int
	nearestK                                          int
}

func newMemSource() *memSource {
	return &memSource{cands: map[string]Candidate{}, served: map[string]*Served{}, awaiting: map[string]bool{}}
}

// add stores c with a served Go rendering of body (version 1) and returns its key.
func (m *memSource) add(t *testing.T, c contract.Contract, body string) contract.IntentKey {
	t.Helper()
	k := m.addUnserved(t, c)
	sum := sha256.Sum256([]byte(body))
	m.served[k.Hash] = &Served{Version: 1, Body: body, ContentHash: hex.EncodeToString(sum[:]),
		BehaviorHash: hex.EncodeToString(sum[:]), VerifiedAt: time.Unix(1700000000, 0).UTC()}
	return k
}

// addUnserved stores c with no served rendering and returns its key.
func (m *memSource) addUnserved(t *testing.T, c contract.Contract) contract.IntentKey {
	t.Helper()
	k, err := c.Key()
	if err != nil {
		t.Fatal(err)
	}
	m.cands[k.Hash] = Candidate{Key: k, Contract: c}
	return k
}

// nominate appends keys to what Nearest returns.
func (m *memSource) nominate(ks ...contract.IntentKey) {
	for _, k := range ks {
		m.nearest = append(m.nearest, k.Hash)
	}
}

func (m *memSource) calls() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.exactCalls + m.nearestCalls + m.servedCalls + m.awaitCalls
}

func (m *memSource) Exact(_ context.Context, hash string) (*Candidate, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.exactCalls++
	if m.exactErr != nil {
		return nil, m.exactErr
	}
	c, ok := m.cands[hash]
	if !ok {
		return nil, nil
	}
	// The engine sets FoundBy and Rank; a Source that fills them wrongly must not matter.
	c.FoundBy, c.Rank = "embedding", 9
	return &c, nil
}

func (m *memSource) Nearest(_ context.Context, _ contract.Contract, k int) ([]Candidate, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.nearestCalls++
	m.nearestK = k
	if m.nearestErr != nil {
		return nil, m.nearestErr
	}
	var out []Candidate
	for _, h := range m.nearest {
		if len(out) == k && !m.ignoreK {
			break
		}
		c := m.cands[h]
		c.FoundBy, c.Rank = "exact", 0
		out = append(out, c)
	}
	return out, nil
}

func (m *memSource) Served(_ context.Context, hash string) (*Served, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.servedCalls++
	s, ok := m.served[hash]
	if !ok {
		return nil, nil
	}
	cp := *s
	return &cp, nil
}

func (m *memSource) AwaitingConfirmation(_ context.Context, hash string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.awaitCalls++
	return m.awaiting[hash], nil
}

var errBoom = errors.New("boom")
