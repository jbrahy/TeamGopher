package client

import (
	"fmt"
	"regexp"
	"strings"
)

const redacted = "[redacted]"

// token holds the bearer token. Every fmt verb prints [redacted]; the value is read only when the Authorization
// header is built.
//
// The value sits in a closure, not a field, because fmt prints unexported fields of nested structs (and the
// operand of a bad verb) by reflection without calling Format, and a closure prints as an address.
type token struct{ get func() string }

func newToken(s string) *token { return &token{get: func() string { return s }} }

// value returns the secret; it is read only to build the Authorization header and to redact.
func (t token) value() string {
	if t.get == nil {
		return ""
	}
	return t.get()
}

func (token) String() string   { return redacted }
func (token) GoString() string { return redacted }

// Format implements fmt.Formatter so that no verb can print the value.
func (token) Format(f fmt.State, verb rune) { fmt.Fprint(f, redacted) }

// minTailPrefix is the shortest token prefix removed from the end of a string (a truncation can leave one).
const minTailPrefix = 8

// redact replaces every occurrence of the token in s, ignoring case, and a prefix of the token of at least 8
// bytes at the very end of s (what a length cut leaves of a token it split).
func (t token) redact(s string) string {
	v := t.value()
	if v == "" {
		return s
	}
	s = regexp.MustCompile("(?i)"+regexp.QuoteMeta(v)).ReplaceAllLiteralString(s, redacted)
	for k := len(v) - 1; k >= minTailPrefix; k-- {
		if len(s) >= k && strings.EqualFold(s[len(s)-k:], v[:k]) {
			return s[:len(s)-k] + redacted
		}
	}
	return s
}

// scrub strips control and invisible characters first (they can hide a token by splitting it), redacts, cuts to the
// message cap on a rune boundary, and redacts once more.
func (t token) scrub(s string) string {
	return t.redact(capMessage(t.redact(stripMessage(s))))
}
