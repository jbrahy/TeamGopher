package client

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"unicode"
)

// squash removes control and format characters and lower-cases, to look for a token that was split or re-cased.
func squash(s string) string {
	return strings.ToLower(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return -1
		}
		return r
	}, s))
}

func mangled(tok string) []string {
	h := len(tok) / 2
	return []string{
		tok[:h] + "\x01" + tok[h:],
		tok[:h] + "\u200b" + tok[h:],
		tok[:h] + "\u00ad" + tok[h:],
		tok[:h] + "\ufeff" + tok[h:],
		strings.ToUpper(tok),
		tok[:5] + "\x00\x01\x02" + tok[5:20] + "\u200d" + tok[20:],
		"Bearer " + tok[:h] + "\u2060" + tok[h:],
	}
}

// longMangled puts the token across the 2048 byte cut, split by each class of invisible character.
func longMangled(tok string) []string {
	var out []string
	for _, sep := range []string{"\x01", "\u200b", "\u00ad", "\ufeff", "\x00\x01"} {
		for _, pad := range []int{2048 - len(tok) + 1, 2048 - len(tok), 2048 - len(tok) + 5, 2048 - 3, 2050} {
			out = append(out, strings.Repeat("x", pad)+tok[:1]+sep+tok[1:])
			out = append(out, strings.Repeat("x", pad)+strings.ToUpper(tok[:7])+sep+tok[7:])
		}
	}
	return out
}

func TestMangledEchoIsRedacted(t *testing.T) {
	var idx atomic.Int32
	var tok string
	c, tk, _ := newTest(t, func(w http.ResponseWriter, r *http.Request) {
		m := append(mangled(tok), longMangled(tok)...)[idx.Load()]
		b, _ := json.Marshal(map[string]any{"error": map[string]string{"code": "unauthorized", "message": "denied: " + m + " end"}})
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(401)
		w.Write(b)
	}, WithBackoff())
	tok = tk
	for i := range append(mangled(tok), longMangled(tok)...) {
		idx.Store(int32(i))
		_, err := c.Vectors(context.Background(), keyVal)
		var e *Error
		if !errors.As(err, &e) {
			t.Fatalf("case %d: %v", i, err)
		}
		for _, out := range []string{e.Message, err.Error(), fmt.Sprintf("%v", err), fmt.Sprintf("%+v", e), fmt.Sprintf("%#v", e)} {
			if strings.Contains(squash(out), strings.ToLower(tok[:12])) || strings.Contains(out, tok) {
				t.Errorf("case %d leaks the token (%d bytes)", i, len(out))
			}
		}
	}
	// the same through a transport error
	for i, m := range append(mangled(tok), longMangled(tok)...) {
		rt := roundTripFunc(func(r *http.Request) (*http.Response, error) { return nil, errors.New("dial: " + m) })
		c2, _ := New("http://127.0.0.1:1", tok, WithHTTPClient(&http.Client{Transport: rt}), WithBackoff())
		err := c2.Health(context.Background())
		if err == nil || strings.Contains(squash(err.Error()), strings.ToLower(tok[:12])) {
			t.Errorf("transport case %d leaks: %v", i, err)
		}
	}
}

func TestWrapperPrintDoesNotLeak(t *testing.T) {
	tok := randTok(t)
	c, err := New("http://127.0.0.1:1", tok)
	if err != nil {
		t.Fatal(err)
	}
	type wrapper struct{ inner Client }
	type wrapperP struct{ inner *Client }
	for _, v := range []any{wrapper{*c}, &wrapper{*c}, wrapperP{c}, []Client{*c}, map[string]Client{"a": *c}} {
		for _, f := range []string{"%v", "%+v", "%#v", "%s"} {
			if out := fmt.Sprintf(f, v); strings.Contains(out, tok) {
				t.Errorf("%s of %T leaks the token", f, v)
			}
		}
	}
}

func TestWithHTTPClientNil(t *testing.T) {
	c, err := New("http://127.0.0.1:1", strings.Repeat("a", 40), WithHTTPClient(nil))
	if err != nil || c == nil || c.hc == nil {
		t.Fatalf("nil client must be ignored: %v", err)
	}
	if tr, ok := c.hc.Transport.(*http.Transport); !ok || tr.Proxy != nil {
		t.Fatal("default transport expected")
	}
}

