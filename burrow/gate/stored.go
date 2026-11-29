package gate

import (
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/TeamGopher/burrow/contract"
)

// Caps on what a gate lookup stores in lookup_trails, checked at validation so the database never refuses an answered
// lookup's trail. Migration 0007 measures stored JSON as jsonb text (octet_length(x::jsonb::text)).
const (
	// MaxStoredVectorsBytes is lookup_trails.request_vectors' cap on the prepared vectors.
	MaxStoredVectorsBytes = 512 << 10
	// MaxContractBytes caps the requester's contract as stored; the column allows twice this.
	MaxContractBytes = 16 << 10
	// MaxIntentPathBytes is lookup_trails.intent_path's cap (it counts characters; paths are ASCII).
	MaxIntentPathBytes = 512
	// maxNumberText caps one number as jsonb prints it. Every float64 and int64 fits (the longest, a subnormal
	// float64, is under 400 characters); numeric refuses some longer ones outright.
	maxNumberText = 1024
	// maxExponent bounds the exponent digits parsed, so the length arithmetic cannot overflow.
	maxExponent = 9999
)

// StoredSize returns the length in bytes of the text Postgres prints for the JSON value raw stored as jsonb, that is
// octet_length(raw::jsonb::text): a space after every ':' and ',', numbers in plain notation (1e308 is 309 digits)
// and strings with jsonb's own escapes. It is exact when no object repeats a key (jsonb keeps the last) and an upper
// bound otherwise. It refuses what jsonb cannot store or what this check will not size: invalid UTF-8, a NUL
// (\u0000), an unpaired UTF-16 surrogate escape, and a number longer than maxNumberText characters in plain notation.
// The messages name no value. raw must be valid JSON.
func StoredSize(raw []byte) (int, error) {
	p := &sizer{b: raw}
	p.space()
	n, err := p.value()
	if err != nil {
		return 0, err
	}
	p.space()
	if p.i != len(p.b) {
		return 0, errors.New("not a single json value")
	}
	return n, nil
}

type sizer struct {
	b []byte
	i int
}

var errSyntax = errors.New("not valid json")

func (p *sizer) space() {
	for p.i < len(p.b) && (p.b[p.i] == ' ' || p.b[p.i] == '\t' || p.b[p.i] == '\n' || p.b[p.i] == '\r') {
		p.i++
	}
}

func (p *sizer) value() (int, error) {
	if p.i >= len(p.b) {
		return 0, errSyntax
	}
	switch c := p.b[p.i]; {
	case c == '{' || c == '[':
		return p.container(c)
	case c == '"':
		return p.str()
	case c == 't' && strings.HasPrefix(string(p.b[p.i:min(p.i+4, len(p.b))]), "true"):
		p.i += 4
		return 4, nil
	case c == 'f' && strings.HasPrefix(string(p.b[p.i:min(p.i+5, len(p.b))]), "false"):
		p.i += 5
		return 5, nil
	case c == 'n' && strings.HasPrefix(string(p.b[p.i:min(p.i+4, len(p.b))]), "null"):
		p.i += 4
		return 4, nil
	case c == '-' || c >= '0' && c <= '9':
		return p.number()
	}
	return 0, errSyntax
}

// container sizes an object or array: "{" members joined by ", " "}", each member `"key": value`.
func (p *sizer) container(open byte) (int, error) {
	end := byte(']')
	if open == '{' {
		end = '}'
	}
	p.i++
	n := 2
	for first := true; ; first = false {
		p.space()
		if p.i < len(p.b) && p.b[p.i] == end {
			p.i++
			return n, nil
		}
		if !first {
			if p.i >= len(p.b) || p.b[p.i] != ',' {
				return 0, errSyntax
			}
			p.i++
			p.space()
			n += 2
		}
		if open == '{' {
			if p.i >= len(p.b) || p.b[p.i] != '"' {
				return 0, errSyntax
			}
			k, err := p.str()
			if err != nil {
				return 0, err
			}
			p.space()
			if p.i >= len(p.b) || p.b[p.i] != ':' {
				return 0, errSyntax
			}
			p.i++
			p.space()
			n += k + 2
		}
		v, err := p.value()
		if err != nil {
			return 0, err
		}
		n += v
	}
}

// str sizes a string literal as jsonb prints it: '"', '\\' and \b \f \n \r \t take two bytes, other control
// characters six (\u00XX), everything else its UTF-8 length.
func (p *sizer) str() (int, error) {
	p.i++
	n := 2
	for {
		if p.i >= len(p.b) {
			return 0, errSyntax
		}
		c := p.b[p.i]
		switch {
		case c == '"':
			p.i++
			return n, nil
		case c == '\\':
			r, err := p.escape()
			if err != nil {
				return 0, err
			}
			n += runeText(r)
		case c < 0x20:
			return 0, errSyntax
		default:
			r, size := utf8.DecodeRune(p.b[p.i:])
			if r == utf8.RuneError && size == 1 {
				return 0, errors.New("a string is not valid UTF-8")
			}
			p.i += size
			n += runeText(r)
		}
	}
}

