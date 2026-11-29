package gate

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math/bits"
	"math/rand/v2"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/TeamGopher/burrow/contract"
	"github.com/TeamGopher/burrow/vector"
)

const (
	// GeneratorName names the cross-check input generator version. Any change to
	// the rows it produces for a given seed needs a new name.
	GeneratorName = "gen/v1"
	// CrossCheckInputs is the number of rows a cross-check run uses.
	CrossCheckInputs = 200
)

const (
	maxRowBytes   = 4096
	maxTotalBytes = 512 * 1024
	maxRedraws    = 10
	maxInt        = 1 << 53

	// Draw budgets, in value nodes. Requester types are untrusted and can nest
	// 32 deep, so a draw stops growing once its budget is spent and the rest of
	// the value is minimal (empty collection, zero scalar, null optional).
	rowNodes    = 300 // per row, split evenly across the input positions
	minPosNodes = 100 // floor of the per-position share
	// edgeNodes is the budget per filler value inside an edge row. The edge
	// phase itself is unbudgeted but linear in the size of the type.
	edgeNodes  = 32
	totalNodes = 500000 // per Generate call, drawn rows and edge values together
)

// Seed derives the generator seed from the requester's intent hash: the first 8
// bytes, big endian, of sha256("burrow-crosscheck/v1\x00" + keyHash).
func Seed(keyHash string) uint64 {
	sum := sha256.Sum256([]byte("burrow-crosscheck/v1\x00" + keyHash))
	return binary.BigEndian.Uint64(sum[:8])
}

// Generate returns n input rows for the requester's input types, in requester
// order: the spec 5.2 edge rows first, then the relational edge rows (see
// relational), then seeded random rows. The same types,
// seed and n give the same rows. Every row is checked against the vector shape
// rules and a failing row is an error.
func Generate(inputs []contract.Type, seed uint64, n int) ([][]json.RawMessage, error) {
	rows, _, err := GenerateWithStats(inputs, seed, n)
	return rows, err
}

// Stats reports what Generate left out.
type Stats struct {
	// SkippedEdges counts edge rows, relational ones included, dropped because
	// they exceeded the row cap.
	SkippedEdges int
}

// GenerateWithStats is Generate that also reports skipped edge rows.
func GenerateWithStats(inputs []contract.Type, seed uint64, n int) ([][]json.RawMessage, Stats, error) {
	return generate(inputs, seed, n, maxRowBytes)
}

func generate(inputs []contract.Type, seed uint64, n int, rowCap int) ([][]json.RawMessage, Stats, error) {
	var stats Stats
	g := &gen{src: rand.NewPCG(seed, seed^0x9e3779b97f4a7c15), total: totalNodes}
	if len(inputs) > 0 {
		g.perPos = max(rowNodes/len(inputs), minPosNodes)
	}
	rows := make([][]json.RawMessage, 0, n)
	total := 0
	// Every row still to come may need the minimal fallback, so a row only fits
	// if the rows after it can still be minimal within the total cap.
	_, minSize, err := encodeRow(minimalRow(inputs))
	if err != nil {
		return nil, stats, err
	}
	add := func(vals []any) (bool, error) {
		row, size, err := encodeRow(vals)
		if err != nil {
			return false, err
		}
		if size > rowCap || total+size+(n-len(rows)-1)*minSize > maxTotalBytes {
			return false, nil
		}
		total += size
		rows = append(rows, row)
		return true, nil
	}
	addOrMinimal := func(vals []any) error {
		ok, err := add(vals)
		if err != nil || ok {
			return err
		}
		if ok, err = add(minimalRow(inputs)); err != nil {
			return err
		}
		if !ok {
			return errors.New("generated rows exceed the size caps")
		}
		return nil
	}

	base := g.row(inputs)
	if rowSize(base) > rowCap {
		base = minimalRow(inputs)
	}
	for i := range inputs {
		for _, e := range g.edges(inputs[i], base[i], 0) {
			if len(rows) >= n {
				break
			}
			vals := append([]any(nil), base...)
			vals[i] = e
			ok, err := add(vals)
			if err != nil {
				return nil, stats, err
			}
			if !ok {
				stats.SkippedEdges++
			}
		}
	}
	for _, vals := range relational(inputs, base) {
		if len(rows) >= n {
			break
		}
		ok, err := add(vals)
		if err != nil {
			return nil, stats, err
		}
		if !ok {
			stats.SkippedEdges++
		}
	}
	for len(rows) < n {
		vals := g.row(inputs)
		for try := 0; rowSize(vals) > rowCap && try < maxRedraws; try++ {
			vals = g.row(inputs)
		}
		if rowSize(vals) > rowCap {
			vals = base
		}
		if err := addOrMinimal(vals); err != nil {
			return nil, stats, err
		}
	}
	if err := checkRows(inputs, rows); err != nil {
		return nil, stats, err
	}
	return rows, stats, nil
}