func TestSegmentsRefusedLocally(t *testing.T) {
	var hits atomic.Int32
	c, _, _ := newTest(t, func(w http.ResponseWriter, r *http.Request) { hits.Add(1) })
	ctx := context.Background()
	badKeys := []string{"", ".", "..", "a\x00b", "a\nb", "a\x7fb", "a\\b", "a\tb"}
	for _, k := range badKeys {
		for name, fn := range map[string]func() error{
			"GetFunction": func() error { _, e := c.GetFunction(ctx, k, "go"); return e },
			"Vectors":     func() error { _, e := c.Vectors(ctx, k); return e },
			"Confirm":     func() error { _, e := c.ConfirmVectors(ctx, k, h64a); return e },
		} {
			var ae *ArgumentError
			if err := fn(); !errors.As(err, &ae) || ae.Name != "key" {
				t.Errorf("%s key %q: %v", name, k, err)
			} else if strings.Contains(err.Error(), "a\\b") {
				t.Errorf("error repeats the value: %v", err)
			}
		}
	}
	for _, l := range []string{"", ".", "..", "a/../b", "a//b", "/a", "a/", "a\x00", "a\\b", "a/./b"} {
		var ae *ArgumentError
		if _, err := c.GetFunction(ctx, keyVal, l); !errors.As(err, &ae) || ae.Name != "lang" {
			t.Errorf("lang %q: %v", l, err)
		}
	}
	long := strings.Repeat("a", 1025)
	for _, k := range []string{long} {
		if _, err := c.Vectors(ctx, k); !errors.As(err, new(*ArgumentError)) {
			t.Errorf("long key: %v", err)
		}
	}
	if _, err := c.GetFunction(ctx, keyVal, long); !errors.As(err, new(*ArgumentError)) {
		t.Errorf("long lang: %v", err)
	}
	for _, id := range []string{"", ".", "..", "a\x00", "a\nb", long} {
		var ae *ArgumentError
		if _, err := c.BuildStatus(ctx, id); !errors.As(err, &ae) || ae.Name != "id" {
			t.Errorf("id %q: %v", id, err)
		}
	}
	if hits.Load() != 0 {
		t.Fatal("a request was sent")
	}
	// values that are odd but encodable still go out
	c2, _, _ := newTest(t, func(w http.ResponseWriter, r *http.Request) { hits.Add(1); writeJSON(w, 404, env("not_found", "no")) })
	c2.GetFunction(ctx, "a b/c?d#e%f@g", "x/y")
	c2.BuildStatus(ctx, "a b%?")
	if hits.Load() != 2 {
		t.Fatalf("encodable values refused: %d", hits.Load())
	}
}

func TestTransportErrorClassification(t *testing.T) {
	retried := map[string]error{
		"refused":        &net.OpError{Op: "dial", Err: syscall.ECONNREFUSED},
		"reset":          &net.OpError{Op: "read", Err: syscall.ECONNRESET},
		"eof":            io.EOF,
		"unexpected eof": io.ErrUnexpectedEOF,
		"plain":          errors.New("boom"),
		"dns":            &net.DNSError{Err: "no such host", Name: "x", IsNotFound: true},
	}
	permanent := map[string]error{
		"unknown authority": x509.UnknownAuthorityError{},
		"cert invalid":      x509.CertificateInvalidError{Reason: x509.Expired},
		"hostname":          x509.HostnameError{Certificate: &x509.Certificate{}, Host: "x"},
		"http to https":     errors.New("http: server gave HTTP response to HTTPS client"),
		"unsupported":       errors.New(`unsupported protocol scheme "ftp"`),
		"tls verify":        errors.New("tls: failed to verify certificate: x509: certificate signed by unknown authority"),
		"tls bad cert":      errors.New("remote error: tls: bad certificate"),
		"tls handshake":     errors.New("remote error: tls: handshake failure"),
		"tls version":       errors.New("tls: protocol version not supported"),
		"addr":              &net.AddrError{Err: "missing port in address", Addr: "x"},
		"invalid addr":      net.InvalidAddrError("bad"),
		"unknown network":   net.UnknownNetworkError("x"),
	}
	run := func(name string, cause error) int32 {
		var n atomic.Int32
		rt := roundTripFunc(func(r *http.Request) (*http.Response, error) { n.Add(1); return nil, cause })
		sl := &sleeps{}
		c, _ := New("http://127.0.0.1:1", strings.Repeat("a", 40), WithHTTPClient(&http.Client{Transport: rt}), withSleep(sl.fn))
		if err := c.Health(context.Background()); err == nil {
			t.Errorf("%s: no error", name)
		}
		return n.Load()
	}
	for name, cause := range retried {
		if got := run(name, cause); got != 4 {
			t.Errorf("%s: %d tries, want 4", name, got)
		}
	}
	for name, cause := range permanent {
		if got := run(name, cause); got != 1 {
			t.Errorf("%s: %d tries, want 1", name, got)
		}
	}
}

func TestRealTLSAndSchemeMismatchNotRetried(t *testing.T) {
	var n atomic.Int32
	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { n.Add(1) }))
	defer plain.Close()
	sl := &sleeps{}
	c, err := New("https://"+strings.TrimPrefix(plain.URL, "http://"), strings.Repeat("a", 40), withSleep(sl.fn))
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Health(context.Background()); err == nil || len(sl.list()) != 0 {
		t.Fatalf("https to a plain server: %v sleeps %v", err, sl.list())
	}
	var m atomic.Int32
	tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { m.Add(1) }))
	defer tlsSrv.Close()
	sl2 := &sleeps{}
	c2, _ := New(tlsSrv.URL, strings.Repeat("a", 40), withSleep(sl2.fn))
	if err := c2.Health(context.Background()); err == nil || len(sl2.list()) != 0 || m.Load() != 0 {
		t.Fatalf("unknown authority: %v sleeps %v requests %d", err, sl2.list(), m.Load())
	}
}

func TestRedactRemovesTruncatedTokenTail(t *testing.T) {
	tk := newToken("abcdef0123456789abcdef0123456789abcdef01")
	if got := tk.redact("x ABCDEF0123456789ABCDEF"); got != "x [redacted]" {
		t.Errorf("tail prefix: %q", got)
	}
	if got := tk.redact("x abcdef0"); got != "x abcdef0" {
		t.Errorf("a 7 byte tail is too short to be treated as the token: %q", got)
	}
	if got := tk.redact("abcdef0123456789abcdef0123456789abcdef0 more"); got != "abcdef0123456789abcdef0123456789abcdef0 more" {
		t.Errorf("a prefix in the middle stays: %q", got)
	}
	if got := tk.scrub(strings.Repeat("x", 2040) + "abcdef0123​456789abcdef0123456789abcdef01"); strings.Contains(got, "abcdef01") {
		t.Errorf("scrub leaves a token run: %d bytes", len(got))
	}
}
