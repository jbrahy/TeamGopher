package client

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// statusDoc is a valid GET /v1/builds/{id} body (kind generate) in the given status.
func statusDoc(status string) string {
	fin, errDoc, rend := `"2026-10-25T10:01:00Z"`, `null`, `null`
	switch status {
	case "queued", "running":
		fin = `null`
	case "failed":
		errDoc = `{"class":"generation_exhausted"}`
	default:
		rend = renderingJSON
	}
	return `{"id":"` + id32v + `","key":"` + keyVal + `","lang":"go","status":"` + status + `","attempts":1,"error":` + errDoc +
		`,"rendering":` + rend + `,"created_at":"2026-10-25T10:00:00Z","finished_at":` + fin +
		`,"kind":"generate","vectors_source":null,"vectors_proposed":null,"vectors_accepted":null,"correlation":null,"history":[],"provenance":null}`
}

// fakeClock advances only when the client sleeps.
type fakeClock struct {
	mu  sync.Mutex
	t   time.Time
	rec []time.Duration
}

func newFakeClock() *fakeClock { return &fakeClock{t: time.Unix(1_000_000, 0)} }
func (f *fakeClock) now() time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.t
}
func (f *fakeClock) sleep(ctx context.Context, d time.Duration) error {
	f.mu.Lock()
	f.t = f.t.Add(d)
	f.rec = append(f.rec, d)
	f.mu.Unlock()
	return ctx.Err()
}
func (f *fakeClock) sleeps() []time.Duration {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]time.Duration(nil), f.rec...)
}

// waitClient serves the statuses in order (the last repeats) and counts polls.
func waitClient(t *testing.T, fc *fakeClock, statuses []string, opts ...Option) (*Client, *atomic.Int32) {
	t.Helper()
	var n atomic.Int32
	c, _, _ := newTest(t, func(w http.ResponseWriter, r *http.Request) {
		i := int(n.Add(1)) - 1
		if i >= len(statuses) {
			i = len(statuses) - 1
		}
		writeJSON(w, 200, statusDoc(statuses[i]))
	}, append([]Option{withSleep(fc.sleep), func(c *Client) { c.now = fc.now }}, opts...)...)
	return c, &n
}

func TestWaitSequence(t *testing.T) {
	fc := newFakeClock()
	c, n := waitClient(t, fc, []string{"queued", "running", "running", "verified"})
	st, err := c.Wait(context.Background(), id32v)
	if err != nil || st == nil || st.Status != "verified" {
		t.Fatalf("%+v %v", st, err)
	}
	if n.Load() != 4 || fmt.Sprint(fc.sleeps()) != "[10s 10s 10s]" {
		t.Fatalf("polls %d sleeps %v", n.Load(), fc.sleeps())
	}
}

func TestWaitFailedIsNotError(t *testing.T) {
	fc := newFakeClock()
	c, n := waitClient(t, fc, []string{"running", "failed"})
	st, err := c.Wait(context.Background(), id32v)
	if err != nil || st == nil || st.Status != "failed" || st.Error == nil || st.Error.Class != "generation_exhausted" {
		t.Fatalf("%+v %v", st, err)
	}
	if n.Load() != 2 {
		t.Fatalf("polls %d", n.Load())
	}
}

func TestWaitUnconfirmed(t *testing.T) {
	fc := newFakeClock()
	c, n := waitClient(t, fc, []string{"unconfirmed"})
	st, err := c.Wait(context.Background(), id32v)
	if err != nil || st == nil || st.Status != "unconfirmed" || n.Load() != 1 || len(fc.sleeps()) != 0 {
		t.Fatalf("%+v %v polls %d sleeps %v", st, err, n.Load(), fc.sleeps())
	}
}

func TestWaitCap(t *testing.T) {
	fc := newFakeClock()
	c, n := waitClient(t, fc, []string{"running"}, WithPolling(10*time.Second, 30*time.Second))
	st, err := c.Wait(context.Background(), id32v)
	if !errors.Is(err, ErrWaitCapped) {
		t.Fatalf("err %v", err)
	}
	if st == nil || st.Status != "running" {
		t.Fatalf("last status %+v", st)
	}
	// polls at 0, 10, 20 and 30 s; the poll at the cap is the last one.
	if n.Load() != 4 || fmt.Sprint(fc.sleeps()) != "[10s 10s 10s]" {
		t.Fatalf("polls %d sleeps %v", n.Load(), fc.sleeps())
	}
}

func TestWaitCapShortensLastSleep(t *testing.T) {
	fc := newFakeClock()
	c, n := waitClient(t, fc, []string{"running"}, WithPolling(10*time.Second, 25*time.Second))
	st, err := c.Wait(context.Background(), id32v)
	if !errors.Is(err, ErrWaitCapped) || st == nil {
		t.Fatalf("%+v %v", st, err)
	}
	if n.Load() != 4 || fmt.Sprint(fc.sleeps()) != "[10s 10s 5s]" {
		t.Fatalf("polls %d sleeps %v", n.Load(), fc.sleeps())
	}
}

