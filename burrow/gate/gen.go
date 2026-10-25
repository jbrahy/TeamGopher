package gate

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math/bits"
	"math/rand/v2"
	"strconv"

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
	g := &gen{src: rand.NewPCG(seed, seed^0x9e3779b97f4a7c15)}
	rows := make([][]json.RawMessage, 0, n)
	total := 0
	add := func(vals []any) error {
		row, size, err := encodeRow(vals)
		if err != nil {
			return err
		}
		if size > maxRowBytes {
			vals = minimalRow(inputs)
			if row, size, err = encodeRow(vals); err != nil {
				return err
			}
		}
		if total+size > maxTotalBytes {
			if row, size, err = encodeRow(minimalRow(inputs)); err != nil {
				return err
			}
			if total+size > maxTotalBytes {
				return errors.New("generated rows exceed the total size cap")
			}
		}
		total += size
		rows = append(rows, row)
		return nil
	}

	base := g.row(inputs)
	if size := rowSize(base); size > maxRowBytes {
		base = minimalRow(inputs)
	}
	for i := range inputs {
		for _, e := range g.edges(inputs[i], base[i], 0) {
			if len(rows) >= n {
				break
			}
			vals := append([]any(nil), base...)
			vals[i] = e
			if err := add(vals); err != nil {
				return nil, err
			}
		}
	}
	for len(rows) < n {
		vals := g.row(inputs)
		for try := 0; rowSize(vals) > maxRowBytes && try < maxRedraws; try++ {
			vals = g.row(inputs)
		}
		if rowSize(vals) > maxRowBytes {
			vals = base
		}
		if err := add(vals); err != nil {
			return nil, err
		}
	}
	if err := checkRows(inputs, rows); err != nil {
		return nil, err
	}
	return rows, nil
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

func marshal(v any) (json.RawMessage, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}

// gen draws from PCG directly with its own bounded-integer reduction, so rows
// depend only on the PCG algorithm and not on math/rand/v2 helper methods.
type gen struct {
	src *rand.PCG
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
		vals[i] = g.value(t, 0)
	}
	return vals
}

func (g *gen) value(t contract.Type, depth int) any {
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
		for k := g.rng(0, 8); k > 0; k-- {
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
	}
	return 3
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
		out := []any{[]any{}}
		for _, k := range []int{1, 3} {
			l := make([]any, k)
			for i := range l {
				l[i] = g.value(*t.Elem, depth+1)
			}
			out = append(out, l)
		}
		return out
	case contract.KindMap:
		return []any{map[string]any{}, map[string]any{g.str(): g.value(*t.Elem, depth+1)}}
	case contract.KindOptional:
		inner := base
		if inner == nil {
			inner = g.value(*t.Elem, depth)
		}
		out := []any{nil}
		return append(out, g.edges(*t.Elem, inner, depth)...)
	case contract.KindRecord:
		b, _ := base.(map[string]any)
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
