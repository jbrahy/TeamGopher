package client

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/TeamGopher/burrow/contract"
	"github.com/TeamGopher/burrow/vector"
)

func randTok(t *testing.T) string {
	t.Helper()
	b := make([]byte, 20)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(b)
}

func fixtureDoc(name string) string {
	for _, f := range fixtures {
		if f.name == name {
			return f.doc
		}
	}
	panic("no fixture " + name)
}

func withSleep(fn func(context.Context, time.Duration) error) Option {
	return func(c *Client) { c.sleep = fn }
}

func withTimeouts(to timeouts) Option { return func(c *Client) { c.timeouts = to } }

// sleeps records the requested waits without waiting.
type sleeps struct {
	mu sync.Mutex
	d  []time.Duration
}

func (s *sleeps) fn(ctx context.Context, d time.Duration) error {
	s.mu.Lock()
	s.d = append(s.d, d)
	s.mu.Unlock()
	return ctx.Err()
}

func (s *sleeps) list() []time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]time.Duration(nil), s.d...)
}

func writeJSON(w http.ResponseWriter, status int, body string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	io.WriteString(w, body)
}

// newTest starts a loopback server running h and returns a client for it, its token and the recorded sleeps.
func newTest(t *testing.T, h http.HandlerFunc, opts ...Option) (*Client, string, *sleeps) {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	tok := randTok(t)
	sl := &sleeps{}
	c, err := New(srv.URL, tok, append([]Option{withSleep(sl.fn)}, opts...)...)
	if err != nil {
		t.Fatal(err)
	}
	return c, tok, sl
}

var testContract = contract.Contract{Verb: "parse", Object: "url", Inputs: []contract.Param{{Name: "s", Type: "string"}}, Outputs: []string{"string"}}

// call is one client method with a valid argument set, the fixture the server answers it with and its rules.
type call struct {
	name    string
	fixture string
	run     func(*Client) error
	retry   bool
	accepts []int
}

func calls() []call {
	ctx := context.Background()
	suite := vector.Suite{{Name: "n", Category: "happy", Input: nil}}
	return []call{
		{"Health", `{"status":"ok"}`, func(c *Client) error { return c.Health(ctx) }, true, []int{200}},
		{"Lookup", fixtureDoc("LookupResult"), func(c *Client) error { _, e := c.Lookup(ctx, testContract, ""); return e }, true, []int{200}},
		{"LookupWithVectors", fixtureDoc("GateResult"), func(c *Client) error {
			_, e := c.LookupWithVectors(ctx, LookupRequest{Contract: wordsContract, Vectors: wordsVectors()})
			return e
		}, true, []int{200}},
		{"Store", fixtureDoc("StoreResult"), func(c *Client) error {
			_, e := c.Store(ctx, StoreRequest{Contract: testContract, Vectors: suite, Body: "package main"})
			return e
		}, false, []int{200}},
		{"GetFunction", fixtureDoc("FunctionResult"), func(c *Client) error { _, e := c.GetFunction(ctx, keyVal, "go"); return e }, true, []int{200}},
		{"Vectors", fixtureDoc("VectorsResult"), func(c *Client) error { _, e := c.Vectors(ctx, keyVal); return e }, true, []int{200}},
		{"ConfirmVectors", fixtureDoc("ConfirmResult"), func(c *Client) error { _, e := c.ConfirmVectors(ctx, keyVal, h64a); return e }, true, []int{200}},
		{"Build", fixtureDoc("BuildStart"), func(c *Client) error { _, e := c.Build(ctx, keyVal, "python"); return e }, true, []int{200, 202}},
		{"Generate", fixtureDoc("GenerateStart"), func(c *Client) error {
			_, e := c.Generate(ctx, GenerateRequest{Contract: testContract})
			return e
		}, true, []int{200, 202}},
		{"BuildStatus", fixtureDoc("BuildStatus"), func(c *Client) error { _, e := c.BuildStatus(ctx, id32v); return e }, true, []int{200}},
	}
}

