package client

import (
	"fmt"
	"strings"
)

const redacted = "[redacted]"

// token holds the bearer token. Every fmt verb prints [redacted]; the value is read only when the Authorization
// header is built.
type token struct{ v string }

func (token) String() string   { return redacted }
func (token) GoString() string { return redacted }

// Format implements fmt.Formatter so that no verb can print the value.
func (token) Format(f fmt.State, verb rune) { fmt.Fprint(f, redacted) }

// redact replaces every occurrence of the token in s.
func (t token) redact(s string) string {
	if t.v == "" {
		return s
	}
	return strings.ReplaceAll(s, t.v, redacted)
}