// checkRows runs the vector input shape rules on every row.
func checkRows(types []contract.Type, rows [][]json.RawMessage) error {
	c := contract.Contract{Failures: []string{"f"}}
	for _, t := range types {
		c.Inputs = append(c.Inputs, contract.Param{Name: "p", Type: t.String()})
	}
	for i, r := range rows {
		v := vector.Vector{Name: "row", Category: "happy", Input: r, Expect: vector.Expect{Failure: "f"}}
		if err := v.Validate(c); err != nil {
			return fmt.Errorf("generated row %d: %w", i, err)
		}
	}
	return nil
}

func encodeRow(vals []any) ([]json.RawMessage, int, error) {
	row := make([]json.RawMessage, len(vals))
	size := 0
	for i, v := range vals {
		b, err := marshal(v)
		if err != nil {
			return nil, 0, err
		}
		row[i] = b
		size += len(b)
	}
	return row, size, nil
}

func rowSize(vals []any) int {
	_, size, err := encodeRow(vals)
	if err != nil {
		return maxRowBytes + 1
	}
	return size
}

// marshal encodes a drawn value as compact JSON with sorted object keys and no
// HTML escaping. It handles only the types the generator produces.
func marshal(v any) (json.RawMessage, error) {
	return appendValue(nil, v)
}

func appendValue(b []byte, v any) ([]byte, error) {
	switch x := v.(type) {
	case nil:
		return append(b, "null"...), nil
	case json.Number:
		return append(b, x...), nil
	case bool:
		return strconv.AppendBool(b, x), nil
	case string:
		return appendString(b, x), nil
	case []any:
		b = append(b, '[')
		for i, e := range x {
			if i > 0 {
				b = append(b, ',')
			}
			var err error
			if b, err = appendValue(b, e); err != nil {
				return nil, err
			}
		}
		return append(b, ']'), nil
	case map[string]any:
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		b = append(b, '{')
		for i, k := range keys {
			if i > 0 {
				b = append(b, ',')
			}
			b = appendString(b, k)
			b = append(b, ':')
			var err error
			if b, err = appendValue(b, x[k]); err != nil {
				return nil, err
			}
		}
		return append(b, '}'), nil
	}
	return nil, fmt.Errorf("cannot encode %T", v)
}

// appendString writes s as a JSON string: quote, backslash, \n, \r, \t and
// other control characters escaped, everything else (including non-ASCII) raw.
func appendString(b []byte, s string) []byte {
	const hex = "0123456789abcdef"
	b = append(b, '"')
	for _, r := range s {
		switch {
		case r == '"' || r == '\\':
			b = append(b, '\\', byte(r))
		case r == '\n':
			b = append(b, '\\', 'n')
		case r == '\r':
			b = append(b, '\\', 'r')
		case r == '\t':
			b = append(b, '\\', 't')
		case r < 0x20:
			b = append(b, '\\', 'u', '0', '0', hex[r>>4], hex[r&15])
		default:
			b = utf8.AppendRune(b, r)
		}
	}
	return append(b, '"')
}

// gen draws from PCG directly with its own bounded-integer reduction, so rows
// depend only on the PCG algorithm and not on math/rand/v2 helper methods.
type gen struct {
	src    *rand.PCG
	perPos int // node budget given to each position's draw
	budget int // nodes left in the current draw
	total  int // nodes left in this Generate call

	// Cycle positions in longLengths and floatBoundaries, so every listed
	// value appears once a kind has had that many such draws.
	longStr, longBytes, floatEdge int
}

// edgeDraw draws a small filler value for an edge row.
func (g *gen) edgeDraw(t contract.Type, depth int) any {
	g.budget = edgeNodes
	return g.value(t, depth)
}

