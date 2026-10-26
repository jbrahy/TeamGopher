package ui

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"flag"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/TeamGopher/burrow/catalog"
	"github.com/TeamGopher/burrow/contract"
	"github.com/TeamGopher/burrow/gate"
	"github.com/TeamGopher/burrow/web/browse"
)

var update = flag.Bool("update", false, "rewrite the golden files")

const (
	fixedAt       = "2026-10-26 12:00:00+00"
	bodyA1        = "package main\n"
	bodyB         = "package main\n\n// <script>alert('x')</script>\nfunc Run(in In) (Out, error) { return Out{}, nil }\n"
	hashBehavior  = "cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"
	embeddingFill = "0.3125"
	signedInAs    = "john@example.org"
)

func sha(body string) string {
	sum := sha256.Sum256([]byte(body))
	return hex.EncodeToString(sum[:])
}

var (
	hashContentA = sha(bodyA1)
	hashContentB = sha(bodyB)
)

type fixture struct {
	pool   *pgxpool.Pool
	logs   *bytes.Buffer
	web    http.Handler
	ka, kb contract.IntentKey
	bvA    string
}

func conv(object string) contract.Contract {
	return contract.Contract{Verb: "Convert", Object: object, Inputs: []contract.Param{{Name: "text", Type: "string"}},
		Outputs: []string{"string"}, Effects: []string{}, Traits: []string{}, Failures: []string{}}
}

