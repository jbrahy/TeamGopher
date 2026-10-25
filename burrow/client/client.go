package client

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

const (
	minTokenBytes = 32
	maxTokenBytes = 4096
	maxRetryWait  = 60 * time.Second
)

// timeouts are the per-attempt limits applied on top of the caller's context.
type timeouts struct{ lookup, store, other, health time.Duration }

var defaultTimeouts = timeouts{lookup: 7 * time.Minute, store: 7 * time.Minute, other: time.Minute, health: 10 * time.Second}

// Client calls one Burrow service. It is safe for concurrent use.
type Client struct {
	base         *url.URL
	tok          *token
	hc           *http.Client
	backoff      []time.Duration
	pollInterval time.Duration
	waitCap      time.Duration
	timeouts     timeouts
	sleep        func(ctx context.Context, d time.Duration) error
	now          func() time.Time // the clock Wait measures its cap with
}

// Option configures a Client.
type Option func(*Client)

// WithHTTPClient makes the client use hc's Transport, Jar and Timeout. hc is copied, not modified, and its
// CheckRedirect is always replaced so that no redirect is followed. Use it to inject a transport (for example
// with TLS settings); the default transport has no proxy. A nil hc is ignored and the default client is used.
func WithHTTPClient(hc *http.Client) Option {
	return func(c *Client) {
		if hc == nil {
			return
		}
		cp := *hc
		c.hc = &cp
	}
}

// WithBackoff sets the delays between retries; WithBackoff() with no values disables retries.
func WithBackoff(d ...time.Duration) Option {
	return func(c *Client) { c.backoff = append([]time.Duration(nil), d...) }
}

// WithPolling sets how often Wait polls and how long it waits before giving up (defaults 10 s and 185 minutes).
func WithPolling(interval, limit time.Duration) Option {
	return func(c *Client) { c.pollInterval, c.waitCap = interval, limit }
}

// New returns a client for baseURL (scheme and host, optional port, no path other than "/", no query, fragment or
// userinfo). Plain http is accepted only for a loopback host: an IP in 127.0.0.0/8 or ::1, or the name "localhost",
// which is loopback by name only, so the hosts file decides where it points. token must be 32 to 4096 printable
// ASCII bytes. No error from New contains the token or the URL.
//
// Timeouts apply per attempt, on top of the caller's context and only when earlier than its deadline: 7 minutes for
// Lookup and Store, 60 seconds for the other calls, 10 seconds for Health. A retried call can therefore take
// several attempts. With the default backoff (5 s, 15 s, 45 s) and no caller deadline the worst case is about
// 29 minutes for Lookup (4 x 7 minutes + 65 s of waits; up to 31 if the server answers 429 with Retry-After of
// 60 s each time) and about 5 minutes for the other retried calls; Store is never retried (7 minutes). Pass a
// context with a deadline to bound a call tighter. A timeout is not retried.
func New(baseURL, token string, opts ...Option) (*Client, error) {
	base, err := parseBase(baseURL)
	if err != nil {
		return nil, err
	}
	if err := checkToken(token); err != nil {
		return nil, err
	}
	c := &Client{
		base: base, tok: newToken(token),
		backoff:      []time.Duration{5 * time.Second, 15 * time.Second, 45 * time.Second},
		pollInterval: 10 * time.Second, waitCap: 185 * time.Minute,
		timeouts: defaultTimeouts, sleep: sleepCtx, now: time.Now,
	}
	for _, o := range opts {
		o(c)
	}
	if c.hc == nil {
		tr := http.DefaultTransport.(*http.Transport).Clone()
		tr.Proxy = nil
		c.hc = &http.Client{Transport: tr}
	}
	c.hc.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return c, nil
}

// NewFromTokenFile reads the token with ReadTokenFile and calls New.
func NewFromTokenFile(baseURL, path string, opts ...Option) (*Client, error) {
	tok, err := ReadTokenFile(path)
	if err != nil {
		return nil, err
	}
	return New(baseURL, tok, opts...)
}