func TestNewRejectsURLs(t *testing.T) {
	tok := strings.Repeat("a", 40)
	bad := []string{
		"http://10.20.1.202:8085", "http://example.com", "ftp://127.0.0.1", "http://u:p@127.0.0.1",
		"https://u:p@example.com", "http://127.0.0.1:8085/api", "http://127.0.0.1:8085?x=1", "http://127.0.0.1:8085#f",
		"http://127.0.0.1:8085?", "", "127.0.0.1:8085", "http://", "http://[::1", "http://localhost.example.com",
		"http://0.0.0.0:8085",
	}
	for _, u := range bad {
		c, err := New(u, tok)
		if err == nil || c != nil {
			t.Errorf("New(%q) accepted", u)
		}
		if err != nil && (strings.Contains(err.Error(), tok) || strings.Contains(err.Error(), "p@")) {
			t.Errorf("New(%q) error leaks input: %v", u, err)
		}
	}
	for _, u := range []string{"http://127.0.0.1:8085", "http://[::1]:8085", "http://localhost:8085", "https://example.com", "http://127.0.0.1:8085/", "http://127.1.2.3"} {
		if _, err := New(u, tok); err != nil {
			t.Errorf("New(%q): %v", u, err)
		}
	}
}

func TestNewRejectsTokens(t *testing.T) {
	for name, tok := range map[string]string{
		"empty": "", "31 bytes": strings.Repeat("a", 31), "4097 bytes": strings.Repeat("a", 4097),
		"space": strings.Repeat("a", 20) + " " + strings.Repeat("a", 20), "newline": strings.Repeat("a", 40) + "\n",
		"control": strings.Repeat("a", 20) + "\x01" + strings.Repeat("a", 20), "high byte": strings.Repeat("a", 40) + "\xc3\xa9",
		"del": strings.Repeat("a", 40) + "\x7f",
	} {
		_, err := New("http://127.0.0.1:1", tok)
		if err == nil {
			t.Errorf("%s accepted", name)
		} else if tok != "" && strings.Contains(err.Error(), tok) {
			t.Errorf("%s: error contains the token", name)
		}
	}
	for _, tok := range []string{strings.Repeat("a", 32), strings.Repeat("a", 4096), "!" + strings.Repeat("~", 40)} {
		if _, err := New("http://127.0.0.1:1", tok); err != nil {
			t.Errorf("len %d rejected: %v", len(tok), err)
		}
	}
}

func TestDefaults(t *testing.T) {
	c, err := New("http://127.0.0.1:1", strings.Repeat("a", 40))
	if err != nil {
		t.Fatal(err)
	}
	want := timeouts{lookup: 7 * time.Minute, store: 7 * time.Minute, other: time.Minute, health: 10 * time.Second}
	if c.timeouts != want {
		t.Errorf("timeouts %+v", c.timeouts)
	}
	if fmt.Sprint(c.backoff) != "[5s 15s 45s]" || c.pollInterval != 10*time.Second || c.waitCap != 185*time.Minute {
		t.Errorf("defaults %v %v %v", c.backoff, c.pollInterval, c.waitCap)
	}
	c, _ = New("http://127.0.0.1:1", strings.Repeat("a", 40), WithBackoff(), WithPolling(time.Second, time.Hour))
	if len(c.backoff) != 0 || c.pollInterval != time.Second || c.waitCap != time.Hour {
		t.Errorf("options %v %v %v", c.backoff, c.pollInterval, c.waitCap)
	}
}