func TestWait404(t *testing.T) {
	fc := newFakeClock()
	var n atomic.Int32
	c, _, _ := newTest(t, func(w http.ResponseWriter, r *http.Request) {
		n.Add(1)
		writeJSON(w, 404, `{"error":{"code":"not_found","message":"no such build"}}`)
	}, withSleep(fc.sleep))
	st, err := c.Wait(context.Background(), id32v)
	if !errors.Is(err, ErrNotFound) || st != nil {
		t.Fatalf("%+v %v", st, err)
	}
	if n.Load() != 1 || len(fc.sleeps()) != 0 {
		t.Fatalf("polls %d sleeps %v", n.Load(), fc.sleeps())
	}
}

func TestWaitTransient502(t *testing.T) {
	fc := newFakeClock()
	var n atomic.Int32
	c, _, _ := newTest(t, func(w http.ResponseWriter, r *http.Request) {
		if n.Add(1) == 1 {
			writeJSON(w, 502, `{"error":{"code":"upstream","message":"database"}}`)
			return
		}
		writeJSON(w, 200, statusDoc("verified"))
	}, withSleep(fc.sleep), func(c *Client) { c.now = fc.now })
	st, err := c.Wait(context.Background(), id32v)
	if err != nil || st == nil || st.Status != "verified" {
		t.Fatalf("%+v %v", st, err)
	}
	if n.Load() != 2 {
		t.Fatalf("requests %d", n.Load())
	}
}

func TestWaitNonRetryableErrorEndsWait(t *testing.T) {
	fc := newFakeClock()
	var n atomic.Int32
	c, _, _ := newTest(t, func(w http.ResponseWriter, r *http.Request) {
		n.Add(1)
		writeJSON(w, 401, `{"error":{"code":"unauthorized","message":"no"}}`)
	}, withSleep(fc.sleep))
	if _, err := c.Wait(context.Background(), id32v); !errors.Is(err, ErrUnauthorized) || n.Load() != 1 {
		t.Fatalf("%v polls %d", err, n.Load())
	}
}

func TestWaitContextCancel(t *testing.T) {
	t.Run("during the poll sleep", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		var n atomic.Int32
		c, _, _ := newTest(t, func(w http.ResponseWriter, r *http.Request) {
			n.Add(1)
			writeJSON(w, 200, statusDoc("running"))
		}, withSleep(func(ctx context.Context, d time.Duration) error { cancel(); return ctx.Err() }))
		st, err := c.Wait(ctx, id32v)
		if !errors.Is(err, context.Canceled) || errors.Is(err, ErrWaitCapped) {
			t.Fatalf("%v", err)
		}
		if st == nil || st.Status != "running" || n.Load() != 1 {
			t.Fatalf("%+v polls %d", st, n.Load())
		}
	})
	t.Run("already canceled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		var n atomic.Int32
		c, _, _ := newTest(t, func(w http.ResponseWriter, r *http.Request) { n.Add(1) })
		if _, err := c.Wait(ctx, id32v); !errors.Is(err, context.Canceled) || n.Load() != 0 {
			t.Fatalf("%v requests %d", err, n.Load())
		}
	})
	t.Run("real sleep returns at once", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		c, _, _ := newTest(t, func(w http.ResponseWriter, r *http.Request) {
			writeJSON(w, 200, statusDoc("running"))
		}, func(c *Client) { c.sleep = sleepCtx })
		go func() { time.Sleep(20 * time.Millisecond); cancel() }()
		start := time.Now()
		_, err := c.Wait(ctx, id32v)
		if !errors.Is(err, context.Canceled) || time.Since(start) > 3*time.Second {
			t.Fatalf("%v after %v", err, time.Since(start))
		}
	})
}

func TestWaitDefaults(t *testing.T) {
	fc := newFakeClock()
	c, n := waitClient(t, fc, []string{"running"})
	_, err := c.Wait(context.Background(), id32v)
	if !errors.Is(err, ErrWaitCapped) {
		t.Fatal(err)
	}
	// 185 minutes at 10 s: polls at 0 .. 11100 s inclusive.
	if n.Load() != 1111 || fc.now().Sub(time.Unix(1_000_000, 0)) != 185*time.Minute {
		t.Fatalf("polls %d elapsed %v", n.Load(), fc.now().Sub(time.Unix(1_000_000, 0)))
	}
}

func TestWaitPollsImmediately(t *testing.T) {
	fc := newFakeClock()
	c, n := waitClient(t, fc, []string{"verified"})
	if _, err := c.Wait(context.Background(), id32v); err != nil || n.Load() != 1 || len(fc.sleeps()) != 0 {
		t.Fatalf("%v polls %d sleeps %v", err, n.Load(), fc.sleeps())
	}
}

func TestWaitErrorNeverHasToken(t *testing.T) {
	fc := newFakeClock()
	c, tok, _ := newTest(t, func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 404, `{"error":{"code":"not_found","message":"no"}}`)
	}, withSleep(fc.sleep))
	_, err := c.Wait(context.Background(), id32v)
	if err == nil || strings.Contains(err.Error(), tok) {
		t.Fatalf("%v", err)
	}
}

func TestTerminal(t *testing.T) {
	want := map[string]bool{"verified": true, "unconfirmed": true, "failed": true, "queued": false, "running": false, "": false, "Verified": false, "done": false}
	for s, w := range want {
		if Terminal(s) != w {
			t.Errorf("Terminal(%q) = %v", s, !w)
		}
	}
}