// draw is value with a fresh per-position budget.
func (g *gen) draw(t contract.Type, depth int) any {
	g.budget = g.perPos
	return g.value(t, depth)
}

// below returns a value in [0, n).
func (g *gen) below(n uint64) uint64 {
	hi, _ := bits.Mul64(g.src.Uint64(), n)
	return hi
}

// rng returns a value in [lo, hi].
func (g *gen) rng(lo, hi int64) int64 {
	return lo + int64(g.below(uint64(hi-lo)+1))
}

func (g *gen) pct(p int) bool { return g.below(100) < uint64(p) }

func (g *gen) row(types []contract.Type) []any {
	vals := make([]any, len(types))
	for i, t := range types {
		vals[i] = g.draw(t, 0)
	}
	return vals
}

func (g *gen) value(t contract.Type, depth int) any {
	if g.budget <= 0 || g.total <= 0 {
		return minimal(t)
	}
	g.budget--
	g.total--
	switch t.Kind {
	case contract.KindInt64:
		return g.int64()
	case contract.KindFloat64:
		return g.float64()
	case contract.KindString:
		return g.str()
	case contract.KindBytes:
		return g.bytes()
	case contract.KindBool:
		return g.below(2) == 1
	case contract.KindList:
		return g.list(*t.Elem, depth)
	case contract.KindMap:
		m := map[string]any{}
		for k := min(g.rng(0, 8), listCap(depth)); k > 0; k-- {
			m[g.str()] = g.value(*t.Elem, depth+1)
		}
		return m
	case contract.KindOptional:
		if g.pct(30) {
			return nil
		}
		return g.value(*t.Elem, depth)
	case contract.KindRecord:
		m := make(map[string]any, len(t.Fields))
		for _, f := range t.Fields {
			m[f.Name] = g.value(f.Type, depth)
		}
		return m
	}
	return nil
}

func (g *gen) int64() json.Number {
	var v int64
	switch r := g.below(100); {
	case r < 70:
		v = g.rng(-100, 100)
	case r < 90:
		v = g.rng(-(1 << 31), 1<<31)
	default:
		v = g.rng(-maxInt, maxInt)
	}
	return json.Number(strconv.FormatInt(v, 10))
}

// floatBoundaries are the float64 values around the int32, uint32 and 2^53
// limits where float-to-int conversions saturate, wrap or lose precision. All
// are exact float64 values within the vector limit of plus or minus 2^53.
var floatBoundaries = []string{
	"2147483647", "2147483647.5", "2147483648", "-2147483648", "-2147483648.5", "-2147483649",
	"4294967295", "4294967296", "-4294967296",
	"9007199254740991", "9007199254740992", "-9007199254740991", "-9007199254740992",
}

// float64 builds the decimal literal from integer units, so no float formatting
// is involved: k/8 is thousandths, the wide values are millionths. One draw in
// ten is the next value of floatBoundaries.
func (g *gen) float64() json.Number {
	switch r := g.below(100); {
	case r < 10:
		v := floatBoundaries[g.floatEdge%len(floatBoundaries)]
		g.floatEdge++
		return json.Number(v)
	case r < 65:
		return json.Number(decimal(g.rng(-800, 800)*125, 3))
	}
	return json.Number(decimal(g.rng(-1e15, 1e15), 6))
}

// decimal renders units / 10^scale without trailing zeros; zero is "0".
func decimal(units int64, scale int) string {
	if units == 0 {
		return "0"
	}
	sign := ""
	if units < 0 {
		sign = "-"
		units = -units
	}
	pow := int64(1)
	for i := 0; i < scale; i++ {
		pow *= 10
	}
	whole, frac := units/pow, units%pow
	s := sign + strconv.FormatInt(whole, 10)
	if frac == 0 {
		return s
	}
	f := strconv.FormatInt(frac, 10)
	for len(f) < scale {
		f = "0" + f
	}
	for f[len(f)-1] == '0' {
		f = f[:len(f)-1]
	}
	return s + "." + f
}