func TestAuthorizationHeader(t *testing.T) {
	var mu sync.Mutex
	seen := map[string][]string{}
	c, tok, _ := newTest(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen[r.URL.Path] = r.Header.Values("Authorization")
		mu.Unlock()
		switch {
		case r.URL.Path == "/healthz":
			writeJSON(w, 200, `{"status":"ok"}`)
		default:
			writeJSON(w, 404, env("not_found", "no"))
		}
	})
	for _, cl := range calls() {
		cl.run(c)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(seen) != 9 {
		t.Fatalf("paths seen: %d %v", len(seen), seen)
	}
	for p, v := range seen {
		if p == "/healthz" {
			if len(v) != 0 {
				t.Errorf("healthz carries Authorization")
			}
			continue
		}
		if len(v) != 1 || v[0] != "Bearer "+tok {
			t.Errorf("%s: Authorization not exactly Bearer <token> (%d values)", p, len(v))
		}
	}
}

func TestNoProxy(t *testing.T) {
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:1")
	t.Setenv("http_proxy", "http://127.0.0.1:1")
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:1")
	c, _, _ := newTest(t, func(w http.ResponseWriter, r *http.Request) { writeJSON(w, 200, `{"status":"ok"}`) })
	if err := c.Health(context.Background()); err != nil {
		t.Fatal(err)
	}
	tr, ok := c.hc.Transport.(*http.Transport)
	if !ok || tr.Proxy != nil {
		t.Fatalf("default transport must be an *http.Transport with Proxy nil (Go never proxies loopback, so this is checked structurally)")
	}
}

