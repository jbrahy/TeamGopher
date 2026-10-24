package embed

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/TeamGopher/burrow/catalog"
)

func vec(n int) string {
	parts := make([]string, n)
	for i := range parts {
		parts[i] = "0.5"
	}
	return "[" + strings.Join(parts, ",") + "]"
}

func okBody(n int) string {
	return `{"object":"list","model":"m","usage":{"prompt_tokens":3},"data":[{"object":"embedding","index":0,"embedding":` + vec(n) + `}]}`
}

func serve(t *testing.T, body string) *Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	c, err := New(srv.URL, "nomic-embed-text")
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func wantErr(t *testing.T, c *Client, sub string) {
	t.Helper()
	_, err := c.Embed(context.Background(), "hello", catalog.RoleDocument)
	if err == nil {
		t.Fatalf("want error containing %q, got nil", sub)
	}
	if !strings.Contains(err.Error(), sub) {
		t.Fatalf("error %q does not contain %q", err, sub)
	}
}

func TestEmbedSuccessBothRoles(t *testing.T) {
	cases := []struct {
		role   catalog.Role
		prefix string
	}{
		{catalog.RoleDocument, "search_document: "},
		{catalog.RoleQuery, "search_query: "},
	}
	for _, tc := range cases {
		var gotPath, gotMethod, gotCT string
		var req struct{ Input, Model string }
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotPath, gotMethod, gotCT = r.URL.Path, r.Method, r.Header.Get("Content-Type")
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Error(err)
			}
			io.WriteString(w, okBody(catalog.EmbeddingDim))
		}))
		c, err := New(srv.URL+"/", "nomic-embed-text")
		if err != nil {
			t.Fatal(err)
		}
		v, err := c.Embed(context.Background(), "hash \"x\"\n", tc.role)
		srv.Close()
		if err != nil {
			t.Fatal(err)
		}
		if len(v) != catalog.EmbeddingDim || v[0] != 0.5 {
			t.Fatalf("bad vector len %d", len(v))
		}
		if gotPath != "/v1/embeddings" || gotMethod != http.MethodPost || gotCT != "application/json" {
			t.Fatalf("request %s %s %s", gotMethod, gotPath, gotCT)
		}
		if req.Model != "nomic-embed-text" || req.Input != tc.prefix+"hash \"x\"\n" {
			t.Fatalf("request body %+v", req)
		}
	}
}

func TestEmbedWrongLength(t *testing.T) {
	for _, n := range []int{0, 767, 769} {
		wantErr(t, serve(t, okBody(n)), "768")
	}
}

func TestEmbedBadValues(t *testing.T) {
	for _, v := range []string{"1e999", "1e300", "-1e999", "null", `"x"`} {
		parts := strings.Split(strings.TrimSuffix(strings.TrimPrefix(vec(catalog.EmbeddingDim), "["), "]"), ",")
		parts[10] = v
		body := `{"data":[{"embedding":[` + strings.Join(parts, ",") + `]}]}`
		wantErr(t, serve(t, body), "")
	}
}

func TestEmbedDataShape(t *testing.T) {
	one := `{"embedding":` + vec(catalog.EmbeddingDim) + `}`
	wantErr(t, serve(t, `{"data":[]}`), "one")
	wantErr(t, serve(t, `{}`), "one")
	wantErr(t, serve(t, `{"data":null}`), "one")
	wantErr(t, serve(t, `{"data":[`+one+`,`+one+`]}`), "one")
}

func TestEmbedMalformedAndTrailing(t *testing.T) {
	wantErr(t, serve(t, `{"data":[{"embedding":[`), "decode")
	wantErr(t, serve(t, ``), "decode")
	wantErr(t, serve(t, okBody(catalog.EmbeddingDim)+` garbage`), "trailing")
	wantErr(t, serve(t, okBody(catalog.EmbeddingDim)+`{}`), "trailing")
}

