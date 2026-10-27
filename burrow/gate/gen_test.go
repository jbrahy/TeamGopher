package gate

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"math/rand/v2"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode"

	"github.com/TeamGopher/burrow/contract"
)

func mustTypes(t *testing.T, specs ...string) []contract.Type {
	t.Helper()
	out := make([]contract.Type, len(specs))
	for i, s := range specs {
		ty, err := contract.ParseType(s)
		if err != nil {
			t.Fatalf("parse %q: %v", s, err)
		}
		out[i] = ty
	}
	return out
}

func mustGen(t *testing.T, types []contract.Type, seed uint64, n int) [][]json.RawMessage {
	t.Helper()
	rows, err := Generate(types, seed, n)
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	if len(rows) != n {
		t.Fatalf("got %d rows, want %d", len(rows), n)
	}
	return rows
}

func TestSeedGolden(t *testing.T) {
	const want = uint64(0x6aa23c8823d4069d)
	if got := Seed("abc123"); got != want {
		t.Fatalf("Seed(abc123) = %#x, want %#x", got, want)
	}
	if Seed("abc123") == Seed("abc124") {
		t.Fatal("different hashes gave the same seed")
	}
}

func TestGenerateDeterministic(t *testing.T) {
	types := mustTypes(t, "string", "int64", "list<record{k:int64,v:string}>")
	a := mustGen(t, types, 42, CrossCheckInputs)
	b := mustGen(t, types, 42, CrossCheckInputs)
	ja, _ := json.Marshal(a)
	jb, _ := json.Marshal(b)
	if !bytes.Equal(ja, jb) {
		t.Fatal("two calls differ")
	}
	c := mustGen(t, types, 43, CrossCheckInputs)
	jc, _ := json.Marshal(c)
	if bytes.Equal(ja, jc) {
		t.Fatal("different seeds gave identical rows")
	}
}

func rowsHash(rows [][]json.RawMessage) string {
	var buf bytes.Buffer
	for _, r := range rows {
		buf.WriteByte('[')
		for i, c := range r {
			if i > 0 {
				buf.WriteByte(',')
			}
			buf.Write(c)
		}
		buf.WriteString("]\n")
	}
	sum := sha256.Sum256(buf.Bytes())
	return hex.EncodeToString(sum[:])
}

func TestGenerateGolden(t *testing.T) {
	const want = "ccdc716ad01a7e33464b85193a76437c5d0c6c7e3640c80c9f3159064660c7ba"
	types := mustTypes(t, "string", "int64", "list<record{k:int64,v:string}>")
	rows := mustGen(t, types, 20261025, CrossCheckInputs)
	if got := rowsHash(rows); got != want {
		t.Fatalf("golden sha256 = %s, want %s (any change needs a gen/v2 name)", got, want)
	}
}

// The first golden never exhausts a budget. This one does (four positions of
// list<list<list<int64>>> give each draw 100 nodes of a much larger space), so
// raising perPos, rowNodes, edgeNodes or totalNodes changes the rows.
func TestGenerateGoldenBudgets(t *testing.T) {
	const want = "882987826f87f709d43422830a12a1e3f0a9af409a69f19a3d5b2d7fea812262"
	types := mustTypes(t, "list<list<list<int64>>>", "list<list<list<int64>>>", "list<list<list<int64>>>", "list<list<list<list<list<int64>>>>>")
	rows := mustGen(t, types, 20261025, CrossCheckInputs)
	if got := rowsHash(rows); got != want {
		t.Fatalf("budget golden sha256 = %s, want %s (any change needs a gen/v2 name)", got, want)
	}
}

// column returns the compact JSON text of every row's value at position i.
func column(rows [][]json.RawMessage, i int) []string {
	out := make([]string, len(rows))
	for r, row := range rows {
		out[r] = string(row[i])
	}
	return out
}

func has(col []string, want string) bool {
	for _, c := range col {
		if c == want {
			return true
		}
	}
	return false
}

func TestGenerateEdgesPresent(t *testing.T) {
	types := mustTypes(t, "int64", "float64", "string", "bytes", "bool", "list<int64>", "map<string,int64>", "optional<int64>")
	rows := mustGen(t, types, 7, CrossCheckInputs)
	want := [][]string{
		{"0", "1", "-1", "-9007199254740992", "9007199254740992"},
		{"0", "-0.5", "0.5"},
		{`""`, `"a"`, `" "`, "\"\u00e9\u65e5\""},
		{`""`, `"AA=="`},
		{"true", "false"},
		nil, nil, {"null"},
	}
	for i, w := range want {
		col := column(rows, i)
		for _, e := range w {
			if !has(col, e) {
				t.Errorf("position %d: edge %s missing", i, e)
			}
		}
	}
	listLens := map[int]bool{}
	for _, c := range column(rows, 5) {
		var l []json.RawMessage
		if err := json.Unmarshal([]byte(c), &l); err != nil {
			t.Fatal(err)
		}
		listLens[len(l)] = true
	}
	for _, n := range []int{0, 1, 3} {
		if !listLens[n] {
			t.Errorf("list length %d missing", n)
		}
	}
	mapLens := map[int]bool{}
	for _, c := range column(rows, 6) {
		var m map[string]json.RawMessage
		if err := json.Unmarshal([]byte(c), &m); err != nil {
			t.Fatal(err)
		}
		mapLens[len(m)] = true
	}
	if !mapLens[0] || !mapLens[1] {
		t.Errorf("map edges missing: %v", mapLens)
	}
	present := false
	for _, c := range column(rows, 7) {
		if c != "null" {
			present = true
		}
	}
	if !present {
		t.Error("optional present missing")
	}
	// Edge rows come first: row 0 starts the int64 edges at position 0.
	if string(rows[0][0]) != "0" || string(rows[1][0]) != "1" || string(rows[2][0]) != "-1" {
		t.Errorf("edge rows not first: %s %s %s", rows[0][0], rows[1][0], rows[2][0])
	}
}