func TestWithHTTPClient(t *testing.T) {
	var hits atomic.Int32
	rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		hits.Add(1)
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"status":"ok"}`)), Request: r}, nil
	})
	own := &http.Client{Transport: rt, CheckRedirect: func(*http.Request, []*http.Request) error { return nil }}
	c, err := New("http://127.0.0.1:1", strings.Repeat("a", 40), WithHTTPClient(own))
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Health(context.Background()); err != nil || hits.Load() != 1 {
		t.Fatalf("transport not used: %v %d", err, hits.Load())
	}
	if c.hc.CheckRedirect == nil {
		t.Fatal("CheckRedirect not set")
	}
	if err := c.hc.CheckRedirect(nil, nil); !errors.Is(err, http.ErrUseLastResponse) {
		t.Fatalf("CheckRedirect must refuse redirects, got %v", err)
	}
	if own.CheckRedirect(nil, nil) != nil {
		t.Fatal("the caller's client was modified")
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestRedirectRefused(t *testing.T) {
	var second atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		second.Add(1)
		writeJSON(w, 200, `{"status":"ok"}`)
	}))
	defer other.Close()
	var first atomic.Int32
	c, tok, sl := newTest(t, func(w http.ResponseWriter, r *http.Request) {
		first.Add(1)
		http.Redirect(w, r, other.URL+"/healthz", http.StatusTemporaryRedirect)
	})
	_, err := c.Lookup(context.Background(), testContract, "")
	var pe *ProtocolError
	if !errors.Is(err, ErrProtocol) || !errors.As(err, &pe) || !strings.Contains(pe.Reason, "redirect refused") {
		t.Fatalf("want redirect refused ProtocolError, got %v", err)
	}
	if second.Load() != 0 || first.Load() != 1 || len(sl.list()) != 0 {
		t.Fatalf("second server saw %d, first %d, sleeps %v", second.Load(), first.Load(), sl.list())
	}
	if strings.Contains(err.Error(), tok) {
		t.Fatal("token in error")
	}
}

func TestKeyEncodedOnce(t *testing.T) {
	const key = "hmac/signature/validate@bc103e9a75b9"
	const enc = "hmac%2Fsignature%2Fvalidate%40bc103e9a75b9"
	var mu sync.Mutex
	var uris []string
	c, _, _ := newTest(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		uris = append(uris, r.RequestURI)
		mu.Unlock()
		writeJSON(w, 404, env("not_found", "no"))
	})
	ctx := context.Background()
	c.GetFunction(ctx, key, "go")
	c.GetFunction(ctx, key, "x/y")
	c.Vectors(ctx, key)
	c.ConfirmVectors(ctx, key, h64a)
	c.BuildStatus(ctx, "a/b c")
	want := []string{
		"/v1/functions/" + enc + "/go", "/v1/functions/" + enc + "/x/y",
		"/v1/functions/" + enc + "/vectors", "/v1/functions/" + enc + "/vectors/confirm", "/v1/builds/a%2Fb%20c",
	}
	mu.Lock()
	defer mu.Unlock()
	if fmt.Sprint(uris) != fmt.Sprint(want) {
		t.Fatalf("request URIs\n got %v\nwant %v", uris, want)
	}
}

func TestEmptyKeyAndLang(t *testing.T) {
	var hits atomic.Int32
	c, _, _ := newTest(t, func(w http.ResponseWriter, r *http.Request) { hits.Add(1) })
	ctx := context.Background()
	if _, err := c.GetFunction(ctx, "", "go"); err == nil {
		t.Error("empty key")
	}
	if _, err := c.GetFunction(ctx, keyVal, ""); err == nil {
		t.Error("empty lang")
	}
	if _, err := c.Vectors(ctx, ""); err == nil {
		t.Error("empty key vectors")
	}
	if _, err := c.ConfirmVectors(ctx, "", h64a); err == nil {
		t.Error("empty key confirm")
	}
	if hits.Load() != 0 {
		t.Error("a request was sent")
	}
}

func TestKeyNeverInTransportError(t *testing.T) {
	const key = "hmac/signature/validate@bc103e9a75b9"
	rt := roundTripFunc(func(r *http.Request) (*http.Response, error) { return nil, errors.New("connection refused") })
	c, err := New("http://127.0.0.1:1", strings.Repeat("a", 40), WithHTTPClient(&http.Client{Transport: rt}), WithBackoff())
	if err != nil {
		t.Fatal(err)
	}
	_, err = c.GetFunction(context.Background(), key, "go")
	if err == nil {
		t.Fatal("want error")
	}
	for _, bad := range []string{"bc103e9a75b9", "hmac", "%2F", "127.0.0.1"} {
		if strings.Contains(err.Error(), bad) {
			t.Errorf("error contains %q: %v", bad, err)
		}
	}
	if !strings.Contains(err.Error(), "GET /v1/functions/{key}/{lang}") {
		t.Errorf("error lacks the route: %v", err)
	}
}

func TestRetryPolicy(t *testing.T) {
	ctx := context.Background()
	t.Run("429 Retry-After", func(t *testing.T) {
		var n atomic.Int32
		c, _, sl := newTest(t, func(w http.ResponseWriter, r *http.Request) {
			if n.Add(1) == 1 {
				w.Header().Set("Retry-After", "30")
				writeJSON(w, 429, env("busy", "too many builds queued, retry later"))
				return
			}
			writeJSON(w, 200, fixtureDoc("BuildStatus"))
		})
		if _, err := c.BuildStatus(ctx, id32v); err != nil {
			t.Fatal(err)
		}
		if n.Load() != 2 || fmt.Sprint(sl.list()) != "[30s]" {
			t.Fatalf("requests %d sleeps %v", n.Load(), sl.list())
		}
	})
	t.Run("429 without Retry-After uses backoff, then caps at 60s", func(t *testing.T) {
		var n atomic.Int32
		c, _, sl := newTest(t, func(w http.ResponseWriter, r *http.Request) {
			switch n.Add(1) {
			case 1:
				writeJSON(w, 429, env("busy", "x"))
			case 2:
				w.Header().Set("Retry-After", "3600")
				writeJSON(w, 429, env("busy", "x"))
			case 3:
				w.Header().Set("Retry-After", "2")
				writeJSON(w, 429, env("busy", "x"))
			default:
				writeJSON(w, 200, fixtureDoc("BuildStatus"))
			}
		})
		if _, err := c.BuildStatus(ctx, id32v); err != nil {
			t.Fatal(err)
		}
		if fmt.Sprint(sl.list()) != "[5s 1m0s 45s]" {
			t.Fatalf("sleeps %v", sl.list())
		}
	})
	t.Run("502 four tries", func(t *testing.T) {
		var n atomic.Int32
		c, _, sl := newTest(t, func(w http.ResponseWriter, r *http.Request) {
			n.Add(1)
			writeJSON(w, 502, env("upstream", "upstream failure"))
		})
		_, err := c.Lookup(ctx, testContract, "")
		if !errors.Is(err, ErrUpstream) || n.Load() != 4 || fmt.Sprint(sl.list()) != "[5s 15s 45s]" {
			t.Fatalf("err %v requests %d sleeps %v", err, n.Load(), sl.list())
		}
	})
	t.Run("502 then success", func(t *testing.T) {
		var n atomic.Int32
		c, _, _ := newTest(t, func(w http.ResponseWriter, r *http.Request) {
			if n.Add(1) < 3 {
				writeJSON(w, 502, env("upstream", "upstream failure"))
				return
			}
			writeJSON(w, 200, `{"status":"ok"}`)
		})
		if err := c.Health(ctx); err != nil || n.Load() != 3 {
			t.Fatalf("%v %d", err, n.Load())
		}
	})
	t.Run("WithBackoff() disables retries", func(t *testing.T) {
		var n atomic.Int32
		c, _, sl := newTest(t, func(w http.ResponseWriter, r *http.Request) { n.Add(1); writeJSON(w, 502, env("upstream", "x")) }, WithBackoff())
		_, err := c.Lookup(ctx, testContract, "")
		if !errors.Is(err, ErrUpstream) || n.Load() != 1 || len(sl.list()) != 0 {
			t.Fatalf("%v %d %v", err, n.Load(), sl.list())
		}
	})
	t.Run("Store is never retried", func(t *testing.T) {
		for _, st := range []int{502, 429} {
			var n atomic.Int32
			code := map[int]string{502: "upstream", 429: "busy"}[st]
			c, _, sl := newTest(t, func(w http.ResponseWriter, r *http.Request) { n.Add(1); writeJSON(w, st, env(code, "x")) })
			_, err := c.Store(ctx, StoreRequest{Contract: testContract, Body: "b"})
			if err == nil || n.Load() != 1 || len(sl.list()) != 0 {
				t.Fatalf("%d: %v %d %v", st, err, n.Load(), sl.list())
			}
		}
	})
	t.Run("client errors and 500 are one try", func(t *testing.T) {
		for st, code := range map[int]string{400: "invalid_request", 401: "unauthorized", 404: "not_found", 409: "conflict", 500: "internal"} {
			var n atomic.Int32
			c, _, sl := newTest(t, func(w http.ResponseWriter, r *http.Request) { n.Add(1); writeJSON(w, st, env(code, "x")) })
			_, err := c.Lookup(ctx, testContract, "")
			var e *Error
			if !errors.As(err, &e) || e.StatusCode != st || n.Load() != 1 || len(sl.list()) != 0 {
				t.Fatalf("%d: %v %d %v", st, err, n.Load(), sl.list())
			}
		}
	})
	t.Run("transport errors retried and redacted", func(t *testing.T) {
		tok := strings.Repeat("t", 40)
		var n atomic.Int32
		rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if n.Add(1) < 3 {
				return nil, errors.New("dial failed for " + r.Header.Get("Authorization"))
			}
			return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"status":"ok"}`)), Request: r}, nil
		})
		sl := &sleeps{}
		c, _ := New("http://127.0.0.1:1", tok, WithHTTPClient(&http.Client{Transport: rt}), withSleep(sl.fn))
		if err := c.Health(ctx); err != nil || n.Load() != 3 {
			t.Fatalf("%v %d", err, n.Load())
		}
		n.Store(-100)
		_, err := c.Lookup(ctx, testContract, "")
		if err == nil || strings.Contains(err.Error(), tok) || !strings.Contains(err.Error(), "[redacted]") {
			t.Fatalf("transport error: %v", err)
		}
		if n.Load() != -96 {
			t.Fatalf("tries %d", n.Load()+100)
		}
	})
}