var stringPool = func() []rune {
	var p []rune
	for r := 'a'; r <= 'z'; r++ {
		p = append(p, r)
	}
	for r := 'A'; r <= 'Z'; r++ {
		p = append(p, r)
	}
	for r := '0'; r <= '9'; r++ {
		p = append(p, r)
	}
	p = append(p, []rune("-_.,: /\t")...)
	p = append(p, '\u00e9', '\u00df', '\u65e5', '\U0001F600')
	// Non-ASCII letters whose case mapping or folding differs from ASCII rules:
	// E acute, capital sharp s, the three Greek sigmas, dotted capital I and
	// dotless small i, the Kelvin sign (folds to k) and long s (folds to s).
	p = append(p, '\u00c9', '\u1e9e', '\u03c3', '\u03c2', '\u03a3', '\u0130', '\u0131', '\u212a', '\u017f')
	// Combining acute accent and diaeresis, so "e" plus U+0301 appears beside
	// the precomposed U+00E9.
	return append(p, '\u0301', '\u0308')
}()

// padPool is the padding of padded strings: ASCII white space and the Unicode
// white space that strings.TrimSpace removes and an ASCII-only trim keeps.
var padPool = []rune(" \t\n\r\v\f\u00a0\u0085\u2000\u2003\u200a\u3000")

// longLengths are the lengths of one string or bytes draw in ten: at and just
// over the common limits 32 and 64 (runes for strings, bytes for bytes).
var longLengths = []int64{32, 33, 64, 65}

func (g *gen) str() string {
	if g.pct(10) {
		n := longLengths[g.longStr%len(longLengths)]
		g.longStr++
		rs := make([]rune, n)
		for i := range rs {
			rs[i] = stringPool[g.below(uint64(len(stringPool)))]
		}
		return string(rs)
	}
	n := g.rng(0, 24)
	rs := make([]rune, 0, n+6)
	for ; n > 0; n-- {
		rs = append(rs, stringPool[g.below(uint64(len(stringPool)))])
	}
	if g.pct(25) {
		mode := g.below(3)
		pad := func() []rune {
			var p []rune
			for k := g.rng(1, 3); k > 0; k-- {
				p = append(p, padPool[g.below(uint64(len(padPool)))])
			}
			return p
		}
		if mode != 1 {
			rs = append(pad(), rs...)
		}
		if mode != 0 {
			rs = append(rs, pad()...)
		}
	}
	return string(rs)
}

// bytes draws 0 to 24 bytes, or one draw in ten the next of longLengths; 15
// percent of non-empty draws start with a zero byte.
func (g *gen) bytes() string {
	n := g.rng(0, 24)
	if g.pct(10) {
		n = longLengths[g.longBytes%len(longLengths)]
		g.longBytes++
	}
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(g.below(256))
	}
	if n > 0 && g.pct(15) {
		b[0] = 0
	}
	return base64.StdEncoding.EncodeToString(b)
}

// listCap is the longest list allowed at a nesting depth.
func listCap(depth int) int64 {
	switch depth {
	case 0:
		return 32
	case 1:
		return 8
	case 2:
		return 3
	}
	return 2
}

func (g *gen) list(elem contract.Type, depth int) []any {
	var n int64
	if g.pct(55) {
		n = g.rng(0, 8)
	} else {
		n = g.rng(13, 32)
	}
	n = min(n, listCap(depth))
	var pool []any
	if g.pct(40) {
		for i := 0; i < 3; i++ {
			pool = append(pool, g.value(elem, depth+1))
		}
	}
	out := make([]any, 0, n)
	for ; n > 0; n-- {
		if pool != nil {
			out = append(out, pool[g.below(3)])
		} else {
			out = append(out, g.value(elem, depth+1))
		}
	}
	return out
}