// ReadTokenFile reads a token file: a regular file (not a symlink), not readable or writable by others
// (mode & 0o006 == 0), at most 4096 bytes, one trailing newline trimmed, then the New rules. Its errors name the
// path and the rule, never the content.
func ReadTokenFile(path string) (string, error) {
	fail := func(rule string) (string, error) { return "", fmt.Errorf("burrow: token file %s: %s", path, rule) }
	li, err := os.Lstat(path)
	if err != nil {
		return fail("cannot be inspected: " + errReason(err))
	}
	if li.Mode()&os.ModeSymlink != 0 {
		return fail("is a symlink")
	}
	if !li.Mode().IsRegular() {
		return fail("is not a regular file")
	}
	if li.Mode().Perm()&0o006 != 0 {
		return fail("is readable or writable by others")
	}
	f, err := os.Open(path)
	if err != nil {
		return fail("cannot be opened: " + errReason(err))
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || !os.SameFile(li, fi) {
		return fail("changed while it was opened")
	}
	b, err := io.ReadAll(io.LimitReader(f, maxTokenBytes+2))
	if err != nil {
		return fail("cannot be read")
	}
	if len(b) > maxTokenBytes+1 {
		return fail("is larger than 4096 bytes")
	}
	s := strings.TrimSuffix(string(b), "\n")
	if err := checkToken(s); err != nil {
		return fail(strings.TrimPrefix(err.Error(), "burrow: "))
	}
	return s, nil
}

// errReason returns the operating system's reason without the path.
func errReason(err error) string {
	var pe *os.PathError
	if errors.As(err, &pe) {
		return pe.Err.Error()
	}
	return "error"
}

func checkToken(s string) error {
	if len(s) < minTokenBytes || len(s) > maxTokenBytes {
		return errors.New("burrow: token must be 32 to 4096 bytes")
	}
	for i := 0; i < len(s); i++ {
		if s[i] < 0x21 || s[i] > 0x7e {
			return errors.New("burrow: token must be printable ASCII without spaces")
		}
	}
	return nil
}

func parseBase(s string) (*url.URL, error) {
	u, err := url.Parse(s)
	if err != nil {
		return nil, errors.New("burrow: base url is not a valid url")
	}
	switch {
	case u.Scheme != "http" && u.Scheme != "https":
		return nil, errors.New("burrow: base url scheme must be http or https")
	case u.Hostname() == "" || u.Opaque != "":
		return nil, errors.New("burrow: base url needs a host")
	case u.User != nil:
		return nil, errors.New("burrow: base url must not carry credentials")
	case u.Path != "" && u.Path != "/", u.RawQuery != "", u.ForceQuery, u.Fragment != "", u.RawFragment != "":
		return nil, errors.New("burrow: base url must be scheme, host and optional port only")
	}
	if u.Scheme == "http" && !isLoopback(u.Hostname()) {
		return nil, errors.New("burrow: plain http is allowed only for a loopback host; use https")
	}
	return &url.URL{Scheme: u.Scheme, Host: u.Host}, nil
}

func isLoopback(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// Format prints the client without its token under every verb.
func (c Client) Format(f fmt.State, verb rune) {
	fmt.Fprintf(f, "burrow client for %s", c.base)
}

// String describes the client without its token.
func (c Client) String() string { return fmt.Sprintf("burrow client for %s", c.base) }

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// transportError is a failure to get any response. Its text names the route and the cause, never the URL, the
// key or the token.
type transportError struct {
	op        string
	msg       string
	permanent bool // retrying cannot help: certificate, scheme or address errors
}

func (e *transportError) Error() string { return "burrow: " + e.op + ": request failed: " + e.msg }

// do sends one request, retrying when retry is set, and decodes the answer into out. path is the decoded path and
// rawPath its encoding (empty when path needs none). The Authorization header is omitted for /healthz.
func (c *Client) do(ctx context.Context, op, method, path, rawPath string, body any, timeout time.Duration, retry bool, okStatus []int, out validator) (int, error) {
	var payload []byte
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return 0, fmt.Errorf("burrow: %s: request cannot be encoded", op)
		}
		payload = b
	}
	u := *c.base
	u.Path, u.RawPath = path, rawPath
	target := u.String()
	for attempt := 0; ; attempt++ {
		status, err := c.once(ctx, op, method, target, path != "/healthz", payload, timeout, okStatus, out)
		if err == nil || !retry || attempt >= len(c.backoff) {
			return status, err
		}
		wait, again := c.retryWait(err, attempt)
		if !again {
			return status, err
		}
		if serr := c.sleep(ctx, wait); serr != nil {
			return status, fmt.Errorf("burrow: %s: %w", op, ctxErr(ctx, serr))
		}
	}
}

func ctxErr(ctx context.Context, fallback error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return fallback
}