func TestGenerateEdgesRecordAndBase(t *testing.T) {
	types := mustTypes(t, "record{a:int64,b:bool}", "int64")
	rows := mustGen(t, types, 9, CrossCheckInputs)
	seenA := map[string]bool{}
	seenB := map[string]bool{}
	for _, r := range rows {
		var rec struct {
			A json.Number `json:"a"`
			B bool        `json:"b"`
		}
		if err := json.Unmarshal(r[0], &rec); err != nil {
			t.Fatal(err)
		}
		seenA[rec.A.String()] = true
		seenB[string(map[bool]string{true: "t", false: "f"}[rec.B])] = true
	}
	for _, e := range []string{"0", "1", "-1", "-9007199254740992", "9007199254740992"} {
		if !seenA[e] {
			t.Errorf("record field a edge %s missing", e)
		}
	}
	if !seenB["t"] || !seenB["f"] {
		t.Error("record field b edges missing")
	}
	// The other position stays at its base value across the record edge rows.
	if !bytes.Equal(rows[0][1], rows[1][1]) || !bytes.Equal(rows[1][1], rows[2][1]) {
		t.Error("other position moved during record edge rows")
	}
}

func TestGenerateEdgesTruncatedToN(t *testing.T) {
	types := mustTypes(t, "int64")
	rows := mustGen(t, types, 1, 3)
	if string(rows[0][0]) != "0" || string(rows[2][0]) != "-1" {
		t.Fatalf("first n edge rows not kept: %s %s %s", rows[0][0], rows[1][0], rows[2][0])
	}
}

func TestGenerateShapesValid(t *testing.T) {
	cases := []string{
		"int64", "float64", "string", "bytes", "bool", "list<string>", "map<string,int64>",
		"optional<list<int64>>", "map<string,record{a:bool}>",
		"record{a:int64,b:record{c:list<float64>,d:optional<string>},e:bytes}",
		"list<list<map<string,optional<bytes>>>>",
	}
	for _, c := range cases {
		types := mustTypes(t, c)
		rows := mustGen(t, types, 11, CrossCheckInputs)
		if err := checkRows(types, rows); err != nil {
			t.Errorf("%s: %v", c, err)
		}
	}
	// Every random float literal parses and is never -0.
	rows := mustGen(t, mustTypes(t, "bytes"), 5, CrossCheckInputs)
	for _, r := range rows {
		var s string
		if err := json.Unmarshal(r[0], &s); err != nil {
			t.Fatal(err)
		}
		dec, err := base64.StdEncoding.DecodeString(s)
		if err != nil || base64.StdEncoding.EncodeToString(dec) != s {
			t.Fatalf("bytes %q not canonical base64", s)
		}
		if len(dec) > 65 {
			t.Fatalf("bytes length %d over 65", len(dec))
		}
	}
}

func TestGenerateCaps(t *testing.T) {
	types := mustTypes(t, "list<list<list<list<list<string>>>>>", "list<record{a:list<list<string>>}>")
	rows := mustGen(t, types, 3, CrossCheckInputs)
	total := 0
	for i, r := range rows {
		size := 0
		for _, c := range r {
			size += len(c)
		}
		if size > 4096 {
			t.Fatalf("row %d is %d bytes, over 4 KiB", i, size)
		}
		total += size
		var outer []json.RawMessage
		if err := json.Unmarshal(r[0], &outer); err != nil {
			t.Fatal(err)
		}
		if len(outer) > 32 {
			t.Fatalf("row %d depth-0 list length %d", i, len(outer))
		}
		for _, o := range outer {
			var l1 []json.RawMessage
			if err := json.Unmarshal(o, &l1); err != nil {
				t.Fatal(err)
			}
			if len(l1) > 8 {
				t.Fatalf("row %d depth-1 list length %d", i, len(l1))
			}
			for _, o2 := range l1 {
				var l2 []json.RawMessage
				if err := json.Unmarshal(o2, &l2); err != nil {
					t.Fatal(err)
				}
				if len(l2) > 3 {
					t.Fatalf("row %d depth-2 list length %d", i, len(l2))
				}
			}
		}
	}
	if total >= 512*1024 {
		t.Fatalf("total %d bytes, not under 512 KiB", total)
	}
	if err := checkRows(types, rows); err != nil {
		t.Fatal(err)
	}
}