// newFixture builds the fixed catalog on the local throwaway Postgres (BURROW_TEST_DSN on the test command line)
// and the web handler over it, with a fixed signed-in user. Every timestamp is explicit so the pages are stable.
func newFixture(t *testing.T) *fixture {
	t.Helper()
	dsn := os.Getenv("BURROW_TEST_DSN")
	if dsn == "" {
		if os.Getenv("BURROW_REQUIRE_DB") == "1" {
			t.Fatal("BURROW_REQUIRE_DB=1 but BURROW_TEST_DSN is not set")
		}
		t.Skip("BURROW_TEST_DSN not set")
	}
	ctx := context.Background()
	admin, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal("connect admin pool failed")
	}
	t.Cleanup(admin.Close)
	schema, err := catalog.CreateThrowaway(ctx, admin)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := catalog.DropThrowaway(context.Background(), admin, schema); err != nil {
			t.Errorf("drop throwaway: %v", err)
		}
	})
	pool, err := catalog.OpenIsolated(ctx, dsn, schema)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	if err := catalog.Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	f := &fixture{pool: pool}
	a, b := conv("String.SnakeCase"), conv("String.Screaming")
	f.ka, _ = a.Key()
	f.kb, _ = b.Key()
	f.bvA, _ = gate.BundleVersionOf(hashContentA, nil)
	bvB, _ := gate.BundleVersionOf(hashContentB, []gate.BundleDep{{Hash: f.ka.Hash, Version: f.bvA}})
	_ = bvB
	for _, x := range []struct {
		c contract.Contract
		k contract.IntentKey
	}{{a, f.ka}, {b, f.kb}} {
		canon, _ := x.c.Canonical()
		raw, _ := json.Marshal(x.c)
		f.exec(t, `insert into functions (intent_hash, intent_path, canonical, contract, created_at) values ($1,$2,$3,$4::jsonb,$5)`,
			x.k.Hash, x.k.Path, canon, string(raw), fixedAt)
		f.exec(t, `insert into test_vectors (intent_hash, vectors, created_at) values ($1, '[{"input":["a"],"expect":{"output":["b"]}}]'::jsonb, $2)`, x.k.Hash, fixedAt)
	}
	f.exec(t, `update functions set embedding = array_fill(`+embeddingFill+`::real, array[768])::vector, embedding_model = 'fake-embed-model' where intent_hash = $1`, f.ka.Hash)
	long := strings.Repeat("x", 500)
	f.exec(t, `insert into renderings (intent_hash, lang, version, body, content_hash, behavior_hash, status, verified_at, created_at) values
		($1,'go',1,$5,$2,$3,'verified',$4,$4)`, f.ka.Hash, hashContentA, hashBehavior, fixedAt, bodyA1)
	bodyA2 := "package main\n// " + long + "\n"
	f.exec(t, `insert into renderings (intent_hash, lang, version, body, content_hash, behavior_hash, status, created_at) values
		($1,'go',2,$2,$3,$4,'candidate',$5)`, f.ka.Hash, bodyA2, sha(bodyA2), hashBehavior, fixedAt)
	f.exec(t, `insert into renderings (intent_hash, lang, version, body, content_hash, behavior_hash, status, verified_at, created_at) values
		($1,'go',1,$2,$3,$4,'verified',$5,$5)`, f.kb.Hash, bodyB, hashContentB, hashBehavior, fixedAt)
	f.exec(t, `insert into rendering_helpers (intent_hash, lang, version, helper_hash, helper_lang, helper_version, helper_content_hash, helper_bundle_version, created_at)
		values ($1,'go',1,$2,'go',1,$3,$4,$5)`, f.kb.Hash, f.ka.Hash, hashContentA, f.bvA, fixedAt)
	f.exec(t, `insert into rendering_provenance (intent_hash, lang, version, project, run_id, leaf_id, source, recorded_at) values ($1,'go',1,'proj','run-1','leaf-1','store',$2)`, f.ka.Hash, fixedAt)
	f.exec(t, `insert into lookup_trails (request_id, created_at, intent_hash, intent_path, result, hit_hash, hit_version, bundle_version, candidates, sandbox_runs, duration_ms, trail)
		values ('0123456789abcdef',$5,$1,$2,'hit',$3,1,$4,1,1,12,'{"verdict":"hit","candidates":[{"key":"x"}]}'::jsonb)`, f.kb.Hash, f.kb.Path, f.ka.Hash, f.bvA, fixedAt)
	f.exec(t, `insert into lookup_trails (request_id, created_at, intent_hash, intent_path, result, reason, candidates, sandbox_runs, duration_ms, trail, request_contract, request_vectors)
		values ('fedcba9876543210',$3,$1,$2,'miss','no_candidate',0,0,3,'{"verdict":"miss"}'::jsonb,'{"verb":"Convert","object":"String.Screaming"}'::jsonb,'[{"input":["abc"]}]'::jsonb)`,
		f.kb.Hash, f.kb.Path, fixedAt)
	f.logs = &bytes.Buffer{}
	h, err := New(Config{Browser: browse.New(pool), Logger: log.New(f.logs, "", 0),
		Email: func(context.Context) (string, bool) { return signedInAs, true }})
	if err != nil {
		t.Fatal(err)
	}
	f.web = h
	return f
}

func (f *fixture) exec(t *testing.T, sql string, args ...any) {
	t.Helper()
	if _, err := f.pool.Exec(context.Background(), sql, args...); err != nil {
		t.Fatalf("seed %q: %v", sql[:min(len(sql), 40)], err)
	}
}

func get(h http.Handler, target string) *httptest.ResponseRecorder {
	return send(h, "GET", target)
}

