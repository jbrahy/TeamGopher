package client

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

func errResp(status int, body string) *http.Response {
	r := jsonResp(body)
	r.StatusCode = status
	return r
}

func env(code, msg string) string {
	return fmt.Sprintf(`{"error":{"code":%q,"message":%q}}`, code, msg)
}

func TestEnvelopeStrict(t *testing.T) {
	cases := []struct {
		name string
		resp *http.Response
	}{
		{"unknown code", errResp(400, env("weird", "m"))},
		{"code and status mismatch", errResp(404, env("conflict", "m"))},
		{"401 as not_found", errResp(401, env("not_found", "m"))},
		{"extra field", errResp(400, `{"error":{"code":"invalid_request","message":"m","extra":1}}`)},
		{"extra top field", errResp(400, `{"error":{"code":"invalid_request","message":"m"},"x":1}`)},
		{"missing message", errResp(400, `{"error":{"code":"invalid_request"}}`)},
		{"missing code", errResp(400, `{"error":{"message":"m"}}`)},
		{"missing error", errResp(400, `{}`)},
		{"not json", errResp(500, "<html>boom</html>")},
		{"wrong content type", func() *http.Response { r := resp("text/html", env("internal", "m")); r.StatusCode = 500; return r }()},
		{"empty body", errResp(502, "")},
		{"trailing", errResp(400, env("invalid_request", "m")+"{}")},
		{"redirect with envelope", errResp(307, env("invalid_request", "m"))},
	}
	for _, c := range cases {
		err := decodeError(c.resp, "POST /v1/store", nil)
		if !errors.Is(err, ErrProtocol) {
			t.Errorf("%s: %v", c.name, err)
		}
		var pe *ProtocolError
		if !errors.As(err, &pe) {
			t.Errorf("%s: not a ProtocolError", c.name)
		}
	}
}

func TestEnvelopeStatusTable(t *testing.T) {
	for status, code := range map[int]string{400: "invalid_request", 405: "invalid_request", 413: "invalid_request",
		415: "invalid_request", 401: "unauthorized", 404: "not_found", 409: "conflict", 429: "busy", 500: "internal", 502: "upstream"} {
		err := decodeError(errResp(status, env(code, "m")), "GET /x", nil)
		var e *Error
		if !errors.As(err, &e) || e.Code != code || e.StatusCode != status {
			t.Errorf("%d %s: %v", status, code, err)
		}
	}
}

func TestErrorIsSentinels(t *testing.T) {
	sentinels := map[string]error{"invalid_request": ErrInvalidRequest, "unauthorized": ErrUnauthorized, "not_found": ErrNotFound,
		"conflict": ErrConflict, "busy": ErrBusy, "internal": ErrInternal, "upstream": ErrUpstream}
	status := map[string]int{"invalid_request": 400, "unauthorized": 401, "not_found": 404, "conflict": 409, "busy": 429, "internal": 500, "upstream": 502}
	for code, want := range sentinels {
		err := decodeError(errResp(status[code], env(code, "m")), "GET /x", nil)
		wrapped := fmt.Errorf("lookup failed: %w", err)
		for c2, s := range sentinels {
			if got := errors.Is(wrapped, s); got != (c2 == code) {
				t.Errorf("code %s vs sentinel %s: %v", code, c2, got)
			}
		}
		if !errors.Is(wrapped, want) {
			t.Errorf("%s: own sentinel missing", code)
		}
		if errors.Is(wrapped, ErrProtocol) {
			t.Errorf("%s: matches ErrProtocol", code)
		}
		var e *Error
		if !errors.As(wrapped, &e) || e.Code != code {
			t.Errorf("%s: errors.As failed", code)
		}
	}
	pe := fmt.Errorf("x: %w", &ProtocolError{Op: "GET /x"})
	if !errors.Is(pe, ErrProtocol) || errors.Is(pe, ErrBusy) {
		t.Error("protocol error sentinel")
	}
	if (&Error{Code: "bogus"}).Is(ErrBusy) {
		t.Error("unknown code matches a sentinel")
	}
}

func TestErrorString(t *testing.T) {
	e := &Error{Op: "POST /v1/store", StatusCode: 409, Code: "conflict", Message: "vectors differ", RequestID: "abc"}
	if got, want := e.Error(), "burrow: POST /v1/store: 409 conflict: vectors differ (request abc)"; got != want {
		t.Errorf("got %q want %q", got, want)
	}
	r := errResp(400, `{"error":{"code":"invalid_request","message":"a\u0000b\u001b[31mc\nd\te\u007f"}}`)
	r.Header.Set("X-Request-Id", "00112233aabbccdd")
	err := decodeError(r, "POST /v1/lookup", nil)
	if got, want := err.Error(), "burrow: POST /v1/lookup: 400 invalid_request: ab[31mc\nd\te (request 00112233aabbccdd)"; got != want {
		t.Errorf("got %q want %q", got, want)
	}
	long := strings.Repeat("x", 3000)
	err = decodeError(errResp(500, env("internal", long)), "GET /x", nil)
	var le *Error
	if !errors.As(err, &le) || len(le.Message) != 2048 {
		t.Errorf("cap: %v", len(le.Message))
	}
	// the cap never splits a rune
	multi := strings.Repeat("é", 1500)
	err = decodeError(errResp(500, env("internal", multi)), "GET /x", nil)
	errors.As(err, &le)
	if len(le.Message) != 2048 || strings.ContainsRune(le.Message, '�') {
		t.Errorf("rune cap: %d", len(le.Message))
	}
}

func TestErrorRedactsAndRetryAfter(t *testing.T) {
	r := errResp(429, env("busy", "token SECRET-TOKEN rejected"))
	r.Header.Set("Retry-After", "7")
	err := decodeError(r, "POST /v1/build", func(s string) string { return strings.ReplaceAll(s, "SECRET-TOKEN", "[redacted]") })
	var e *Error
	if !errors.As(err, &e) || e.RetryAfter != 7*time.Second || strings.Contains(e.Error(), "SECRET") {
		t.Errorf("got %v", err)
	}
	// Retry-After is only read on 429
	r = errResp(502, env("upstream", "m"))
	r.Header.Set("Retry-After", "7")
	errors.As(decodeError(r, "GET /x", nil), &e)
	if e.RetryAfter != 0 {
		t.Error("retry-after read on 502")
	}
	for _, v := range []string{"", "abc", "-3", "Wed, 21 Oct 2026 07:28:00 GMT"} {
		r = errResp(429, env("busy", "m"))
		r.Header.Set("Retry-After", v)
		errors.As(decodeError(r, "GET /x", nil), &e)
		if e.RetryAfter != 0 {
			t.Errorf("retry-after %q gave %v", v, e.RetryAfter)
		}
	}
}

func TestEnvelopeOversizeAndClose(t *testing.T) {
	r := errResp(500, "")
	r.Body = io.NopCloser(strings.NewReader(strings.Repeat("a", maxResponseBytes+1)))
	if err := decodeError(r, "GET /x", nil); !errors.Is(err, ErrProtocol) {
		t.Errorf("oversize envelope: %v", err)
	}
}