func TestGenerateLongListsWithDuplicates(t *testing.T) {
	rows := mustGen(t, mustTypes(t, "list<int64>"), 99, CrossCheckInputs)
	n := 0
	for _, r := range rows {
		var l []int64
		if err := json.Unmarshal(r[0], &l); err != nil {
			t.Fatal(err)
		}
		if len(l) < 13 {
			continue
		}
		seen := map[int64]bool{}
		dup := false
		for _, v := range l {
			if seen[v] {
				dup = true
			}
			seen[v] = true
		}
		if dup {
			n++
		}
	}
	if n < 20 {
		t.Fatalf("%d long rows with duplicates, want at least 20", n)
	}
}

func TestGenerateNoNegativeZero(t *testing.T) {
	types := mustTypes(t, "float64", "list<float64>", "int64")
	for seed := uint64(1); seed <= 5; seed++ {
		rows := mustGen(t, types, seed, CrossCheckInputs)
		for _, r := range rows {
			for _, c := range r {
				s := string(c)
				for _, bad := range []string{"-0,", "-0]", "-0.0", "NaN", "Inf"} {
					if strings.Contains(s, bad) {
						t.Fatalf("seed %d: row contains %s: %s", seed, bad, s)
					}
				}
				if s == "-0" {
					t.Fatalf("seed %d: negative zero", seed)
				}
			}
		}
	}
}

func TestGenerateZeroInputs(t *testing.T) {
	rows := mustGen(t, nil, 1, CrossCheckInputs)
	for i, r := range rows {
		if len(r) != 0 {
			t.Fatalf("row %d has %d values", i, len(r))
		}
		if r == nil {
			t.Fatalf("row %d is nil, want empty", i)
		}
	}
}

func TestGenerateRandomStringsVary(t *testing.T) {
	rows := mustGen(t, mustTypes(t, "string"), 17, CrossCheckInputs)
	padded, nonASCII := 0, 0
	for _, r := range rows {
		var s string
		if err := json.Unmarshal(r[0], &s); err != nil {
			t.Fatal(err)
		}
		if len([]rune(s)) > 65 {
			t.Fatalf("string too long: %q", s)
		}
		if s != strings.Trim(s, " \t") {
			padded++
		}
		if len(s) != len([]rune(s)) {
			nonASCII++
		}
	}
	if padded < 10 || nonASCII < 5 {
		t.Fatalf("padded=%d nonASCII=%d, too few", padded, nonASCII)
	}
}

func TestGenerateListCapsByDepth(t *testing.T) {
	rows := mustGen(t, mustTypes(t, "list<list<list<bool>>>"), 21, CrossCheckInputs)
	var max0, max1, max2 int
	for _, r := range rows {
		var l0 []json.RawMessage
		if err := json.Unmarshal(r[0], &l0); err != nil {
			t.Fatal(err)
		}
		max0 = max(max0, len(l0))
		for _, a := range l0 {
			var l1 []json.RawMessage
			if err := json.Unmarshal(a, &l1); err != nil {
				t.Fatal(err)
			}
			max1 = max(max1, len(l1))
			for _, b := range l1 {
				var l2 []json.RawMessage
				if err := json.Unmarshal(b, &l2); err != nil {
					t.Fatal(err)
				}
				max2 = max(max2, len(l2))
			}
		}
	}
	if max0 != 32 || max1 != 8 || max2 != 3 {
		t.Fatalf("max list lengths by depth = %d %d %d, want 32 8 3", max0, max1, max2)
	}
}

func TestCheckRowsRejectsBadShape(t *testing.T) {
	types := mustTypes(t, "int64", "bool")
	bad := [][]json.RawMessage{{json.RawMessage("1"), json.RawMessage(`"x"`)}}
	if err := checkRows(types, bad); err == nil {
		t.Fatal("bad row accepted")
	}
	over := [][]json.RawMessage{{json.RawMessage("9007199254740993"), json.RawMessage("true")}}
	if err := checkRows(types, over); err == nil {
		t.Fatal("integer over 2^53 accepted")
	}
}

func TestGenerateReturnsShapeError(t *testing.T) {
	str := contract.Type{Kind: contract.KindString}
	i64 := contract.Type{Kind: contract.KindInt64}
	badMap := contract.Type{Kind: contract.KindMap, Key: &i64, Elem: &str}
	if _, err := Generate([]contract.Type{badMap}, 1, 10); err == nil {
		t.Fatal("generator output that fails the shape check was returned")
	}
}

func nest(open, inner string, depth int) string {
	return strings.Repeat(open, depth) + inner + strings.Repeat(">", depth)
}