func send(h http.Handler, method, target string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, target, nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// ---- golden pages ----

func golden(t *testing.T, name, got string) {
	t.Helper()
	path := filepath.Join("testdata", name+".golden.html")
	if *update {
		if err := os.WriteFile(path, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("%v (run with -update to create it)", err)
	}
	if string(want) != got {
		t.Errorf("%s differs from %s (run with -update after checking the change):\n%s", name, path, firstDiff(string(want), got))
	}
}

func firstDiff(a, b string) string {
	al, bl := strings.Split(a, "\n"), strings.Split(b, "\n")
	for i := 0; i < len(al) && i < len(bl); i++ {
		if al[i] != bl[i] {
			return "line " + itoa(i+1) + ":\n  want " + al[i] + "\n  got  " + bl[i]
		}
	}
	return "lengths differ"
}

func itoa(n int) string { return strconv.Itoa(n) }

func TestGoldenPages(t *testing.T) {
	f := newFixture(t)
	longRow := rowIDOfLongBody(t, f)
	pages := map[string]string{
		"home":             "/",
		"functions":        "/functions",
		"functions_q":      "/functions?q=snake",
		"function_root":    "/functions/" + f.kb.String(),
		"function_helper":  "/functions/" + f.ka.String(),
		"tables":           "/tables",
		"table_functions":  "/tables/functions",
		"table_renderings": "/tables/renderings",
		"row_rendering":    "/tables/renderings/" + url.PathEscape(longRow),
		"trails":           "/trails",
		"trail_miss":       "/trails/2",
		"trail_hit":        "/trails/1",
	}
	for name, target := range pages {
		rec := get(f.web, target)
		if rec.Code != 200 {
			t.Errorf("%s: %s -> %d", name, target, rec.Code)
			continue
		}
		body := rec.Body.String()
		if strings.Contains(body, embeddingFill) {
			t.Errorf("%s shows an embedding value", name)
		}
		golden(t, name, body)
	}
}

func rowIDOfLongBody(t *testing.T, f *fixture) string {
	t.Helper()
	b := browse.New(f.pool)
	pg, err := b.Rows(context.Background(), "renderings", 1, 10)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range pg.Rows {
		for _, c := range r.Cells {
			if c.Truncated {
				return r.ID
			}
		}
	}
	t.Fatal("no truncated row in the fixture")
	return ""
}

// The pretty-printed JSON and the raw text are both on the page; a truncated list cell links to its row page.
func TestJSONAndTruncationShown(t *testing.T) {
	f := newFixture(t)
	d := get(f.web, "/functions/"+f.kb.String()).Body.String()
	if !strings.Contains(d, "&#34;verb&#34;: &#34;Convert&#34;") { // pretty: one key per line, indented
		t.Errorf("no pretty contract in the detail page")
	}
	if !strings.Contains(d, "<details><summary>raw</summary>") {
		t.Errorf("no raw view")
	}
	l := get(f.web, "/tables/renderings").Body.String()
	if !strings.Contains(l, "truncated") || !strings.Contains(l, "show full") {
		t.Errorf("a truncated cell has no marker and no show-full link")
	}
}

// ---- escaping ----

func TestHostileValuesEscaped(t *testing.T) {
	f := newFixture(t)
	hostilePath := `x/"><script>alert(1)</script>/convert`
	hash := strings.Repeat("9", 64)
	f.exec(t, `insert into functions (intent_hash, intent_path, canonical, contract, created_at) values ($1,$2,'c',
		'{"verb":"Convert<script>","object":"O\"><img src=x onerror=alert(2)>"}'::jsonb,$3)`, hash, hostilePath, fixedAt)
	f.exec(t, `insert into renderings (intent_hash, lang, version, body, content_hash, behavior_hash, status, verified_at, created_at)
		values ($1,'go',1,$2,$3,$4,'verified',$5,$5)`, hash, "</pre><script>alert(3)</script>", hashContentA, hashBehavior, fixedAt)
	f.exec(t, `insert into test_vectors (intent_hash, vectors, created_at) values ($1,'[{"input":["</script><script>alert(4)</script>"]}]'::jsonb,$2)`, hash, fixedAt)
	f.exec(t, `insert into rendering_provenance (intent_hash, lang, version, project, run_id, leaf_id, source, recorded_at) values ($1,'go',1,'p','r','l','store',$2)`, hash, fixedAt)
	key := contract.IntentKey{Path: hostilePath, Hash: hash}.String()
	var pages = map[string]string{
		"list":      get(f.web, "/functions?q=script").Body.String(),
		"search":    get(f.web, "/functions?q="+url.QueryEscape(`"><script>alert(5)</script>`)).Body.String(),
		"detail":    get(f.web, "/functions/"+(&url.URL{Path: key}).EscapedPath()).Body.String(),
		"table":     get(f.web, "/tables/functions").Body.String(),
		"renderers": get(f.web, "/tables/renderings").Body.String(),
		"vectors":   get(f.web, "/tables/test_vectors").Body.String(),
		"home":      get(f.web, "/").Body.String(),
	}
	if pages["detail"] == "" || strings.Contains(pages["detail"], "not found") {
		t.Fatal("the hostile function's detail page did not render")
	}
	for name, body := range pages {
		for _, raw := range []string{"<script", "</script", "<img src=x", `"><script`, "</pre><script"} {
			// The page's own markup has no script element at all: any raw one is from stored data.
			if strings.Contains(body, raw) {
				t.Errorf("%s holds unescaped %q", name, raw)
			}
		}
	}
	if !strings.Contains(pages["detail"], "&lt;script&gt;alert(3)&lt;/script&gt;") {
		t.Error("the body is not shown escaped inside <pre>")
	}
	if !strings.Contains(pages["list"], "&lt;script&gt;") && !strings.Contains(pages["list"], "%3Cscript%3E") {
		t.Error("the key is neither escaped nor percent-encoded in the list")
	}
	// A link to the hostile key stays one attribute value: no attribute is injected through the quote.
	hrefs := regexp.MustCompile(`href="([^"]*)"`).FindAllStringSubmatch(pages["list"], -1)
	for _, h := range hrefs {
		if strings.ContainsAny(h[1], "<>\"'") {
			t.Errorf("href %q holds markup characters", h[1])
		}
	}
	// The search box echoes the query escaped.
	if strings.Contains(pages["search"], `value=""><script>`) {
		t.Error("the query was echoed unescaped")
	}
}

// ---- headers, methods, errors, static ----

func TestSecurityHeaders(t *testing.T) {
	f := newFixture(t)
	for _, target := range []string{"/", "/functions", "/functions/" + f.ka.String(), "/tables", "/tables/functions", "/trails", "/trails/1",
		"/static/style.css", "/tables/nope", "/functions/nope@000000000000", "/trails/999", "/functions?page=abc", "/nope"} {
		rec := get(f.web, target)
		for k, want := range map[string]string{"Content-Security-Policy": "default-src 'self'", "X-Content-Type-Options": "nosniff",
			"Referrer-Policy": "no-referrer", "X-Frame-Options": "DENY", "Cache-Control": "no-store"} {
			if got := rec.Header().Get(k); got != want {
				t.Errorf("%s %s = %q, want %q", target, k, got, want)
			}
		}
	}
}

func TestMethods(t *testing.T) {
	f := newFixture(t)
	for _, target := range []string{"/", "/functions", "/functions/" + f.ka.String(), "/tables", "/tables/functions", "/trails", "/trails/1", "/static/style.css"} {
		for _, m := range []string{"POST", "PUT", "PATCH", "DELETE"} {
			rec := send(f.web, m, target)
			if rec.Code != http.StatusMethodNotAllowed {
				t.Errorf("%s %s -> %d", m, target, rec.Code)
			}
			if rec.Header().Get("Allow") == "" || strings.Contains(rec.Header().Get("Allow"), "POST") {
				t.Errorf("%s %s Allow = %q", m, target, rec.Header().Get("Allow"))
			}
			if rec.Header().Get("Content-Security-Policy") == "" {
				t.Errorf("%s %s: no security headers on the 405", m, target)
			}
		}
		head := send(f.web, "HEAD", target)
		if head.Code != 200 || head.Body.Len() != 0 {
			t.Errorf("HEAD %s -> %d with %d body bytes", target, head.Code, head.Body.Len())
		}
	}
}

func TestErrorPages(t *testing.T) {
	f := newFixture(t)
	cases := map[string]int{
		"/tables/nope":                                  404,
		"/tables/miss_log":                              404,
		"/tables/functions/nonsense":                    404,
		"/tables/renderings/" + strings.Repeat("0", 64): 404,
		"/functions/nope":                               404,
		"/functions/x@000000000000":                     404,
		"/trails/999":                                   404,
		"/trails/abc":                                   404,
		"/nope":                                         404,
		"/functions?page=abc":                           400,
		"/tables/functions?page=1&size=abc":             400,
		"/trails?page=99999999999999999999":             400,
		"/functions?q=" + strings.Repeat("a", 500):      400,
		"/functions?page=100001":                        400,
		"/functions?page=0":                             400,
		"/tables/functions?page=-1":                     400,
		"/functions?q=%00":                              400,
		"/functions?q=%ff%fe":                           400,
		"/tables/renderings/%00":                        404,
		"/tables/renderings/%ff":                        404,
		"/functions/%00@000000000000":                   404,
	}
	for target, want := range cases {
		rec := get(f.web, target)
		if rec.Code != want {
			t.Errorf("%s -> %d, want %d", target, rec.Code, want)
			continue
		}
		body := rec.Body.String()
		if !strings.Contains(rec.Header().Get("Content-Type"), "text/html") || strings.Contains(body, "SQLSTATE") || strings.Contains(body, "goroutine") {
			t.Errorf("%s: error page %q (%s)", target, rec.Header().Get("Content-Type"), body)
		}
		if strings.Contains(body, "a"+strings.Repeat("a", 200)) {
			t.Errorf("%s: the error page echoes the request", target)
		}
	}
	// A database failure is a generic 500 that names nothing.
	f.pool.Close()
	rec := get(f.web, "/tables")
	if rec.Code != 500 || strings.Contains(rec.Body.String(), "pool") || strings.Contains(rec.Body.String(), "closed") {
		t.Errorf("database failure -> %d %q", rec.Code, rec.Body.String())
	}
	// The page names the request id, the log line carries it with the real error, and the page does not.
	id := rec.Header().Get("X-Request-Id")
	if len(id) != 16 || !strings.Contains(rec.Body.String(), id) {
		t.Errorf("request id %q not on the page %q", id, rec.Body.String())
	}
	if !strings.Contains(f.logs.String(), "id="+id) || !strings.Contains(f.logs.String(), "pool") {
		t.Errorf("log %q lacks the id and the cause", f.logs.String())
	}
}

func TestStaticStylesheet(t *testing.T) {
	f := newFixture(t)
	rec := get(f.web, "/static/style.css")
	if rec.Code != 200 || !strings.HasPrefix(rec.Header().Get("Content-Type"), "text/css") || rec.Body.Len() == 0 || rec.Body.Len() > 8192 {
		t.Fatalf("stylesheet: %d %q %d bytes", rec.Code, rec.Header().Get("Content-Type"), rec.Body.Len())
	}
	for _, p := range []string{"/static/nope.css", "/static/", "/static/../go.mod", "/static/%2e%2e/go.mod", "/static/templates/home.html", "/static/style.css/x"} {
		if rec := get(f.web, p); rec.Code == 200 {
			t.Errorf("%s -> 200", p)
		}
	}
}

// The pages need no script and no external resource: the only element sources are the page and /static.
func TestNoScriptNoExternalResources(t *testing.T) {
	f := newFixture(t)
	ext := regexp.MustCompile(`(?i)(src|href|action)="(https?:)?//`)
	for _, target := range []string{"/", "/functions", "/functions/" + f.kb.String(), "/tables", "/tables/renderings", "/trails", "/trails/1"} {
		body := get(f.web, target).Body.String()
		if strings.Contains(strings.ToLower(body), "<script") || strings.Contains(strings.ToLower(body), "javascript:") ||
			strings.Contains(body, " style=") || ext.MatchString(body) {
			t.Errorf("%s has a script, an inline style or an external reference", target)
		}
	}
}

// The nav shows the signed-in address and a logout form that posts to /auth/logout.
func TestNav(t *testing.T) {
	f := newFixture(t)
	body := get(f.web, "/").Body.String()
	for _, want := range []string{signedInAs, `<form method="post" action="/auth/logout">`, `href="/functions"`, `href="/tables"`, `href="/trails"`} {
		if !strings.Contains(body, want) {
			t.Errorf("nav lacks %q", want)
		}
	}
	// Without a user the address is simply absent (the handler is always mounted behind the sign-in).
	h, _ := New(Config{Browser: browse.New(f.pool), Email: func(context.Context) (string, bool) { return "", false }})
	if strings.Contains(get(h, "/").Body.String(), signedInAs) {
		t.Error("address shown without a user")
	}
}

// ---- the front handler ----

func TestMountRouting(t *testing.T) {
	api := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "api") })
	web := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "web") })
	h := Mount(api, web)
	for _, p := range []string{"/", "/functions", "/functions/a/b@0123456789ab", "/tables", "/tables/x", "/tables/x/y", "/trails", "/trails/1",
		"/static/style.css", "/auth/login", "/auth/callback", "/auth/logout", "/auth/other"} {
		if got := get(h, p).Body.String(); got != "web" {
			t.Errorf("%s -> %s, want web", p, got)
		}
	}
	for _, p := range []string{"/v1/lookup", "/v1/store", "/v1/functions/x", "/v1/builds/1", "/v1/generate", "/v1", "/v1/", "/healthz",
		"/Functions", "/FUNCTIONS", "/functionsx", "/tablesx", "/trails.json", "/authx", "/static", "/staticx/y", "//functions", "//",
		"/v1/../functions", "/other", "/robots.txt", "/v1/%2e%2e/tables"} {
		if got := get(h, p).Body.String(); got == "web" {
			t.Errorf("%s reached the web handler", p)
		}
	}
	// Every method of a /v1 or /healthz request goes to the API untouched.
	for _, m := range []string{"GET", "POST", "PUT", "DELETE", "HEAD", "OPTIONS"} {
		for _, p := range []string{"/v1/lookup", "/healthz", "/v1/functions/x"} {
			if rec := send(h, m, p); m != "HEAD" && rec.Body.String() != "api" {
				t.Errorf("%s %s -> %q", m, p, rec.Body.String())
			}
		}
	}
}