// escape decodes one escape at p.i, joining a surrogate pair.
func (p *sizer) escape() (rune, error) {
	if p.i+1 >= len(p.b) {
		return 0, errSyntax
	}
	c := p.b[p.i+1]
	p.i += 2
	switch c {
	case '"', '\\', '/':
		return rune(c), nil
	case 'b':
		return '\b', nil
	case 'f':
		return '\f', nil
	case 'n':
		return '\n', nil
	case 'r':
		return '\r', nil
	case 't':
		return '\t', nil
	case 'u':
	default:
		return 0, errSyntax
	}
	r, err := p.hex4()
	if err != nil {
		return 0, err
	}
	switch {
	case r == 0:
		return 0, errors.New("a string contains a NUL character (\\u0000)")
	case r >= 0xDC00 && r <= 0xDFFF:
		return 0, errors.New("a string has an unpaired UTF-16 surrogate escape")
	case r >= 0xD800 && r <= 0xDBFF:
		if p.i+1 >= len(p.b) || p.b[p.i] != '\\' || p.b[p.i+1] != 'u' {
			return 0, errors.New("a string has an unpaired UTF-16 surrogate escape")
		}
		p.i += 2
		lo, err := p.hex4()
		if err != nil {
			return 0, err
		}
		if lo < 0xDC00 || lo > 0xDFFF {
			return 0, errors.New("a string has an unpaired UTF-16 surrogate escape")
		}
		return 0x10000 + (r-0xD800)<<10 + (lo - 0xDC00), nil
	}
	return r, nil
}

func (p *sizer) hex4() (rune, error) {
	if p.i+4 > len(p.b) {
		return 0, errSyntax
	}
	v, err := strconv.ParseUint(string(p.b[p.i:p.i+4]), 16, 32)
	if err != nil {
		return 0, errSyntax
	}
	p.i += 4
	return rune(v), nil
}

func runeText(r rune) int {
	switch {
	case r == '"' || r == '\\' || r == '\b' || r == '\f' || r == '\n' || r == '\r' || r == '\t':
		return 2
	case r < 0x20:
		return 6
	}
	return utf8.RuneLen(r)
}

// number sizes a number literal as numeric prints it: the integer part without leading zeros (at least "0"), then
// the fraction to the literal's scale (fraction digits minus the exponent, at least 0), with a minus sign only when
// the value is not zero.
func (p *sizer) number() (int, error) {
	neg := p.b[p.i] == '-'
	if neg {
		p.i++
	}
	digits := func() string {
		s := p.i
		for p.i < len(p.b) && p.b[p.i] >= '0' && p.b[p.i] <= '9' {
			p.i++
		}
		return string(p.b[s:p.i])
	}
	ip := digits()
	if ip == "" || len(ip) > 1 && ip[0] == '0' {
		return 0, errSyntax
	}
	fp := ""
	if p.i < len(p.b) && p.b[p.i] == '.' {
		p.i++
		if fp = digits(); fp == "" {
			return 0, errSyntax
		}
	}
	exp := 0
	if p.i < len(p.b) && (p.b[p.i] == 'e' || p.b[p.i] == 'E') {
		p.i++
		sign := 1
		if p.i < len(p.b) && (p.b[p.i] == '+' || p.b[p.i] == '-') {
			if p.b[p.i] == '-' {
				sign = -1
			}
			p.i++
		}
		es := strings.TrimLeft(digits(), "0")
		if len(es) > len(strconv.Itoa(maxExponent)) {
			return 0, tooLongNumber()
		}
		e, err := strconv.Atoi("0" + es)
		if err != nil {
			return 0, errSyntax
		}
		if e > maxExponent {
			return 0, tooLongNumber()
		}
		exp = sign * e
	}
	scale := max(0, len(fp)-exp)
	sig := strings.TrimLeft(ip+fp, "0")
	n := 1 // the integer part is "0" when the value is below 1
	if sig != "" {
		n = max(1, len(sig)-len(fp)+exp)
		if neg {
			n++
		}
	}
	if scale > 0 {
		n += 1 + scale
	}
	if n > maxNumberText {
		return 0, tooLongNumber()
	}
	return n, nil
}

func tooLongNumber() error {
	return fmt.Errorf("a number is longer than %d characters in plain notation", maxNumberText)
}

// CheckContract refuses a gate requester's contract that lookup_trails cannot store: one with a NUL, an intent path
// over MaxIntentPathBytes or a stored size over MaxContractBytes. Every error wraps ErrInvalid and names no value.
func CheckContract(c contract.Contract) error {
	b, err := json.Marshal(c)
	if err != nil {
		return invalid("contract: %v", err)
	}
	n, err := StoredSize(b)
	if err != nil {
		if hasNUL(b) {
			return invalid("contract must not contain a NUL character (\\u0000)")
		}
		return invalid("contract: %v", err)
	}
	if n > MaxContractBytes {
		return invalid("contract is %d bytes as stored json, the limit is %d bytes", n, MaxContractBytes)
	}
	k, err := c.Key()
	if err != nil {
		return invalid("contract: %v", err)
	}
	if len(k.Path) > MaxIntentPathBytes {
		return invalid("contract intent path (object and verb) is %d bytes, the limit is %d bytes", len(k.Path),
			MaxIntentPathBytes)
	}
	return nil
}

// checkStoredVectors refuses prepared vectors (as json.Marshal encodes them, which is what the trail stores) that
// lookup_trails cannot store.
func checkStoredVectors(b []byte) error {
	n, err := StoredSize(b)
	if err != nil {
		if hasNUL(b) {
			return invalid("vectors must not contain a NUL character (\\u0000)")
		}
		return invalid("vectors: %v", err)
	}
	if n > MaxStoredVectorsBytes {
		return invalid("vectors are %d bytes as stored json (numbers in plain notation), the limit is %d bytes", n,
			MaxStoredVectorsBytes)
	}
	return nil
}