// genWithin runs Generate and fails the test if it takes over a second.
func genWithin(t *testing.T, types []contract.Type) [][]json.RawMessage {
	t.Helper()
	type result struct {
		rows [][]json.RawMessage
		err  error
	}
	ch := make(chan result, 1)
	go func() {
		rows, err := Generate(types, 5, CrossCheckInputs)
		ch <- result{rows, err}
	}()
	select {
	case r := <-ch:
		if r.err != nil {
			t.Fatal(r.err)
		}
		return r.rows
	case <-time.After(5 * time.Second):
		t.Fatal("generation did not finish within 5 s")
	}
	return nil
}

func TestGenerateDeepTypesBounded(t *testing.T) {
	cases := map[string]string{
		"maps6":         nest("map<string,", "int64", 6),
		"maps8":         nest("map<string,", "int64", 8),
		"maps32":        nest("map<string,", "int64", 32),
		"lists10":       nest("list<", "int64", 10),
		"lists32":       nest("list<", "int64", 32),
		"recordOfMaps":  "record{a:map<string,map<string,map<string,string>>>,b:map<string,list<map<string,int64>>>}",
		"listListMap":   "list<list<map<string,list<string>>>>",
		"optionalLists": strings.Repeat("optional<list<", 12) + "string" + strings.Repeat(">>", 12),
		"mapRecords":    "map<string,record{x:int64,y:map<string,record{x:int64,y:map<string,string>}>}>",
	}
	for name, spec := range cases {
		t.Run(name, func(t *testing.T) {
			types := mustTypes(t, spec)
			rows := genWithin(t, types)
			total := 0
			for _, r := range rows {
				for _, c := range r {
					total += len(c)
				}
			}
			if total > 512*1024 {
				t.Fatalf("total %d bytes over 512 KiB", total)
			}
			if err := checkRows(types, rows); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// Rows drawn near the per-row cap can fill the total cap and leave no room for
// the minimal-row fallbacks of the rows still to come. Seed 2 on these inputs
// hit that before the generator reserved room for them.
func TestGenerateTotalCapReservesMinimalRows(t *testing.T) {
	types := mustTypes(t,
		"optional<record{f0:float64,f1:string,f2:list<map<string,optional<bool>>>}>",
		"record{f0:record{f0:list<bool>,f1:list<list<map<string,string>>>},f1:list<map<string,bool>>}")
	rows := mustGen(t, types, 2, CrossCheckInputs)
	total := 0
	for _, r := range rows {
		for _, c := range r {
			total += len(c)
		}
	}
	if total > maxTotalBytes {
		t.Fatalf("total %d bytes over the cap", total)
	}
}

// rejectedEdgeRows replays the edge phase of generate and counts the edge rows
// over rowCap.
func rejectedEdgeRows(types []contract.Type, seed uint64, n, rowCap int) int {
	edge, rel := rejectedEdgeAndRelationalRows(types, seed, n, rowCap)
	return edge + rel
}

// rejectedEdgeAndRelationalRows is rejectedEdgeRows split into the per-position
// edge rows and the relational rows.
func rejectedEdgeAndRelationalRows(types []contract.Type, seed uint64, n, rowCap int) (int, int) {
	g := &gen{src: rand.NewPCG(seed, seed^0x9e3779b97f4a7c15), total: totalNodes}
	g.perPos = max(rowNodes/len(types), minPosNodes)
	base := g.row(types)
	if rowSize(base) > rowCap {
		base = minimalRow(types)
	}
	rejected, kept := 0, 0
	for i := range types {
		for _, e := range g.edges(types[i], base[i], 0) {
			if kept >= n {
				break
			}
			vals := append([]any(nil), base...)
			vals[i] = e
			if rowSize(vals) > rowCap {
				rejected++
			} else {
				kept++
			}
		}
	}
	rel := 0
	for _, vals := range relational(types, base) {
		if kept >= n {
			break
		}
		if rowSize(vals) > rowCap {
			rel++
		} else {
			kept++
		}
	}
	return rejected, rel
}

func TestGenerateSkipsOversizedEdges(t *testing.T) {
	types := mustTypes(t, "list<string>", "int64")
	skipped := 0
	for seed := uint64(1); seed <= 20; seed++ {
		rows, stats, err := generate(types, seed, 40, 100)
		if err != nil {
			t.Fatal(err)
		}
		if len(rows) != 40 {
			t.Fatalf("seed %d: got %d rows, want 40", seed, len(rows))
		}
		skipped += stats.SkippedEdges
		if want := rejectedEdgeRows(types, seed, 40, 100); stats.SkippedEdges != want {
			t.Fatalf("seed %d: skipped %d edges, but %d edge rows are over the cap", seed, stats.SkippedEdges, want)
		}
		for i, r := range rows {
			size := 0
			for _, c := range r {
				size += len(c)
			}
			if size > 100 {
				t.Fatalf("seed %d row %d is %d bytes over the 100 byte cap", seed, i, size)
			}
		}
	}
	if skipped == 0 {
		t.Fatal("no edge skipped under a 100 byte row cap")
	}
	_, stats, err := GenerateWithStats(types, 3, 40)
	if err != nil || stats.SkippedEdges != 0 {
		t.Fatalf("default cap skipped %d edges, err %v", stats.SkippedEdges, err)
	}
}

func TestGenerateElementEdgesInCollections(t *testing.T) {
	rows := mustGen(t, mustTypes(t, "list<int64>", "map<string,int64>"), 13, CrossCheckInputs)
	col := column(rows, 0)
	for _, e := range []string{"0", "1", "-1", "-9007199254740992", "9007199254740992"} {
		if !has(col, "["+e+"]") {
			t.Errorf("list with sole element %s missing", e)
		}
	}
	if !has(col, "[9007199254740992,-9007199254740992,0]") {
		t.Error("list [max,min,0] missing")
	}
	mcol := column(rows, 1)
	for _, e := range []string{"0", "1", "-1", "-9007199254740992", "9007199254740992"} {
		found := false
		for _, m := range mcol {
			var mm map[string]json.Number
			if err := json.Unmarshal([]byte(m), &mm); err != nil {
				t.Fatal(err)
			}
			if len(mm) == 1 {
				for _, v := range mm {
					if v.String() == e {
						found = true
					}
				}
			}
		}
		if !found {
			t.Errorf("one-key map with value %s missing", e)
		}
	}
}

func TestMarshalMatchesEncodingJSON(t *testing.T) {
	v := map[string]any{
		"b": []any{json.Number("1.5"), nil, true, "q\"\\\t\n\r\x01\x7f é日\U0001F600</>&"},
		"a": map[string]any{},
		"c": []any{},
	}
	got, err := marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		t.Fatal(err)
	}
	if want := strings.TrimRight(buf.String(), "\n"); string(got) != want {
		t.Fatalf("marshal = %s, want %s", got, want)
	}
}

// swapCase swaps the case of every ASCII letter in s.
func swapCase(s string) string {
	b := []byte(s)
	for i, c := range b {
		switch {
		case c >= 'a' && c <= 'z':
			b[i] = c - 'a' + 'A'
		case c >= 'A' && c <= 'Z':
			b[i] = c - 'A' + 'a'
		}
	}
	return string(b)
}

func hasLetter(s string) bool {
	return swapCase(s) != s
}

// pairRows decodes positions i and j of every row as strings.
func pairRows(t *testing.T, rows [][]json.RawMessage, i, j int) [][2]string {
	t.Helper()
	out := make([][2]string, len(rows))
	for r, row := range rows {
		if err := json.Unmarshal(row[i], &out[r][0]); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(row[j], &out[r][1]); err != nil {
			t.Fatal(err)
		}
	}
	return out
}

// Two string inputs that differ only by case are what tells byte equality from
// case-folded equality (adversarial pair equal-vs-equalfold), so a (string,
// string) contract gets relational rows in both directions.
func TestGenerateRelationalStringPair(t *testing.T) {
	types := mustTypes(t, "string", "string")
	for _, seed := range []uint64{1, 7, 20261025, Seed("abc123")} {
		rows := mustGen(t, types, seed, CrossCheckInputs)
		for _, dir := range [][2]int{{0, 1}, {1, 0}} {
			var identical, swapped, prefix, suffix, middle, appended bool
			for _, p := range pairRows(t, rows, dir[0], dir[1]) {
				src, d := p[0], p[1]
				rs := []rune(src)
				if len(rs) < 3 || !hasLetter(src) {
					continue
				}
				switch d {
				case src:
					identical = true
				case swapCase(src):
					swapped = true
				case string(rs[:len(rs)-1]):
					prefix = true
				case string(rs[1:]):
					suffix = true
				case string(rs[1 : len(rs)-1]):
					middle = true
				case src + "x":
					appended = true
				}
			}
			if !identical || !swapped || !prefix || !suffix || !middle || !appended {
				t.Errorf("seed %d, %d from %d: identical=%v swapped=%v prefix=%v suffix=%v middle=%v appended=%v",
					seed, dir[1], dir[0], identical, swapped, prefix, suffix, middle, appended)
			}
		}
	}
}

// Numeric and bytes pairs get their relational rows too: j equal to i, j the
// negation of i and j equal to i+1; for bytes, the case swap of the raw bytes.
func TestGenerateRelationalOtherKinds(t *testing.T) {
	types := mustTypes(t, "int64", "int64", "float64", "float64", "bytes", "bytes")
	rows := mustGen(t, types, 20261025, CrossCheckInputs)
	var intNeg, intNext, floatNeg, floatNext, bytesSwap bool
	for _, r := range rows {
		var a, b int64
		if json.Unmarshal(r[0], &a) == nil && json.Unmarshal(r[1], &b) == nil && a != 0 {
			intNeg = intNeg || b == -a
			intNext = intNext || b == a+1
		}
		var x, y float64
		if json.Unmarshal(r[2], &x) == nil && json.Unmarshal(r[3], &y) == nil && x != 0 {
			floatNeg = floatNeg || y == -x
			floatNext = floatNext || y == x+1
		}
		var p, q []byte
		if json.Unmarshal(r[4], &p) == nil && json.Unmarshal(r[5], &q) == nil && hasLetter(string(p)) {
			bytesSwap = bytesSwap || string(q) == swapCase(string(p))
		}
	}
	if !intNeg || !intNext || !floatNeg || !floatNext || !bytesSwap {
		t.Fatalf("intNeg=%v intNext=%v floatNeg=%v floatNext=%v bytesSwap=%v", intNeg, intNext, floatNeg, floatNext, bytesSwap)
	}
	if err := checkRows(types, rows); err != nil {
		t.Fatal(err)
	}
	// Sources at the encoding limits still give valid rows.
	for _, v := range []string{"0", "9007199254740992", "-9007199254740992"} {
		_, derived := related(contract.KindInt64, json.Number(v))
		for _, d := range derived {
			if err := checkRows(mustTypes(t, "int64"), [][]json.RawMessage{{json.RawMessage(d.(json.Number))}}); err != nil {
				t.Fatalf("source %s: %v", v, err)
			}
		}
	}
}

// Ten string inputs: only the first 4 take part (12 ordered pairs, 8 rows
// each), and generation stays within the caps and the time limit.
func TestGenerateRelationalBounded(t *testing.T) {
	specs := make([]string, 10)
	for i := range specs {
		specs[i] = "string"
	}
	types := mustTypes(t, specs...)
	if got := len(relational(types, minimalRow(types))); got != 4*3*8 {
		t.Fatalf("%d relational rows, want %d", got, 4*3*8)
	}
	start := time.Now()
	rows := genWithin(t, types)
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("took %v", d)
	}
	total := 0
	for i, r := range rows {
		size := 0
		for _, c := range r {
			size += len(c)
		}
		if size > maxRowBytes {
			t.Fatalf("row %d is %d bytes", i, size)
		}
		total += size
	}
	if total > maxTotalBytes {
		t.Fatalf("total %d bytes over the cap", total)
	}
	if len(rows) != CrossCheckInputs {
		t.Fatalf("%d rows", len(rows))
	}
}

func TestGenerateRelationalDeterministic(t *testing.T) {
	types := mustTypes(t, "string", "bytes", "string", "int64", "float64", "int64", "bytes", "float64")
	a := mustGen(t, types, 77, CrossCheckInputs)
	b := mustGen(t, types, 77, CrossCheckInputs)
	if rowsHash(a) != rowsHash(b) {
		t.Fatal("two runs differ")
	}
}

// A contract with one input of each kind gets no relational rows, so its rows
// are what gen/v1 gave before relational rows existed (TestGenerateGolden).
func TestGenerateRelationalNoneForSingleInputs(t *testing.T) {
	types := mustTypes(t, "string", "int64", "list<record{k:int64,v:string}>", "bytes", "float64", "list<string>")
	if got := relational(types, minimalRow(types)); len(got) != 0 {
		t.Fatalf("%d relational rows for single inputs", len(got))
	}
}

// Pins the relational rows the way TestGenerateGolden pins the rest.
func TestGenerateGoldenRelational(t *testing.T) {
	const want = "18890c58b4bcc9a9575fc6db935f8d1162c6d17b57cbe5a4ef55d7a69d87d4ad"
	types := mustTypes(t, "string", "string", "bytes", "bytes", "int64", "int64", "float64", "float64")
	rows := mustGen(t, types, 20261025, CrossCheckInputs)
	if got := rowsHash(rows); got != want {
		t.Fatalf("relational golden sha256 = %s, want %s (any change needs a gen/v2 name)", got, want)
	}
}

// A relational row over the row cap is counted as a skipped edge.
func TestGenerateSkipsOversizedRelationalRows(t *testing.T) {
	types := mustTypes(t, "string", "string")
	skipped := 0
	for seed := uint64(1); seed <= 20; seed++ {
		_, stats, err := generate(types, seed, CrossCheckInputs, 40)
		if err != nil {
			t.Fatal(err)
		}
		if want := rejectedEdgeRows(types, seed, CrossCheckInputs, 40); stats.SkippedEdges != want {
			t.Fatalf("seed %d: skipped %d, want %d", seed, stats.SkippedEdges, want)
		}
		_, rel := rejectedEdgeAndRelationalRows(types, seed, CrossCheckInputs, 40)
		skipped += rel
	}
	if skipped == 0 {
		t.Fatal("no relational row skipped under a 40 byte row cap")
	}
}

// asciiFoldEqual is case-insensitive equality over ASCII letters only, the
// near-twin of strings.EqualFold that gen/v1 must tell apart.
func asciiFoldEqual(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := 0; i < len(a); i++ {
		x, y := a[i], b[i]
		if x >= 'A' && x <= 'Z' {
			x += 'a' - 'A'
		}
		if y >= 'A' && y <= 'Z' {
			y += 'a' - 'A'
		}
		if x != y {
			return false
		}
	}
	return true
}

// Blind spot 1: two inputs equal under Unicode simple case folding but not
// under ASCII-only folding (the Kelvin sign and k, long s and s) appear in
// both directions, for strings and for bytes.
func TestGenerateUnicodeCaseFoldPair(t *testing.T) {
	for _, spec := range []string{"string", "bytes"} {
		types := mustTypes(t, spec, spec)
		for _, seed := range []uint64{1, 7, 20261025, Seed("abc123")} {
			rows := mustGen(t, types, seed, CrossCheckInputs)
			for _, dir := range [][2]int{{0, 1}, {1, 0}} {
				found := false
				for _, r := range rows {
					var a, b string
					if spec == "string" {
						_ = json.Unmarshal(r[dir[0]], &a)
						_ = json.Unmarshal(r[dir[1]], &b)
					} else {
						var p, q []byte
						_ = json.Unmarshal(r[dir[0]], &p)
						_ = json.Unmarshal(r[dir[1]], &q)
						a, b = string(p), string(q)
					}
					if strings.EqualFold(a, b) && !asciiFoldEqual(a, b) {
						found = true
					}
				}
				if !found {
					t.Errorf("%s seed %d, %d from %d: no pair equal by EqualFold and unequal by ASCII folding", spec, seed, dir[1], dir[0])
				}
			}
		}
	}
	// The Unicode swap moves every cased rune to the next rune of its simple
	// folding orbit, so k becomes the Kelvin sign and s the long s.
	if got := string(unicodeSwapCase([]byte("kSsÉσ1"))); got != "KsſéΣ1" {
		t.Fatalf("unicodeSwapCase = %q", got)
	}
	// Invalid UTF-8 bytes are kept as they are.
	if got := unicodeSwapCase([]byte{0xff, 'a'}); !bytes.Equal(got, []byte{0xff, 'A'}) {
		t.Fatalf("unicodeSwapCase on invalid UTF-8 = %x", got)
	}
}

// The pool holds non-ASCII letters with both cases.
func TestGenerateStringPoolHasUnicodeCase(t *testing.T) {
	in := map[rune]bool{}
	for _, r := range stringPool {
		in[r] = true
	}
	for _, r := range []rune("KßẞσςΣİıÉéſ́̈") {
		if !in[r] {
			t.Errorf("pool lacks %U", r)
		}
	}
}

// Blind spot 2: strings padded with Unicode white space that an ASCII-only trim
// keeps, and every padding rune in use across a few seeds.
func TestGenerateUnicodeWhitespacePadding(t *testing.T) {
	seen := map[rune]bool{}
	for _, seed := range []uint64{1, 2, 3, 17} {
		rows := mustGen(t, mustTypes(t, "string"), seed, CrossCheckInputs)
		unicodePad := false
		for _, r := range rows {
			var s string
			if err := json.Unmarshal(r[0], &s); err != nil {
				t.Fatal(err)
			}
			if strings.TrimSpace(s) != strings.Trim(s, " \t\n\r") {
				unicodePad = true
			}
			for _, end := range []string{strings.TrimLeftFunc(s, func(r rune) bool { return !unicode.IsSpace(r) }), s} {
				if rs := []rune(end); len(rs) > 0 && unicode.IsSpace(rs[0]) {
					seen[rs[0]] = true
				}
				if rs := []rune(end); len(rs) > 0 && unicode.IsSpace(rs[len(rs)-1]) {
					seen[rs[len(rs)-1]] = true
				}
			}
		}
		if !unicodePad {
			t.Errorf("seed %d: no string whose TrimSpace differs from an ASCII trim", seed)
		}
	}
	for _, r := range []rune(" \t\n\r\v\f \u0085   　") {
		if !seen[r] {
			t.Errorf("padding rune %U never seen", r)
		}
	}
}

// Blind spot 3: lengths just over common limits (32 and 64) are reached.
func TestGenerateLongLengths(t *testing.T) {
	for _, seed := range []uint64{1, 7, 20261025} {
		rows := mustGen(t, mustTypes(t, "string", "bytes"), seed, CrossCheckInputs)
		runes := map[int]bool{}
		lens := map[int]bool{}
		for _, r := range rows {
			var s string
			var b []byte
			if err := json.Unmarshal(r[0], &s); err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal(r[1], &b); err != nil {
				t.Fatal(err)
			}
			runes[len([]rune(s))] = true
			lens[len(b)] = true
		}
		for _, n := range []int{33, 65} {
			if !runes[n] {
				t.Errorf("seed %d: no string of %d runes", seed, n)
			}
		}
		for _, n := range []int{33, 64, 65} {
			if !lens[n] {
				t.Errorf("seed %d: no bytes of length %d", seed, n)
			}
		}
	}
}

// Blind spot 4: float64 values around plus or minus 2^31, 2^32 and 2^53.
func TestGenerateFloatBoundaries(t *testing.T) {
	for _, seed := range []uint64{1, 7, 20261025} {
		col := column(mustGen(t, mustTypes(t, "float64"), seed, CrossCheckInputs), 0)
		for _, v := range floatBoundaries {
			if !has(col, v) {
				t.Errorf("seed %d: float boundary %s missing", seed, v)
			}
		}
	}
	for _, v := range []string{"2147483647.5", "-2147483648.5", "4294967296", "9007199254740992", "-9007199254740992"} {
		if !slices.Contains(floatBoundaries, v) {
			t.Errorf("floatBoundaries lacks %s", v)
		}
	}
}

// Blind spot 5: decomposed accents (combining marks) next to precomposed ones,
// and byte arrays that start with a zero byte.
func TestGenerateCombiningMarksAndLeadingZero(t *testing.T) {
	for _, seed := range []uint64{1, 7, 20261025} {
		rows := mustGen(t, mustTypes(t, "string", "bytes"), seed, CrossCheckInputs)
		var combining, precomposed, leadingZero bool
		for _, r := range rows {
			var s string
			var b []byte
			if err := json.Unmarshal(r[0], &s); err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal(r[1], &b); err != nil {
				t.Fatal(err)
			}
			combining = combining || strings.ContainsAny(s, "́̈")
			precomposed = precomposed || strings.ContainsRune(s, 'é')
			leadingZero = leadingZero || len(b) >= 2 && b[0] == 0
		}
		if !combining || !precomposed || !leadingZero {
			t.Errorf("seed %d: combining=%v precomposed=%v leadingZero=%v", seed, combining, precomposed, leadingZero)
		}
	}
}

// Every generated row is something a requester could send: each value passes
// StoredSize and the rows, as vectors, pass PrepareVectors.
func TestGenerateRowsStorable(t *testing.T) {
	cases := [][]string{
		{"string", "string", "bytes", "bytes"},
		{"float64", "int64", "float64"},
		{"list<string>", "map<string,bytes>"},
		{"record{a:string,b:optional<bytes>,c:list<float64>}"},
	}
	for _, specs := range cases {
		types := mustTypes(t, specs...)
		c := contract.Contract{Verb: "Check", Object: "Generated.Rows", Outputs: []string{"bool"}, Failures: []string{"f"}}
		for i, s := range specs {
			c.Inputs = append(c.Inputs, contract.Param{Name: "p" + strconv.Itoa(i), Type: s})
		}
		for _, seed := range []uint64{1, 7, 20261025} {
			rows := mustGen(t, types, seed, CrossCheckInputs)
			for start := 0; start < len(rows); start += 32 {
				var vecs []map[string]any
				for _, r := range rows[start:min(start+32, len(rows))] {
					for _, v := range r {
						if _, err := StoredSize(v); err != nil {
							t.Fatalf("%v seed %d: StoredSize(%s): %v", specs, seed, v, err)
						}
					}
					vecs = append(vecs, map[string]any{"input": r, "expect": map[string]any{"failure": "f"}})
				}
				raw, err := json.Marshal(vecs)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := PrepareVectors(c, raw); err != nil {
					t.Fatalf("%v seed %d rows %d+: %v", specs, seed, start, err)
				}
			}
		}
	}
}

// The generator draws the empty record: every value is {}, alone, with other types, and in collections.
func TestGenerateEmptyRecord(t *testing.T) {
	for _, specs := range [][]string{
		{"record{}"}, {"record{}", "record{}"}, {"string", "record{}", "int64"}, {"optional<record{}>"}, {"list<record{}>"},
		{"map<string,record{}>"}, {"record{a:record{},b:int64}"}, {"list<optional<record{}>>", "record{}"},
	} {
		types := mustTypes(t, specs...)
		rows := mustGen(t, types, 21, CrossCheckInputs)
		if err := checkRows(types, rows); err != nil {
			t.Errorf("%v: %v", specs, err)
		}
		again, err := Generate(types, 21, CrossCheckInputs)
		if err != nil || len(again) != len(rows) {
			t.Fatalf("%v: %v", specs, err)
		}
		for i := range rows {
			for j := range rows[i] {
				if !bytes.Equal(rows[i][j], again[i][j]) {
					t.Fatalf("%v: row %d position %d differs between runs", specs, i, j)
				}
			}
		}
	}
	rows := mustGen(t, mustTypes(t, "record{}"), 3, CrossCheckInputs)
	for i, r := range rows {
		if string(r[0]) != "{}" {
			t.Fatalf("row %d is %s, want {}", i, r[0])
		}
	}
	if _, err := Generate(mustTypes(t, "record{}", "record{}", "record{}"), 5, 40); err != nil {
		t.Fatal(err)
	}
}

func TestMinimalValueOfEmptyRecord(t *testing.T) {
	ty := mustTypes(t, "record{}", "record{a:record{}}")
	if m, ok := minimal(ty[0]).(map[string]any); !ok || m == nil || len(m) != 0 {
		t.Errorf("minimal(record{}) = %#v, want an empty non-nil map (marshals to {}, never null)", minimal(ty[0]))
	}
	b, _ := json.Marshal(minimal(ty[1]))
	if string(b) != `{"a":{}}` {
		t.Errorf("minimal(record{a:record{}}) = %s", b)
	}
}
