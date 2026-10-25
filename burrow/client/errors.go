package client

import (
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// Sentinels for the documented error codes. An *Error matches the sentinel of its Code with errors.Is.
var (
	ErrInvalidRequest = errors.New("burrow: invalid_request")
	ErrUnauthorized   = errors.New("burrow: unauthorized")
	ErrNotFound       = errors.New("burrow: not_found")
	ErrConflict       = errors.New("burrow: conflict")
	ErrBusy           = errors.New("burrow: busy")
	ErrInternal       = errors.New("burrow: internal")
	ErrUpstream       = errors.New("burrow: upstream")
)

// ErrProtocol matches every *ProtocolError.
var ErrProtocol = errors.New("burrow: response does not match the api")

// ErrWaitCapped is returned by Wait when the cap passes before a terminal status (unknown outcome).
var ErrWaitCapped = errors.New("burrow: wait cap reached before a terminal status")

// maxMessageBytes caps Error.Message.
const maxMessageBytes = 2048

// maxRetryAfter caps a parsed Retry-After.
const (
	maxRetryAfterSeconds = 3600
	maxRetryAfter        = time.Hour
)

var reqIDRe = regexp.MustCompile(`^[0-9a-f]{16}$`)

// codeSentinels maps each documented code to its sentinel and the statuses api.md allows for it.
var codeSentinels = map[string]struct {
	sentinel error
	statuses []int
}{
	"invalid_request": {ErrInvalidRequest, []int{400, 405, 413, 415}},
	"unauthorized":    {ErrUnauthorized, []int{401}},
	"not_found":       {ErrNotFound, []int{404}},
	"conflict":        {ErrConflict, []int{409}},
	"busy":            {ErrBusy, []int{429}},
	"internal":        {ErrInternal, []int{500}},
	"upstream":        {ErrUpstream, []int{502}},
}

// Error is a non-2xx answer with a valid error envelope. Op is the route pattern ("POST /v1/store",
// "GET /v1/functions/{key}/{lang}"), never the key or a body. Message is the server's message, token redacted.
type Error struct {
	Op         string
	StatusCode int
	Code       string // invalid_request, unauthorized, not_found, conflict, busy, internal, upstream
	Message    string
	RequestID  string        // X-Request-Id; the server log line with the error class carries the same id
	RetryAfter time.Duration // from Retry-After on 429, else 0
}

// Error formats as "burrow: POST /v1/store: 409 conflict: <message> (request <id>)".
func (e *Error) Error() string {
	s := fmt.Sprintf("burrow: %s: %d %s", e.Op, e.StatusCode, e.Code)
	if e.Message != "" {
		s += ": " + e.Message
	}
	if e.RequestID != "" {
		s += " (request " + e.RequestID + ")"
	}
	return s
}

// Is reports whether target is the sentinel of e.Code.
func (e *Error) Is(target error) bool {
	c, ok := codeSentinels[e.Code]
	return ok && target == c.sentinel
}

// ProtocolError is a response that does not match docs/api.md: wrong status for the route, wrong content type,
// oversized, not one JSON value, unknown or missing field, failed validation, a redirect, or a non-envelope error body.
// Reason names a JSON path or a rule and never repeats response bytes.
type ProtocolError struct {
	Op         string
	StatusCode int
	RequestID  string
	Reason     string
}

// Error formats as "burrow: <op>: unexpected response (<status>): <reason> (request <id>)".
func (e *ProtocolError) Error() string {
	s := fmt.Sprintf("burrow: %s: unexpected response (%d): %s", e.Op, e.StatusCode, e.Reason)
	if e.RequestID != "" {
		s += " (request " + e.RequestID + ")"
	}
	return s
}

// Is reports whether target is ErrProtocol.
func (e *ProtocolError) Is(target error) bool { return target == ErrProtocol }

type envelope struct {
	Error struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

// decodeError turns a non-2xx response into an *Error when its body is a valid envelope whose code matches the
// status, and into a *ProtocolError otherwise. redact, when not nil, removes secrets from the server's message.
func decodeError(resp *http.Response, op string, redact func(string) string) error {
	b, reason := readBody(resp)
	if reason != "" {
		return protocol(resp, op, reason)
	}
	var env envelope
	if reason := decodeBytes(b, &env); reason != "" {
		return protocol(resp, op, reason)
	}
	c, ok := codeSentinels[env.Error.Code]
	if !ok {
		return protocol(resp, op, "error code is not documented")
	}
	found := false
	for _, s := range c.statuses {
		found = found || s == resp.StatusCode
	}
	if !found {
		return protocol(resp, op, "error code does not match the status")
	}
	msg := stripMessage(env.Error.Message) // first, so a token split by invisible characters is whole again
	if redact != nil {
		msg = redact(msg)
	}
	msg = capMessage(msg)
	if redact != nil {
		msg = redact(msg) // the cut can leave only a shortened token run, which this removes
	}
	e := &Error{
		Op: op, StatusCode: resp.StatusCode, Code: env.Error.Code,
		Message: msg, RequestID: requestID(resp),
	}
	if resp.StatusCode == http.StatusTooManyRequests {
		if n, err := strconv.ParseInt(strings.TrimSpace(resp.Header.Get("Retry-After")), 10, 64); err == nil && n > 0 {
			e.RetryAfter = min(time.Duration(min(n, maxRetryAfterSeconds))*time.Second, maxRetryAfter)
		}
	}
	return e
}

// stripMessage drops invalid UTF-8 and removes control and format (zero-width) characters other than newline and tab.
func stripMessage(s string) string {
	s = strings.ToValidUTF8(s, "")
	return strings.Map(func(r rune) rune {
		if (unicode.IsControl(r) && r != '\n' && r != '\t') || unicode.Is(unicode.Cf, r) {
			return -1
		}
		return r
	}, s)
}

// capMessage cuts s to maxMessageBytes on a rune boundary.
func capMessage(s string) string {
	if len(s) > maxMessageBytes {
		s = s[:maxMessageBytes]
		for !utf8.ValidString(s) {
			s = s[:len(s)-1]
		}
	}
	return s
}

// cleanMessage strips and caps s. Messages that may hold a secret go through token.scrub instead, which redacts
// between the two steps.
func cleanMessage(s string) string { return capMessage(stripMessage(s)) }
