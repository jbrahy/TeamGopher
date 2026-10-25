package gate

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"

	"github.com/TeamGopher/burrow/catalog"
	"github.com/TeamGopher/burrow/contract"
)

func sha(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// node is one function of a test graph; its hash, body and content hash derive from id.
type node struct {
	id  string
	req []string
}

type graph struct {
	rootHash, rootBody, rootCH string
	direct                     []string
	helpers                    []Helper
}

// build makes a closure over nodes with correct pins (a placeholder pin where the graph is cyclic). Direct lists
// the ids the root pins.
func build(t *testing.T, direct []string, nodes ...node) graph {
	t.Helper()
	g := graph{rootHash: sha("root"), rootBody: "package main\n// root\n"}
	g.rootCH = sha(g.rootBody)
	byID := map[string]node{}
	for _, n := range nodes {
		byID[n.id] = n
	}
	pins := map[string]string{}
	visiting := map[string]bool{}
	var pin func(id string) string
	pin = func(id string) string {
		if p, ok := pins[id]; ok {
			return p
		}
		if visiting[id] {
			return "bv1-" + strings.Repeat("0", 64)
		}
		visiting[id] = true
		n := byID[id]
		var vs []BundleDep
		for _, r := range n.req {
			vs = append(vs, BundleDep{Hash: sha(r), Version: pin(r)})
		}
		v, err := BundleVersionOf(sha("package main\n// "+id+"\n"), vs)
		if err != nil {
			t.Fatal(err)
		}
		visiting[id] = false
		pins[id] = v
		return v
	}
	isDirect := map[string]bool{}
	for _, d := range direct {
		isDirect[d] = true
		g.direct = append(g.direct, sha(d))
	}
	for _, n := range nodes {
		body := "package main\n// " + n.id + "\n"
		h := Helper{Key: contract.IntentKey{Path: "t/" + n.id, Hash: sha(n.id)}, Body: body, ContentHash: sha(body),
			Pin: pin(n.id), Direct: isDirect[n.id]}
		for _, r := range n.req {
			h.Requires = append(h.Requires, sha(r))
		}
		g.helpers = append(g.helpers, h)
	}
	return g
}

func (g graph) check() (string, error) {
	return CheckClosure(g.rootHash, g.rootBody, g.rootCH, g.direct, g.helpers)
}

func wantErr(t *testing.T, name string, err error, frags ...string) {
	t.Helper()
	if err == nil {
		t.Errorf("%s: accepted", name)
		return
	}
	for _, f := range frags {
		if !strings.Contains(err.Error(), f) {
			t.Errorf("%s: error %q lacks %q", name, err, f)
		}
	}
}

func TestCheckClosureDiamond(t *testing.T) {
	g := build(t, []string{"B", "C"}, node{"B", []string{"D"}}, node{"C", []string{"D"}}, node{"D", nil})
	got, err := g.check()
	if err != nil {
		t.Fatal(err)
	}
	var vs []BundleDep
	for _, h := range g.helpers {
		if h.Direct {
			vs = append(vs, BundleDep{Hash: h.Key.Hash, Version: h.Pin})
		}
	}
	if want, _ := BundleVersionOf(g.rootCH, vs); got != want {
		t.Fatalf("version %s, want %s", got, want)
	}
	none := graph{rootHash: g.rootHash, rootBody: g.rootBody, rootCH: g.rootCH}
	v, err := none.check()
	if want, _ := BundleVersion(g.rootCH); err != nil || v != want {
		t.Fatalf("no helpers: %s, %v; want the 4g version %s", v, err, want)
	}
}

func TestCheckClosureCycle(t *testing.T) {
	g := build(t, []string{"A"}, node{"A", []string{"B"}}, node{"B", []string{"A"}})
	_, err := g.check()
	wantErr(t, "cycle", err, "helper cycle")
	self := build(t, []string{"A"}, node{"A", []string{"A"}})
	_, err = self.check()
	wantErr(t, "self cycle", err, "helper cycle")
}

func TestCheckClosureRootInClosure(t *testing.T) {
	g := build(t, []string{"A"}, node{"A", nil})
	g.helpers[0].Requires = []string{g.rootHash}
	_, err := g.check()
	wantErr(t, "helper requires root", err, "helper cycle: the root function is reachable from its helpers")
	g = build(t, []string{"A"}, node{"A", nil})
	g.helpers[0].Key.Hash = g.rootHash
	_, err = g.check()
	wantErr(t, "root among helpers", err, "root function is reachable from its helpers")
	g = build(t, []string{"A"}, node{"A", nil})
	g.direct = []string{g.rootHash}
	_, err = g.check()
	wantErr(t, "own helper", err, "a function cannot be its own helper")
}

func TestCheckClosurePinMismatch(t *testing.T) {
	g := build(t, []string{"A"}, node{"A", []string{"B"}}, node{"B", nil})
	g.helpers[1].Pin = "bv1-" + strings.Repeat("9", 64)
	_, err := g.check()
	wantErr(t, "stale pin", err, "pin", sha("B")[:12])
	g = build(t, []string{"A"}, node{"A", nil})
	g.helpers[0].Pin = "garbage"
	_, err = g.check()
	wantErr(t, "malformed pin", err, "pin")
}

func TestCheckClosureContentHashMismatch(t *testing.T) {
	g := build(t, []string{"A"}, node{"A", nil})
	g.helpers[0].Body += "// tampered\n"
	_, err := g.check()
	wantErr(t, "helper body", err, "content hash", sha("A")[:12])
	g = build(t, []string{"A"}, node{"A", nil})
	g.rootBody += "// tampered\n"
	_, err = g.check()
	wantErr(t, "root body", err, "content hash", g.rootHash[:12])
}

func TestCheckClosureCaps(t *testing.T) {
	var ids []string
	var nodes []node
	for i := 0; i < 9; i++ {
		id := "D" + string(rune('a'+i))
		ids = append(ids, id)
		nodes = append(nodes, node{id, nil})
	}
	_, err := build(t, ids, nodes...).check()
	wantErr(t, "9 direct", err, "more than 8")
	if _, err := build(t, ids[:8], nodes[:8]...).check(); err != nil {
		t.Errorf("8 direct refused: %v", err)
	}

	// 17 functions: one direct helper requiring 16 leaves
	var leaves []string
	nodes = []node{{"top", nil}}
	for i := 0; i < 16; i++ {
		id := "L" + string(rune('a'+i))
		leaves = append(leaves, id)
		nodes = append(nodes, node{id, nil})
	}
	nodes[0].req = leaves
	_, err = build(t, []string{"top"}, nodes...).check()
	wantErr(t, "17 functions", err, "more than 16")
	nodes[0].req = leaves[:15]
	if _, err := build(t, []string{"top"}, nodes[:16]...).check(); err != nil {
		t.Errorf("16 functions refused: %v", err)
	}

	chain := func(n int) []node {
		var ns []node
		for i := 0; i < n; i++ {
			nd := node{id: "C" + string(rune('a'+i))}
			if i+1 < n {
				nd.req = []string{"C" + string(rune('a'+i+1))}
			}
			ns = append(ns, nd)
		}
		return ns
	}
	if _, err := build(t, []string{"Ca"}, chain(4)...).check(); err != nil {
		t.Errorf("depth 4 refused: %v", err)
	}
	_, err = build(t, []string{"Ca"}, chain(5)...).check()
	wantErr(t, "depth 5", err, "too deep")

	g := build(t, []string{"A"}, node{"A", nil})
	g.rootBody = "package main\n" + strings.Repeat("x", MaxBundleBytes)
	g.rootCH = sha(g.rootBody)
	_, err = g.check()
	wantErr(t, "2 MiB plus", err, "2 MiB")
	g.rootBody = "package main\n" + strings.Repeat("x", MaxBundleBytes-len("package main\n")-len("package main\n// A\n"))
	g.rootCH = sha(g.rootBody)
	if _, err := g.check(); err != nil {
		t.Errorf("exactly 2 MiB refused: %v", err)
	}
}

func TestCheckClosureDanglingRequires(t *testing.T) {
	g := build(t, []string{"A"}, node{"A", []string{"B"}}, node{"B", nil})
	g.helpers = g.helpers[:1]
	_, err := g.check()
	wantErr(t, "dangling requires", err, "not part of the closure", sha("B")[:12])
	g = build(t, []string{"A"}, node{"A", nil})
	g.direct = []string{sha("Z")}
	_, err = g.check()
	wantErr(t, "dangling direct", err, "not part of the closure", sha("Z")[:12])
}

func TestCheckClosureStructure(t *testing.T) {
	g := build(t, []string{"A"}, node{"A", nil}, node{"A", nil})
	_, err := g.check()
	wantErr(t, "duplicate", err, "twice", sha("A")[:12])
	g = build(t, []string{"A"}, node{"A", nil}, node{"X", nil})
	_, err = g.check()
	wantErr(t, "unreachable", err, "not reachable", sha("X")[:12])
	g = build(t, []string{"A"}, node{"A", nil})
	g.helpers[0].Direct = false
	_, err = g.check()
	wantErr(t, "direct flag", err, "direct")
	g = build(t, []string{"A", "A"}, node{"A", nil})
	_, err = g.check()
	wantErr(t, "repeated direct", err, "repeated")
}

func TestCheckClosureIdenticalBodies(t *testing.T) {
	g := build(t, []string{"A", "B"}, node{"A", nil}, node{"B", nil})
	g.helpers[1].Body, g.helpers[1].ContentHash, g.helpers[1].Pin = g.helpers[0].Body, g.helpers[0].ContentHash, g.helpers[0].Pin
	if _, err := g.check(); err != nil {
		t.Fatalf("two functions with equal bodies refused: %v", err)
	}
}

func TestCheckClosureRepeatedRequirement(t *testing.T) {
	g := build(t, []string{"A"}, node{"A", []string{"B"}}, node{"B", nil})
	g.helpers[0].Requires = []string{sha("B"), sha("B")}
	_, err := g.check()
	wantErr(t, "repeated requirement", err, "requirement", "repeated", sha("A")[:12], sha("B")[:12])
}

func TestCheckClosureErrorOrderIndependent(t *testing.T) {
	g := build(t, []string{"A", "B"}, node{"A", nil}, node{"B", nil})
	g.helpers[0].Pin = "bv1-" + strings.Repeat("8", 64)
	g.helpers[1].Pin = "bv1-" + strings.Repeat("9", 64)
	_, e1 := g.check()
	g.helpers[0], g.helpers[1] = g.helpers[1], g.helpers[0]
	g.direct[0], g.direct[1] = g.direct[1], g.direct[0]
	_, e2 := g.check()
	if e1 == nil || e2 == nil || e1.Error() != e2.Error() {
		t.Fatalf("errors depend on input order: %v / %v", e1, e2)
	}
}

// TestCatalogDepthMatchesGate: catalog cannot import gate, so it repeats the depth cap.
func TestCatalogDepthMatchesGate(t *testing.T) {
	if catalog.MaxClosureDepth != MaxDepth {
		t.Fatalf("catalog.MaxClosureDepth = %d, gate.MaxDepth = %d", catalog.MaxClosureDepth, MaxDepth)
	}
}