func TestContextCancel(t *testing.T) {
	t.Run("during a slow handler", func(t *testing.T) {
		var n atomic.Int32
		release := make(chan struct{})
		c, _, sl := newTest(t, func(w http.ResponseWriter, r *http.Request) {
			n.Add(1)
			io.Copy(io.Discard, r.Body)
			select {
			case <-r.Context().Done():
			case <-release:
			}
		})
		defer close(release)
		ctx, cancel := context.WithCancel(context.Background())
		go func() { time.Sleep(50 * time.Millisecond); cancel() }()
		_, err := c.Lookup(ctx, testContract, "")
		if !errors.Is(err, context.Canceled) || n.Load() != 1 || len(sl.list()) != 0 {
			t.Fatalf("%v %d %v", err, n.Load(), sl.list())
		}
	})
	t.Run("during a backoff sleep", func(t *testing.T) {
		var n atomic.Int32
		ctx, cancel := context.WithCancel(context.Background())
		c, _, _ := newTest(t, func(w http.ResponseWriter, r *http.Request) { n.Add(1); writeJSON(w, 502, env("upstream", "x")) },
			withSleep(func(ctx context.Context, d time.Duration) error { cancel(); return ctx.Err() }))
		_, err := c.Lookup(ctx, testContract, "")
		if !errors.Is(err, context.Canceled) || n.Load() != 1 {
			t.Fatalf("%v %d", err, n.Load())
		}
	})
	t.Run("default sleep returns at once on cancel", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { writeJSON(w, 502, env("upstream", "x")) }))
		defer srv.Close()
		c, _ := New(srv.URL, strings.Repeat("a", 40))
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer cancel()
		start := time.Now()
		_, err := c.Lookup(ctx, testContract, "")
		if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) > 3*time.Second {
			t.Fatalf("%v after %v", err, time.Since(start))
		}
	})
	t.Run("already canceled sends nothing", func(t *testing.T) {
		var n atomic.Int32
		c, _, _ := newTest(t, func(w http.ResponseWriter, r *http.Request) { n.Add(1) })
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if err := c.Health(ctx); !errors.Is(err, context.Canceled) || n.Load() != 0 {
			t.Fatalf("%v %d", err, n.Load())
		}
	})
}