// retryWait decides whether err is worth another try and how long to wait: 429 waits the larger of Retry-After
// and the next backoff step (at most 60 s), 502 and transport errors wait the next step.
func (c *Client) retryWait(err error, attempt int) (time.Duration, bool) {
	step := c.backoff[attempt]
	var e *Error
	if errors.As(err, &e) {
		switch e.StatusCode {
		case http.StatusTooManyRequests:
			return min(max(e.RetryAfter, step), maxRetryWait), true
		case http.StatusBadGateway:
			return step, true
		}
		return 0, false
	}
	var te *transportError
	if errors.As(err, &te) && !te.permanent {
		return step, true
	}
	return 0, false
}

// once makes one attempt under its own timeout (only when earlier than the caller's deadline).
func (c *Client) once(ctx context.Context, op, method, target string, auth bool, payload []byte, timeout time.Duration, okStatus []int, out validator) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, fmt.Errorf("burrow: %s: %w", op, err)
	}
	actx := ctx
	if dl, ok := ctx.Deadline(); !ok || time.Until(dl) > timeout {
		var cancel context.CancelFunc
		actx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	var rd io.Reader
	if payload != nil {
		rd = bytes.NewReader(payload)
	}
	req, err := http.NewRequestWithContext(actx, method, target, rd)
	if err != nil {
		return 0, fmt.Errorf("burrow: %s: request cannot be built", op)
	}
	req.Header.Set("Accept", "application/json")
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if auth {
		req.Header.Set("Authorization", "Bearer "+c.tok.value())
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return 0, c.failure(ctx, actx, op, err)
	}
	status := resp.StatusCode
	switch {
	case isOK(status, okStatus):
		err = decodeStrict(resp, op, out)
	case status >= 400 && status < 600:
		err = decodeError(resp, op, c.tok.redact)
	default:
		drain(resp)
		reason := "status is not documented for this route"
		if status >= 300 && status < 400 {
			reason = "redirect refused"
		}
		err = protocol(resp, op, reason)
	}
	if err != nil {
		if cerr := actx.Err(); cerr != nil {
			var pe *ProtocolError
			if errors.As(err, &pe) {
				return status, c.failure(ctx, actx, op, cerr)
			}
		}
		return status, err
	}
	return status, nil
}

// failure turns a transport error into a context error when a context ended, else into a *transportError.
func (c *Client) failure(ctx, actx context.Context, op string, err error) error {
	if cerr := ctx.Err(); cerr != nil {
		return fmt.Errorf("burrow: %s: %w", op, cerr)
	}
	if errors.Is(actx.Err(), context.DeadlineExceeded) {
		return fmt.Errorf("burrow: %s: per-call timeout: %w", op, context.DeadlineExceeded)
	}
	var ue *url.Error
	if errors.As(err, &ue) {
		err = ue.Err
	}
	return &transportError{op: op, msg: c.tok.scrub(err.Error()), permanent: isPermanent(err)}
}

// isPermanent reports transport errors that a retry cannot fix: certificate and TLS record errors, an http/https
// mismatch, an unsupported scheme and malformed addresses. Connection refused, reset, EOF and timeouts are not.
func isPermanent(err error) bool {
	var (
		unknown  x509.UnknownAuthorityError
		invalid  x509.CertificateInvalidError
		hostname x509.HostnameError
		verify   *tls.CertificateVerificationError
		record   tls.RecordHeaderError
		addr     *net.AddrError
		badAddr  net.InvalidAddrError
		badNet   net.UnknownNetworkError
		parse    *net.ParseError
	)
	if errors.As(err, &unknown) || errors.As(err, &invalid) || errors.As(err, &hostname) || errors.As(err, &verify) ||
		errors.As(err, &record) || errors.As(err, &addr) || errors.As(err, &badAddr) || errors.As(err, &badNet) ||
		errors.As(err, &parse) {
		return true
	}
	m := err.Error()
	for _, frag := range []string{
		"server gave HTTP response to HTTPS client", "unsupported protocol scheme",
		"x509:", "certificate", "handshake failure", "protocol version", "unknown ca", "no application protocol",
		"first record does not look like a TLS handshake",
	} {
		if strings.Contains(m, frag) {
			return true
		}
	}
	return false // other tls errors (bad record MAC, EOF, reset) are transient
}

func isOK(status int, ok []int) bool {
	for _, s := range ok {
		if s == status {
			return true
		}
	}
	return false
}

func drain(resp *http.Response) {
	io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
	resp.Body.Close()
}