// edges returns the spec 5.2 edge values of t. base is the position's base
// value, used for the untouched fields of a record.
func (g *gen) edges(t contract.Type, base any, depth int) []any {
	switch t.Kind {
	case contract.KindInt64:
		var out []any
		for _, s := range []string{"0", "1", "-1", strconv.FormatInt(-maxInt, 10), strconv.FormatInt(maxInt, 10)} {
			out = append(out, json.Number(s))
		}
		return out
	case contract.KindFloat64:
		return []any{json.Number("0"), json.Number("-0.5"), json.Number("0.5")}
	case contract.KindString:
		return []any{"", "a", " ", "\u00e9\u65e5"}
	case contract.KindBytes:
		return []any{"", "AA=="}
	case contract.KindBool:
		return []any{true, false}
	case contract.KindList:
		ee := g.edges(*t.Elem, nil, depth+1)
		out := []any{[]any{}}
		for _, e := range ee {
			out = append(out, []any{e})
		}
		if len(ee) > 0 {
			out = append(out, []any{ee[len(ee)-1], ee[(len(ee)+len(ee)-2)%len(ee)], ee[0]})
		}
		return append(out, []any{g.edgeDraw(*t.Elem, depth+1), g.edgeDraw(*t.Elem, depth+1), g.edgeDraw(*t.Elem, depth+1)})
	case contract.KindMap:
		out := []any{map[string]any{}}
		for _, e := range g.edges(*t.Elem, nil, depth+1) {
			out = append(out, map[string]any{g.str(): e})
		}
		return out
	case contract.KindOptional:
		inner := base
		if inner == nil {
			inner = g.draw(*t.Elem, depth)
		}
		out := []any{nil}
		return append(out, g.edges(*t.Elem, inner, depth)...)
	case contract.KindRecord:
		b, _ := base.(map[string]any)
		if b == nil {
			b, _ = g.draw(t, depth).(map[string]any)
		}
		var out []any
		for _, f := range t.Fields {
			for _, e := range g.edges(f.Type, b[f.Name], depth) {
				m := make(map[string]any, len(b))
				for k, v := range b {
					m[k] = v
				}
				m[f.Name] = e
				out = append(out, m)
			}
		}
		return out
	}
	return nil
}

// maxRelationalInputs bounds the relational rows: only the first 4 top-level
// inputs of each relational kind take part, so a kind gives at most 4*3 = 12
// ordered pairs (96 string or bytes rows, 36 int64 or float64 rows).
const maxRelationalInputs = 4

var relationalKinds = []contract.Kind{contract.KindString, contract.KindBytes, contract.KindInt64, contract.KindFloat64}

// relational returns the relational edge rows. For each ordered pair (i, j) of
// top-level inputs of the same string, bytes, int64 or float64 type, input i
// takes a source value and input j a value derived from it; every other
// position stays at base. string and bytes pairs then get one more row, i at
// foldSource and j at its Unicode case swap. Kinds go in the fixed order above
// and pairs in position order. Nothing here draws from the generator.
func relational(types []contract.Type, base []any) [][]any {
	var out [][]any
	for _, k := range relationalKinds {
		var pos []int
		for i, t := range types {
			if t.Kind == k && len(pos) < maxRelationalInputs {
				pos = append(pos, i)
			}
		}
		for _, i := range pos {
			for _, j := range pos {
				if i == j {
					continue
				}
				src, derived := related(k, base[i])
				for _, d := range derived {
					vals := append([]any(nil), base...)
					vals[i] = src
					vals[j] = d
					out = append(out, vals)
				}
				if k == contract.KindString || k == contract.KindBytes {
					vals := append([]any(nil), base...)
					vals[i], vals[j] = foldPair(k)
					out = append(out, vals)
				}
			}
		}
	}
	return out
}

// relationalSource is the source used when a base string or bytes value is
// shorter than 3 or has no ASCII letter, so every derived value differs.
const relationalSource = "aB1"

// foldSource has a rune of every kind of simple folding orbit gen/v1 targets:
// k (whose orbit holds the Kelvin sign), E acute, a Greek sigma, s (whose orbit
// holds long s) and sharp s. Its Unicode case swap "\u212a\u00e9\u03a3\u017f\u1e9e"
// is equal to it under strings.EqualFold and unequal under ASCII-only folding.
const foldSource = "k\u00c9\u03c3s\u00df"

// foldPair returns foldSource and its Unicode case swap, as k's JSON values.
func foldPair(k contract.Kind) (any, any) {
	swapped := unicodeSwapCase([]byte(foldSource))
	if k == contract.KindBytes {
		enc := base64.StdEncoding.EncodeToString
		return enc([]byte(foldSource)), enc(swapped)
	}
	return foldSource, string(swapped)
}

