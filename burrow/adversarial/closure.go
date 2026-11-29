package adversarial

import (
	"fmt"
	"sort"

	"github.com/TeamGopher/burrow/gate"
)

// NamedTwin is a twin with the catalog name "<pair>/a" or "<pair>/b".
type NamedTwin struct {
	Name string
	Twin Twin
}

// resolver turns helper references into twins and computes the bundle version of each, once.
type resolver struct {
	all      map[string]Twin
	versions map[string]string
}

func newResolver(pairs []Pair) *resolver {
	return &resolver{all: index(pairs), versions: map[string]string{}}
}

func (r *resolver) twin(ref HelperRef) (Twin, error) {
	t, ok := r.all[twinName(ref.Pair, ref.Twin)]
	if !ok {
		return Twin{}, fmt.Errorf("helper %s/%s is not a twin of this catalog", ref.Pair, ref.Twin)
	}
	return t, nil
}

// version is the bundle version of tw: its content hash and the (hash, version) of each direct helper.
func (r *resolver) version(tw Twin) (string, error) {
	deps := make([]gate.BundleDep, 0, len(tw.Helpers))
	for _, ref := range tw.Helpers {
		h, err := r.twin(ref)
		if err != nil {
			return "", err
		}
		key, err := h.Contract.Key()
		if err != nil {
			return "", err
		}
		v, ok := r.versions[twinName(ref.Pair, ref.Twin)]
		if !ok {
			if v, err = r.version(h); err != nil {
				return "", err
			}
			r.versions[twinName(ref.Pair, ref.Twin)] = v
		}
		deps = append(deps, gate.BundleDep{Hash: key.Hash, Version: v})
	}
	return gate.BundleVersionOf(contentHash(tw.Body), deps)
}

// Version is the bundle version of tw's body together with the helpers it imports; for a twin with no helpers it is
// gate.BundleVersion of the body's content hash.
func Version(pairs []Pair, tw Twin) (string, error) { return newResolver(pairs).version(tw) }

// Closure returns the closure of tw's helpers as the gate's source serves them (gate.Served.Helpers): every function
// once, in key order, with its pin, the hashes it requires and Direct set for the ones tw imports itself. The result
// is empty for a twin with no helpers.
func Closure(pairs []Pair, tw Twin) ([]gate.Helper, error) {
	r := newResolver(pairs)
	byHash := map[string]gate.Helper{}
	var walk func(from Twin, direct bool) error
	walk = func(from Twin, direct bool) error {
		for _, ref := range from.Helpers {
			h, err := r.twin(ref)
			if err != nil {
				return err
			}
			key, err := h.Contract.Key()
			if err != nil {
				return err
			}
			pin, err := r.version(h)
			if err != nil {
				return err
			}
			g, seen := byHash[key.Hash]
			if !seen {
				ch := contentHash(h.Body)
				g = gate.Helper{Key: key, Contract: h.Contract, Version: 1, Body: string(h.Body), ContentHash: ch,
					BehaviorHash: ch, Pin: pin}
				for _, sub := range h.Helpers {
					st, err := r.twin(sub)
					if err != nil {
						return err
					}
					sk, err := st.Contract.Key()
					if err != nil {
						return err
					}
					g.Requires = append(g.Requires, sk.Hash)
				}
				sort.Strings(g.Requires)
			}
			g.Direct = g.Direct || direct
			byHash[key.Hash] = g
			if !seen {
				if err := walk(h, false); err != nil {
					return err
				}
			}
		}
		return nil
	}
	if err := walk(tw, true); err != nil {
		return nil, err
	}
	out := make([]gate.Helper, 0, len(byHash))
	for _, g := range byHash {
		out = append(out, g)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key.Hash < out[j].Key.Hash })
	return out, nil
}

// StoreOrder lists every twin of the catalog, pairs in name order and "a" before "b", but each twin after the twins
// it imports, so that a store can declare the helpers it finds already stored.
func StoreOrder(pairs []Pair) ([]NamedTwin, error) {
	all := index(pairs)
	var out []NamedTwin
	done := map[string]bool{}
	var visit func(name string) error
	visit = func(name string) error {
		if done[name] {
			return nil
		}
		done[name] = true
		for _, ref := range all[name].Helpers {
			dep := twinName(ref.Pair, ref.Twin)
			if _, ok := all[dep]; !ok {
				return fmt.Errorf("%s: helper %s is not a twin of this catalog", name, dep)
			}
			if err := visit(dep); err != nil {
				return err
			}
		}
		out = append(out, NamedTwin{Name: name, Twin: all[name]})
		return nil
	}
	for _, p := range pairs {
		for _, w := range []string{"a", "b"} {
			if err := visit(twinName(p.Name, w)); err != nil {
				return nil, err
			}
		}
	}
	return out, nil
}