func TestEmbedNon200(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(500)
		io.WriteString(w, "boom\x00\nline "+strings.Repeat("z", 500))
	}))
	defer srv.Close()
	c, _ := New(srv.URL, "m")
	_, err := c.Embed(context.Background(), "secret-input-text", catalog.RoleQuery)
	if err == nil || !strings.Contains(err.Error(), "500") || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("err %v", err)
	}
	if strings.Contains(err.Error(), "secret-input-text") {
		t.Fatal("error leaks input")
	}
	if strings.ContainsAny(err.Error(), "\x00\n") {
		t.Fatal("control characters in error")
	}
	if len(err.Error()) > 300 {
		t.Fatalf("error too long: %d", len(err.Error()))
	}
}

func TestEmbedRedirectNotFollowed(t *testing.T) {
	hit := false
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hit = true
		io.WriteString(w, okBody(catalog.EmbeddingDim))
	}))
	defer target.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusFound)
	}))
	defer srv.Close()
	c, _ := New(srv.URL, "m")
	_, err := c.Embed(context.Background(), "x", catalog.RoleDocument)
	if err == nil || !strings.Contains(err.Error(), "302") {
		t.Fatalf("err %v", err)
	}
	if hit {
		t.Fatal("redirect was followed")
	}
}

func TestEmbedContextCancel(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-release
	}))
	defer srv.Close()
	defer close(release)
	c, _ := New(srv.URL, "m")
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := c.Embed(ctx, "x", catalog.RoleDocument)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err %v", err)
	}
	if time.Since(start) > 3*time.Second {
		t.Fatal("did not return quickly")
	}
}

func TestEmbedResponseTooLarge(t *testing.T) {
	pad := strings.Repeat(" ", 1<<20)
	wantErr(t, serve(t, okBody(catalog.EmbeddingDim)+pad), "response too large")
}

func TestEmbedRejectsBeforeRequest(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		io.WriteString(w, okBody(catalog.EmbeddingDim))
	}))
	defer srv.Close()
	c, _ := New(srv.URL, "m")
	ctx := context.Background()
	if _, err := c.Embed(ctx, "x", catalog.Role(0)); err == nil {
		t.Error("zero role accepted")
	}
	if _, err := c.Embed(ctx, "x", catalog.Role(99)); err == nil {
		t.Error("unknown role accepted")
	}
	if _, err := c.Embed(ctx, "", catalog.RoleQuery); err == nil {
		t.Error("empty text accepted")
	}
	if _, err := c.Embed(ctx, " \t\n", catalog.RoleQuery); err == nil {
		t.Error("blank text accepted")
	}
	if _, err := c.Embed(ctx, strings.Repeat("a", 64*1024+1), catalog.RoleQuery); err == nil {
		t.Error("oversized text accepted")
	}
	if calls != 0 {
		t.Fatalf("%d requests sent", calls)
	}
	if _, err := c.Embed(ctx, strings.Repeat("a", 64*1024), catalog.RoleQuery); err != nil {
		t.Fatalf("64 KiB text rejected: %v", err)
	}
}

func TestNew(t *testing.T) {
	bad := [][2]string{
		{"ftp://host", "m"},
		{"", "m"},
		{"http://", "m"},
		{"host:80", "m"},
		{"http://host", ""},
		{"http://host", "Bad Model"},
		{"http://host", strings.Repeat("a", 65)},
		{"http://%zz", "m"},
		{"http://h:1?x=1", "m"},
		{"http://h:1/v1?x=1", "m"},
		{"http://h:1/?", "m"},
	}
	for _, b := range bad {
		if _, err := New(b[0], b[1]); err == nil {
			t.Errorf("New(%q, %q) accepted", b[0], b[1])
		}
	}
	for _, u := range []string{"http://h:1", "https://h", "http://h:1/", "http://h:1///"} {
		c, err := New(u, "nomic-embed-text")
		if err != nil {
			t.Fatalf("New(%q): %v", u, err)
		}
		if strings.HasSuffix(c.url, "/") {
			t.Errorf("trailing slash kept: %q", c.url)
		}
	}
}

func TestModel(t *testing.T) {
	c, err := New("http://h", "nomic-embed-text")
	if err != nil {
		t.Fatal(err)
	}
	var e catalog.Embedder = c
	if e.Model() != "nomic-embed-text" {
		t.Fatal(e.Model())
	}
}

