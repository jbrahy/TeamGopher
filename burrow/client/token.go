package client

import (
	"fmt"
	"regexp"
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

// redact replaces every occurrence of the token in s, ignoring case. Callers that print server or transport text
// use scrub, which also catches a token that was split by control or invisible characters.
func (t token) redact(s string) string {
	v := t.value()
	if v == "" {
		return s
	}
	return regexp.MustCompile("(?i)"+regexp.QuoteMeta(v)).ReplaceAllLiteralString(s, redacted)
}

// scrub redacts, removes control and invisible characters (which can reassemble a split token), redacts again and
// caps the length.
func (t token) scrub(s string) string {
	return t.redact(cleanMessage(t.redact(s)))
}
