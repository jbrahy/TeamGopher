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
// order: the spec 5.2 edge rows first, then seeded random rows. The same types,
// seed and n give the same rows. Every row is checked against the vector shape
// rules and a failing row is an error.
func Generate(inputs []contract.Type, seed uint64, n int) ([][]json.RawMessage, error) {
	rows, _, err := GenerateWithStats(inputs, seed, n)
	return rows, err
}

// Stats reports what Generate left out.
type Stats struct {
	// SkippedEdges counts edge rows dropped because they exceeded the row cap.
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

// float64 builds the decimal literal from integer units, so no float formatting
// is involved: k/8 is thousandths, the wide values are millionths.
func (g *gen) float64() json.Number {
	if g.pct(60) {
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
	return append(p, '\u00e9', '\u00df', '\u65e5', '\U0001F600')
}()

func (g *gen) str() string {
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
				p = append(p, []rune{' ', '\t'}[g.below(2)])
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

func (g *gen) bytes() string {
	b := make([]byte, g.rng(0, 24))
	for i := range b {
		b[i] = byte(g.below(256))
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