func TestPerCallTimeout(t *testing.T) {
	const slow = 400 * time.Millisecond
	big := time.Minute
	small := 50 * time.Millisecond
	cases := map[string]struct {
		to  timeouts
		run func(*Client) error
	}{
		"health": {timeouts{big, big, big, small}, func(c *Client) error { return c.Health(context.Background()) }},
		"lookup": {timeouts{small, big, big, big}, func(c *Client) error { _, e := c.Lookup(context.Background(), testContract, ""); return e }},
		"lookup with vectors": {timeouts{small, big, big, big}, func(c *Client) error {
			_, e := c.LookupWithVectors(context.Background(), LookupRequest{Contract: wordsContract, Vectors: wordsVectors()})
			return e
		}},
		"store": {timeouts{big, small, big, big}, func(c *Client) error {
			_, e := c.Store(context.Background(), StoreRequest{Contract: testContract, Body: "b"})
			return e
		}},
		"other": {timeouts{big, big, small, big}, func(c *Client) error { _, e := c.GetFunction(context.Background(), keyVal, "go"); return e }},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			var n atomic.Int32
			c, _, sl := newTest(t, func(w http.ResponseWriter, r *http.Request) {
				n.Add(1)
				io.Copy(io.Discard, r.Body)
				select {
				case <-r.Context().Done():
				case <-time.After(slow):
				}
			}, withTimeouts(tc.to))
			start := time.Now()
			err := tc.run(c)
			if !errors.Is(err, context.DeadlineExceeded) || n.Load() != 1 || len(sl.list()) != 0 || time.Since(start) > slow {
				t.Fatalf("%v requests %d sleeps %v after %v", err, n.Load(), sl.list(), time.Since(start))
			}
		})
	}
	t.Run("caller deadline earlier than the default wins", func(t *testing.T) {
		c, _, _ := newTest(t, func(w http.ResponseWriter, r *http.Request) { block(r) })
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		start := time.Now()
		_, err := c.Lookup(ctx, testContract, "")
		if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) > 2*time.Second {
			t.Fatalf("%v after %v", err, time.Since(start))
		}
	})
	t.Run("caller deadline later than the default does not extend it", func(t *testing.T) {
		c, _, _ := newTest(t, func(w http.ResponseWriter, r *http.Request) { block(r) }, withTimeouts(timeouts{small, small, small, small}))
		ctx, cancel := context.WithTimeout(context.Background(), time.Hour)
		defer cancel()
		start := time.Now()
		_, err := c.Lookup(ctx, testContract, "")
		if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) > 2*time.Second {
			t.Fatalf("%v after %v", err, time.Since(start))
		}
	})
}