// IsWebPath is the single definition of the web paths.
func TestIsWebPath(t *testing.T) {
	for p, want := range map[string]bool{"/": true, "/functions": true, "/functions/x": true, "/auth/login": true, "/static/a": true,
		"/v1/lookup": false, "/healthz": false, "/function": false, "": false, "/authx": false} {
		if IsWebPath(p) != want {
			t.Errorf("IsWebPath(%q) = %v", p, !want)
		}
	}
}

// The bundle tree section says why there is no tree, or what is wrong with the closure, in `burrow bundle`'s words.
func TestTreeStatesShown(t *testing.T) {
	f := newFixture(t)
	page := func() string { return get(f.web, "/functions/"+f.kb.String()).Body.String() }
	if p := page(); strings.Contains(p, "closure_not_served") || strings.Contains(p, "integrity") || strings.Contains(p, "no served go rendering") {
		t.Error("an intact bundle shows a warning")
	}
	f.exec(t, `update test_vectors set source = 'model', proposer = 'fake-model' where intent_hash = $1`, f.ka.Hash)
	if !strings.Contains(page(), "closure_not_served") {
		t.Error("an unserved helper is not reported")
	}
	f.exec(t, `update test_vectors set source = 'model', proposer = 'fake-model' where intent_hash = $1`, f.kb.Hash)
	if !strings.Contains(page(), "no served go rendering") {
		t.Error("an unconfirmed suite is not reported")
	}
	f.exec(t, `update test_vectors set source = 'caller', proposer = null`)
	f.exec(t, `update renderings set body = body || '// tampered' where intent_hash = $1 and version = 1`, f.ka.Hash)
	p := page()
	if !strings.Contains(p, "fails its integrity checks") || strings.Contains(p, "tampered") {
		t.Errorf("a corrupt closure is not reported, or the page quotes stored text")
	}
}