func TestRealForwarder(t *testing.T) {
	url := os.Getenv("BURROW_EMBED_URL")
	if url == "" {
		t.Skip("BURROW_EMBED_URL not set")
	}
	c, err := New(url, "nomic-embed-text")
	if err != nil {
		t.Fatal(err)
	}
	text := "func Sign(key, msg []byte) []byte: compute an HMAC-SHA256 over msg, pure, no effects"
	ctx := context.Background()
	start := time.Now()
	d, err := c.Embed(ctx, text, catalog.RoleDocument)
	if err != nil {
		t.Fatal(err)
	}
	q, err := c.Embed(ctx, text, catalog.RoleQuery)
	if err != nil {
		t.Fatal(err)
	}
	elapsed := time.Since(start)
	var dot, nd, nq float64
	same := true
	for i := range d {
		if math.IsNaN(float64(d[i])) || math.IsInf(float64(d[i]), 0) || math.IsNaN(float64(q[i])) || math.IsInf(float64(q[i]), 0) {
			t.Fatalf("non-finite value at %d", i)
		}
		if d[i] != q[i] {
			same = false
		}
		dot += float64(d[i]) * float64(q[i])
		nd += float64(d[i]) * float64(d[i])
		nq += float64(q[i]) * float64(q[i])
	}
	if len(d) != 768 || len(q) != 768 {
		t.Fatalf("lengths %d %d", len(d), len(q))
	}
	if same {
		t.Fatal("document and query vectors are identical")
	}
	cos := dot / (math.Sqrt(nd) * math.Sqrt(nq))
	t.Logf("two embeds took %s, cosine similarity %s", elapsed, fmt.Sprintf("%.4f", cos))
	if cos <= 0.5 {
		t.Fatalf("cosine similarity %.4f not above 0.5", cos)
	}
}

func TestEmbedFloat32OverflowOnly(t *testing.T) {
	// 1e39 is a finite float64 but overflows float32, so only the check after conversion catches it.
	for _, v := range []string{"1e39", "-1e39"} {
		parts := strings.Split(strings.TrimSuffix(strings.TrimPrefix(vec(catalog.EmbeddingDim), "["), "]"), ",")
		parts[10] = v
		body := `{"data":[{"embedding":[` + strings.Join(parts, ",") + `]}]}`
		wantErr(t, serve(t, body), "not finite")
	}
}

func TestEmbedResponseSizeBoundary(t *testing.T) {
	base := okBody(catalog.EmbeddingDim)
	exact := base + strings.Repeat(" ", 1<<20-len(base))
	if len(exact) != 1<<20 {
		t.Fatalf("fixture is %d bytes", len(exact))
	}
	v, err := serve(t, exact).Embed(context.Background(), "hello", catalog.RoleDocument)
	if err != nil || len(v) != catalog.EmbeddingDim {
		t.Fatalf("exactly 1 MiB rejected: %v", err)
	}
	wantErr(t, serve(t, exact+" "), "response too large")
}

func TestDialHasTimeout(t *testing.T) {
	old := dialTimeout
	dialTimeout = 200 * time.Millisecond
	t.Cleanup(func() { dialTimeout = old })
	c, err := New("http://10.255.255.1:81", "m")
	if err != nil {
		t.Fatal(err)
	}
	if c.http.Transport.(*http.Transport).DialContext == nil {
		t.Fatal("transport has no dialer")
	}
	start := time.Now()
	if _, err := c.Embed(context.Background(), "x", catalog.RoleDocument); err == nil {
		t.Fatal("connected to a blackhole address")
	}
	if d := time.Since(start); d > 3*time.Second {
		t.Fatalf("dial took %v with a 200ms timeout", d)
	}
}

func TestPerCallTimeoutBeatsLongerCallerDeadline(t *testing.T) {
	old := callTimeout
	callTimeout = 300 * time.Millisecond
	t.Cleanup(func() { callTimeout = old })
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(200)
		w.(http.Flusher).Flush()
		<-release
	}))
	defer srv.Close()
	defer close(release)
	c, err := New(srv.URL, "m")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	start := time.Now()
	_, err = c.Embed(ctx, "x", catalog.RoleDocument)
	if err == nil {
		t.Fatal("stalled body returned success")
	}
	if d := time.Since(start); d > 3*time.Second {
		t.Fatalf("took %v with a 300ms per-call timeout", d)
	}
}