func TestOKStatusStrict(t *testing.T) {
	for _, cl := range calls() {
		for _, st := range []int{200, 201, 202, 204} {
			t.Run(fmt.Sprintf("%s/%d", cl.name, st), func(t *testing.T) {
				var n atomic.Int32
				c, _, sl := newTest(t, func(w http.ResponseWriter, r *http.Request) {
					n.Add(1)
					if st == 204 {
						w.WriteHeader(204)
						return
					}
					writeJSON(w, st, cl.fixture)
				})
				err := cl.run(c)
				allowed := false
				for _, a := range cl.accepts {
					allowed = allowed || a == st
				}
				if allowed && err != nil {
					t.Fatalf("status %d refused: %v", st, err)
				}
				if !allowed && !errors.Is(err, ErrProtocol) {
					t.Fatalf("status %d accepted or wrong error: %v", st, err)
				}
				if n.Load() != 1 || len(sl.list()) != 0 {
					t.Fatalf("retried: %d %v", n.Load(), sl.list())
				}
			})
		}
	}
}

func TestHealthStrict(t *testing.T) {
	for _, body := range []string{`{"status":"ok","x":1}`, `{"status":"degraded"}`, `{}`, `{"status":null}`, `{"status":"ok"} {}`, `[]`} {
		c, _, _ := newTest(t, func(w http.ResponseWriter, r *http.Request) { writeJSON(w, 200, body) })
		if err := c.Health(context.Background()); !errors.Is(err, ErrProtocol) {
			t.Errorf("%s: %v", body, err)
		}
	}
	c, _, _ := newTest(t, func(w http.ResponseWriter, r *http.Request) { writeJSON(w, 200, `{"status":"ok"}`) })
	if err := c.Health(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestConcurrentUse(t *testing.T) {
	c, _, _ := newTest(t, func(w http.ResponseWriter, r *http.Request) { writeJSON(w, 200, `{"status":"ok"}`) })
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := c.Health(context.Background()); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
}

type atomicMode struct {
	mu sync.Mutex
	v  string
}

func (a *atomicMode) get() string  { a.mu.Lock(); defer a.mu.Unlock(); return a.v }
func (a *atomicMode) set(v string) { a.mu.Lock(); a.v = v; a.mu.Unlock() }

func asError(err error, target **Error) bool { return errors.As(err, target) }

// block reads the request body, so the server notices a closed connection, then waits for it (at most 5 s).
func block(r *http.Request) {
	io.Copy(io.Discard, r.Body)
	select {
	case <-r.Context().Done():
	case <-time.After(5 * time.Second):
	}
}