// related returns the source value for a relational pair and the values derived
// from it. string and bytes: an identical copy, the ASCII case swap, the Unicode
// case swap, the proper prefix without the last rune (byte), the proper suffix
// without the first, the middle without both, and the source with one byte
// appended ('x' for strings, a zero byte for bytes). int64 and float64: the same value, its negation and
// the value plus 1, from a source that is never 0 and never 2^53.
func related(k contract.Kind, v any) (any, []any) {
	switch k {
	case contract.KindString:
		s, _ := v.(string)
		rs := []rune(s)
		if len(rs) < 3 || !hasASCIILetter([]byte(s)) {
			s = relationalSource
			rs = []rune(s)
		}
		n := len(rs)
		return s, []any{s, string(swapASCIICase([]byte(s))), string(unicodeSwapCase([]byte(s))), string(rs[:n-1]), string(rs[1:]), string(rs[1 : n-1]), s + "x"}
	case contract.KindBytes:
		s, _ := v.(string)
		b, err := base64.StdEncoding.DecodeString(s)
		if err != nil || len(b) < 3 || !hasASCIILetter(b) {
			b = []byte(relationalSource)
		}
		enc := base64.StdEncoding.EncodeToString
		n := len(b)
		return enc(b), []any{enc(b), enc(swapASCIICase(b)), enc(unicodeSwapCase(b)), enc(b[:n-1]), enc(b[1:]), enc(b[1 : n-1]), enc(append(b[:n:n], 0))}
	case contract.KindInt64:
		num, _ := v.(json.Number)
		x, _ := strconv.ParseInt(string(num), 10, 64)
		if x == 0 {
			x = 1
		}
		if x == maxInt {
			x = maxInt - 1
		}
		f := func(x int64) any { return json.Number(strconv.FormatInt(x, 10)) }
		return f(x), []any{f(x), f(-x), f(x + 1)}
	case contract.KindFloat64:
		num, _ := v.(json.Number)
		u := decimalUnits(string(num))
		if u == 0 {
			u = 1e6
		}
		f := func(u int64) any { return json.Number(decimal(u, 6)) }
		return f(u), []any{f(u), f(-u), f(u + 1e6)}
	}
	return nil, nil
}

// decimalUnits parses a literal written by decimal (at most 6 fraction digits)
// into millionths.
func decimalUnits(s string) int64 {
	neg := len(s) > 0 && s[0] == '-'
	if neg {
		s = s[1:]
	}
	whole, frac, _ := strings.Cut(s, ".")
	frac = (frac + "000000")[:6]
	w, _ := strconv.ParseInt(whole, 10, 64)
	f, _ := strconv.ParseInt(frac, 10, 64)
	u := w*1e6 + f
	if neg {
		u = -u
	}
	return u
}

func hasASCIILetter(b []byte) bool {
	for _, c := range b {
		if c|0x20 >= 'a' && c|0x20 <= 'z' {
			return true
		}
	}
	return false
}

// swapASCIICase returns a copy of b with the case of every ASCII letter swapped.
func swapASCIICase(b []byte) []byte {
	out := make([]byte, len(b))
	for i, c := range b {
		if c|0x20 >= 'a' && c|0x20 <= 'z' {
			c ^= 0x20
		}
		out[i] = c
	}
	return out
}

// unicodeSwapCase returns a copy of b with every UTF-8 encoded rune replaced by
// the next rune of its simple case folding orbit (unicode.SimpleFold): a and A
// swap, k becomes the Kelvin sign, s becomes long s, sigma becomes capital
// sigma. Bytes that are not valid UTF-8 are copied unchanged.
func unicodeSwapCase(b []byte) []byte {
	out := make([]byte, 0, len(b))
	for i := 0; i < len(b); {
		r, size := utf8.DecodeRune(b[i:])
		if r == utf8.RuneError && size == 1 {
			out = append(out, b[i])
			i++
			continue
		}
		out = utf8.AppendRune(out, unicode.SimpleFold(r))
		i += size
	}
	return out
}

// minimalRow is the smallest valid row, used when a drawn row is over the size
// cap and no smaller base row exists.
func minimalRow(types []contract.Type) []any {
	vals := make([]any, len(types))
	for i, t := range types {
		vals[i] = minimal(t)
	}
	return vals
}

func minimal(t contract.Type) any {
	switch t.Kind {
	case contract.KindInt64, contract.KindFloat64:
		return json.Number("0")
	case contract.KindString, contract.KindBytes:
		return ""
	case contract.KindBool:
		return false
	case contract.KindList:
		return []any{}
	case contract.KindMap:
		return map[string]any{}
	case contract.KindRecord:
		m := make(map[string]any, len(t.Fields))
		for _, f := range t.Fields {
			m[f.Name] = minimal(f.Type)
		}
		return m
	}
	return nil
}
