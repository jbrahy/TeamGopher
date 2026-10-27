package ui

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"flag"
	"html/template"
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
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/TeamGopher/burrow/catalog"
	"github.com/TeamGopher/burrow/contract"
	"github.com/TeamGopher/burrow/gate"
	"github.com/TeamGopher/burrow/web/auth"
	"github.com/TeamGopher/burrow/web/browse"
)

var update = flag.Bool("update", false, "rewrite the golden files")

const wantCSP = "default-src 'self'; frame-ancestors 'none'; form-action 'self'; base-uri 'none'"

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
		"about":            "/about",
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
		for k, want := range map[string]string{"Content-Security-Policy": wantCSP, "X-Content-Type-Options": "nosniff",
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
	if rec.Code != 200 || !strings.HasPrefix(rec.Header().Get("Content-Type"), "text/css") || rec.Body.Len() == 0 || rec.Body.Len() > 16384 {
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
	for _, want := range []string{signedInAs, `<form method="post" action="/auth/logout">`, `href="/about"`, `href="/functions"`, `href="/tables"`, `href="/trails"`} {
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
	h := Mount(api, web, nil)
	for _, p := range []string{"/", "/about", "/functions", "/functions/a/b@0123456789ab", "/tables", "/tables/x", "/tables/x/y", "/trails", "/trails/1",
		"/static/style.css", "/auth/login", "/auth/callback", "/auth/logout", "/auth/other"} {
		if got := get(h, p).Body.String(); got != "web" {
			t.Errorf("%s -> %s, want web", p, got)
		}
	}
	for _, p := range []string{"/v1/lookup", "/v1/store", "/v1/functions/x", "/v1/builds/1", "/v1/generate", "/v1", "/v1/", "/healthz",
		"/Functions", "/FUNCTIONS", "/About", "/aboutx", "/functionsx", "/tablesx", "/trails.json", "/authx", "/static", "/staticx/y", "//functions", "//",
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
	for p, want := range map[string]bool{"/": true, "/about": true, "/functions": true, "/functions/x": true, "/auth/login": true, "/static/a": true,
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

// ---- everything the web paths answer carries the headers, and one access-log line each ----

func fakeAuth(t *testing.T) *auth.Auth {
	t.Helper()
	a, err := auth.New(auth.Config{ClientID: "fake-client-id.example.test", ClientSecret: "fake-client-secret", SessionSecret: strings.Repeat("s", 40),
		PublicURL: "https://burrow.example.test", AllowedDomain: "example.org"}, auth.Options{})
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func TestHeadersOnEveryWebResponse(t *testing.T) {
	f := newFixture(t)
	api := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "api") })
	h := Mount(api, fakeAuth(t).Handler(f.web), nil)
	type req struct {
		method, target string
		hdr            map[string]string
	}
	html := map[string]string{"Accept": "text/html"}
	for name, rq := range map[string]req{
		"login redirect":          {"GET", "/auth/login", nil},
		"browser, no session":     {"GET", "/functions", html},
		"non-browser, no session": {"GET", "/functions", nil},
		"home, no session":        {"GET", "/", html},
		"static, no session":      {"GET", "/static/style.css", nil},
		"callback without cookie": {"GET", "/auth/callback?code=c&state=s", nil},
		"callback with an error":  {"GET", "/auth/callback?error=access_denied", nil},
		"logout":                  {"POST", "/auth/logout", nil},
		"logout from elsewhere":   {"POST", "/auth/logout", map[string]string{"Origin": "https://evil.example.test"}},
		"logout by GET":           {"GET", "/auth/logout", nil},
		"login by POST":           {"POST", "/auth/login", nil},
		"unknown auth path":       {"GET", "/auth/nothing", nil},
		"auth prefix":             {"GET", "/auth/", nil},
		"post to a page":          {"POST", "/functions", nil},
	} {
		r := httptest.NewRequest(rq.method, rq.target, nil)
		for k, v := range rq.hdr {
			r.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		if rec.Body.String() == "api" {
			t.Errorf("%s reached the API", name)
			continue
		}
		for k, want := range map[string]string{"Content-Security-Policy": wantCSP, "X-Content-Type-Options": "nosniff",
			"Referrer-Policy": "no-referrer", "X-Frame-Options": "DENY", "Cache-Control": "no-store"} {
			if got := rec.Header().Get(k); got != want {
				t.Errorf("%s (%d): %s = %q, want %q", name, rec.Code, k, got, want)
			}
		}
		if len(rec.Header().Get("X-Request-Id")) != 16 {
			t.Errorf("%s: request id %q", name, rec.Header().Get("X-Request-Id"))
		}
	}
	// The API's own answers carry none of it.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/v1/lookup", nil))
	if rec.Header().Get("Content-Security-Policy") != "" || rec.Header().Get("X-Request-Id") != "" || rec.Body.String() != "api" {
		t.Errorf("the API response was touched: %v", rec.Header())
	}
}

type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func TestAccessLog(t *testing.T) {
	f := newFixture(t)
	var logs lockedBuffer
	api := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "api") })
	h := Mount(api, f.web, log.New(&logs, "", 0))
	get(h, "/functions?q=SEARCHSECRET&page=1")
	get(h, "/auth/callback?code=THEONETIMECODE&state=THESTATE")
	get(h, "/trails/1")
	get(h, "/functions/%0Aweb:%20GET%20%22/forged%22%20200%200ms%20id=x%20user=%22evil@x%22")
	get(h, "/v1/lookup")
	req := httptest.NewRequest("GET", "/tables", nil)
	req.Header.Set("Cookie", "__Host-burrow_session=SESSIONCOOKIEVALUE")
	req.Header.Set("Authorization", "Bearer BEARERVALUE")
	h.ServeHTTP(httptest.NewRecorder(), req)
	out := logs.String()
	for _, secret := range []string{"SEARCHSECRET", "THEONETIMECODE", "THESTATE", "SESSIONCOOKIEVALUE", "BEARERVALUE", "code=", "q="} {
		if strings.Contains(out, secret) {
			t.Errorf("the access log holds %q:\n%s", secret, out)
		}
	}
	lines := strings.Split(strings.TrimSuffix(out, "\n"), "\n")
	if len(lines) != 5 { // five web requests; the API request is not logged by Mount
		t.Fatalf("%d log lines for 5 web requests:\n%s", len(lines), out)
	}
	re := regexp.MustCompile(`^web: (GET|POST) "(?:[^"\\]|\\.)*" \d{3} \d+ms id=[0-9a-f]{16} user=("(?:[^"\\]|\\.)*"|-)$`)
	for _, l := range lines {
		if !re.MatchString(l) {
			t.Errorf("malformed log line %q", l)
		}
	}
	if !strings.Contains(lines[0], `"/functions"`) || !strings.Contains(lines[0], `user="`+signedInAs+`"`) || !strings.Contains(lines[0], " 200 ") {
		t.Errorf("first line %q", lines[0])
	}
	if !strings.Contains(lines[3], `\n`) || strings.Count(out, "forged") != 1 {
		t.Errorf("the newline in the path was not quoted: %q", lines[3])
	}
	// A request id in the log is the one the client got in X-Request-Id.
	rec := get(h, "/")
	id := rec.Header().Get("X-Request-Id")
	if !strings.Contains(logs.String(), "id="+id) {
		t.Errorf("id %s not in the log", id)
	}
}

// ---- busy, params, big values, caps ----

func TestBusyPage(t *testing.T) {
	f := newFixture(t)
	b := browse.New(f.pool)
	b.MaxConcurrent = 1
	h, err := New(Config{Browser: b, Logger: log.New(io.Discard, "", 0),
		Email: func(context.Context) (string, bool) { return signedInAs, true }})
	if err != nil {
		t.Fatal(err)
	}
	// Hold the only slot: a request blocks on a table lock.
	lock, err := f.pool.Begin(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := lock.Exec(context.Background(), `lock table functions in access exclusive mode`); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	wg.Add(1)
	go func() { defer wg.Done(); get(h, "/functions") }()
	// Wait until the first request is queued behind the lock, holding the slot.
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		var waiting int
		f.pool.QueryRow(context.Background(), `select count(*) from pg_locks where not granted`).Scan(&waiting)
		if waiting > 0 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	rec := get(h, "/tables/functions")
	if rec.Code != 503 || rec.Header().Get("Retry-After") == "" || !strings.Contains(rec.Body.String(), "busy") {
		t.Errorf("a request while the slot is held: %d %q retry-after %q", rec.Code, rec.Body.String(), rec.Header().Get("Retry-After"))
	}
	lock.Rollback(context.Background())
	wg.Wait()
	if rec := get(h, "/functions"); rec.Code != 200 {
		t.Errorf("after release: %d", rec.Code)
	}
}

func TestParamMessages(t *testing.T) {
	f := newFixture(t)
	for target, want := range map[string]string{
		"/tables/functions?size=500": "size must be a whole number from 1 to 100",
		"/tables/functions?size=abc": "size must be a whole number from 1 to 100",
		"/tables/functions?page=0":   "page must be a whole number from 1 to 100000",
		"/functions?page=100001":     "page must be a whole number from 1 to 100000",
	} {
		rec := get(f.web, target)
		if rec.Code != 400 || !strings.Contains(rec.Body.String(), want) {
			t.Errorf("%s -> %d %q, want %q", target, rec.Code, rec.Body.String(), want)
		}
		if strings.Contains(rec.Body.String(), "1000000") {
			t.Errorf("%s: the old limit is in the message", target)
		}
	}
}

func TestLargeJSONShownOnce(t *testing.T) {
	f := newFixture(t)
	marker := "BIGMARKER"
	big := `[{"input":["` + strings.Repeat("x", 20000) + marker + `"]}]`
	f.exec(t, `update test_vectors set vectors = $2::jsonb where intent_hash = $1`, f.kb.Hash, big)
	page := get(f.web, "/functions/"+f.kb.String()).Body.String()
	if n := strings.Count(page, marker); n != 1 {
		t.Errorf("a large vector set appears %d times, want once", n)
	}
	if !strings.Contains(page, "not pretty-printed") {
		t.Error("the large value is not marked as shown raw")
	}
	// A small value is still shown twice (pretty and raw).
	small := get(f.web, "/functions/"+f.ka.String()).Body.String()
	if strings.Count(small, "&#34;input&#34;") < 2 {
		t.Error("a small value lost its pretty or raw copy")
	}
}

func TestMoreRenderingsNote(t *testing.T) {
	f := newFixture(t)
	f.exec(t, `insert into renderings (intent_hash, lang, version, body, content_hash, behavior_hash, status)
		select $1, 'py', g, 'x', $2, $3, 'candidate' from generate_series(1, 60) g`, f.ka.Hash, sha("x"), hashBehavior)
	page := get(f.web, "/functions/"+f.ka.String()).Body.String()
	if !strings.Contains(page, "more renderings exist; the first 50 are shown") || strings.Count(page, `<section class="rendering">`) != 50 {
		t.Errorf("sections: %d", strings.Count(page, `<section class="rendering">`))
	}
}

func TestHomeAndTrailCounts(t *testing.T) {
	f := newFixture(t)
	f.exec(t, `insert into lookup_trails (request_id, intent_hash, intent_path, result, reason, candidates, sandbox_runs, duration_ms, trail, request_contract)
		select to_char(g, 'FM0000000000000000'), $1, $2, 'miss', 'no_candidate', 0, 0, 1, '{}'::jsonb, '{}'::jsonb from generate_series(1, $3::int) g`,
		f.kb.Hash, f.kb.Path, browse.TrailCountCap+5)
	home := get(f.web, "/").Body.String()
	if n := strings.Count(home, `href="/trails/`); n != 10 {
		t.Errorf("home lists %d trails, want exactly 10", n)
	}
	if !strings.Contains(get(f.web, "/trails").Body.String(), "10000+ total") {
		t.Error("the capped trail count is not marked")
	}
}

// A 500's log line quotes the path, so a newline in it cannot forge a second line.
func TestErrorLogQuotesPath(t *testing.T) {
	f := newFixture(t)
	f.pool.Close() // every query now fails
	rec := get(f.web, "/functions/%0Aweb:%20GET%20%22/forged%22@000000000000")
	if rec.Code != 500 {
		t.Fatalf("status %d", rec.Code)
	}
	out := f.logs.String()
	if strings.Count(out, "\n") != 1 || !strings.Contains(out, `\n`) || strings.Contains(out, "\nweb:") {
		t.Errorf("the log line was forged or not quoted: %q", out)
	}
}

func TestCappedCountsShown(t *testing.T) {
	f := newFixture(t)
	f.exec(t, `insert into lookup_trails (request_id, intent_hash, intent_path, result, reason, candidates, sandbox_runs, duration_ms, trail, request_contract)
		select to_char(g, 'FM0000000000000000'), $1, $2, 'miss', 'no_candidate', 0, 0, 1, '{}'::jsonb, '{}'::jsonb from generate_series(1, $3::int) g`,
		f.kb.Hash, f.kb.Path, browse.TableCountCap+5)
	f.exec(t, `analyze lookup_trails`)
	if !strings.Contains(get(f.web, "/").Body.String(), "10000+") || !strings.Contains(get(f.web, "/tables").Body.String(), "10000+") {
		t.Error("the capped table count is not marked on the home and tables pages")
	}
	page := get(f.web, "/tables/lookup_trails").Body.String()
	if !strings.Contains(page, "10000+ total, about 100") {
		t.Errorf("the table page does not show the cap and the estimate: %q", page[strings.Index(page, "page 1"):][:80])
	}
}

func TestBodyOmittedNote(t *testing.T) {
	f := newFixture(t)
	f.exec(t, `insert into renderings (intent_hash, lang, version, body, content_hash, behavior_hash, status)
		select $1, 'py', g, repeat('z', 1000000), $2, $3, 'candidate' from generate_series(1, 12) g`, f.ka.Hash, sha("z"), hashBehavior)
	page := get(f.web, "/functions/"+f.ka.String()).Body.String()
	if !strings.Contains(page, "this page already holds the most code it reads") {
		t.Error("a body past the page budget is not explained")
	}
	if len(page) > 12<<20 {
		t.Errorf("the page is %d bytes", len(page))
	}
}

// Every page, the error pages included, can be read on a phone and has its stylesheet.
func TestEveryPageHasViewportAndStylesheet(t *testing.T) {
	f := newFixture(t)
	pages := []string{"/", "/functions", "/functions?q=zzz", "/functions/" + f.kb.String(), "/functions/" + f.ka.String(), "/tables",
		"/tables/functions", "/tables/renderings", "/tables/renderings/" + url.PathEscape(rowIDOfLongBody(t, f)), "/trails", "/trails/1", "/trails/2",
		"/nope", "/tables/nope", "/functions?page=abc", "/trails/999"}
	for _, p := range pages {
		body := get(f.web, p).Body.String()
		for _, want := range []string{`<meta name="viewport" content="width=device-width, initial-scale=1">`, `<link rel="stylesheet" href="/static/style.css">`, `<html lang="en">`} {
			if !strings.Contains(body, want) {
				t.Errorf("%s lacks %s", p, want)
			}
		}
	}
	css := get(f.web, "/static/style.css").Body.String()
	for _, want := range []string{"prefers-color-scheme: dark", "max-width: 40rem", "min-height: 44px", "overflow-wrap", "position: sticky"} {
		if !strings.Contains(css, want) {
			t.Errorf("the stylesheet lacks %q", want)
		}
	}
	if strings.Contains(css, "@import") || strings.Contains(css, "url(") {
		t.Error("the stylesheet loads something from outside itself")
	}
}

// Short names and numbers are never cut mid-word: the stylesheet only lets free text and hashes wrap.
func TestTablesPageIsCards(t *testing.T) {
	f := newFixture(t)
	body := get(f.web, "/tables").Body.String()
	if strings.Contains(body, "<table") {
		t.Error("the tables list is still an HTML table")
	}
	for _, want := range []string{`<ul class="cards">`, `<a class="card-title" href="/tables/builds">Builds</a>`, `<span class="badge">0 rows</span>`, `table name: builds`, `class="cols small muted"`} {
		if !strings.Contains(body, want) {
			t.Errorf("tables page lacks %q", want)
		}
	}
	rows := get(f.web, "/tables/renderings").Body.String()
	for _, want := range []string{`class="scroll"`, `data-label="intent_hash"`, `class="first"`, `class="btn off">Previous`, `Page 1 of 1`} {
		if !strings.Contains(rows, want) {
			t.Errorf("rows page lacks %q", want)
		}
	}
}

// ---- plain-language text ----

func allPages(t *testing.T, f *fixture) []string {
	t.Helper()
	return []string{"/", "/about", "/functions", "/functions?q=zzz", "/functions/" + f.kb.String(), "/functions/" + f.ka.String(), "/tables",
		"/tables/functions", "/tables/renderings", "/tables/lookup_trails", "/tables/renderings/" + url.PathEscape(rowIDOfLongBody(t, f)), "/trails", "/trails/1", "/trails/2",
		"/nope", "/tables/nope", "/functions?page=abc", "/trails/999"}
}

// Every page, the error pages included, opens with a visible "About this page" paragraph (no script, no hidden panel).
func TestEveryPageHasAboutParagraph(t *testing.T) {
	f := newFixture(t)
	for _, p := range allPages(t, f) {
		body := get(f.web, p).Body.String()
		if !strings.Contains(body, `<section class="about-page" aria-label="About this page">`) || !strings.Contains(body, "About this page") {
			t.Errorf("%s has no About this page paragraph", p)
		}
		i, j := strings.Index(body, `class="about-page"`), strings.Index(body, "<h1")
		if i < 0 || j < 0 || i > j+400 {
			t.Errorf("%s: the About this page paragraph is not at the top of the page", p)
		}
	}
}

// /about is behind the sign-in like every other page: a browser is sent to sign in, anything else gets 401.
func TestAboutIsBehindSignIn(t *testing.T) {
	f := newFixture(t)
	api := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "api") })
	h := Mount(api, fakeAuth(t).Handler(f.web), nil)
	rec := send2(h, "GET", "/about", map[string]string{"Accept": "text/html"})
	if rec.Code != http.StatusFound || rec.Header().Get("Location") != "/auth/login" || strings.Contains(rec.Body.String(), "About Burrow") {
		t.Errorf("browser: %d %q", rec.Code, rec.Header().Get("Location"))
	}
	if rec := send2(h, "GET", "/about", nil); rec.Code != http.StatusUnauthorized || strings.Contains(rec.Body.String(), "About Burrow") {
		t.Errorf("not a browser: %d", rec.Code)
	}
	if rec := send2(h, "POST", "/about", nil); rec.Code == 200 {
		t.Errorf("POST /about: %d", rec.Code)
	}
}

func send2(h http.Handler, method, target string, hdr map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, target, nil)
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

var hrefRE = regexp.MustCompile(`href="([^"]*)"`)

// Every link on every page goes somewhere that exists, and every #fragment names an id on its target page.
func TestInternalLinksWork(t *testing.T) {
	f := newFixture(t)
	about := get(f.web, "/about").Body.String()
	ids := func(body string) map[string]bool {
		out := map[string]bool{}
		for _, m := range regexp.MustCompile(`id="([^"]+)"`).FindAllStringSubmatch(body, -1) {
			out[m[1]] = true
		}
		return out
	}
	aboutIDs := ids(about)
	checked := map[string]bool{}
	for _, page := range allPages(t, f) {
		body := get(f.web, page).Body.String()
		own := ids(body)
		for _, m := range hrefRE.FindAllStringSubmatch(body, -1) {
			href := strings.ReplaceAll(m[1], "&amp;", "&")
			switch {
			case href == "" || strings.HasPrefix(href, "/auth/") || strings.HasPrefix(href, "/static/"):
				continue
			case strings.HasPrefix(href, "#"):
				if !own[href[1:]] {
					t.Errorf("%s: the link %s has no target on the page", page, href)
				}
				continue
			case !strings.HasPrefix(href, "/"):
				t.Errorf("%s: the link %q is not a path on this site", page, href)
				continue
			}
			path, frag, _ := strings.Cut(href, "#")
			if frag != "" && path == "/about" && !aboutIDs[frag] {
				t.Errorf("%s: the link %s names an id that /about does not have", page, href)
			}
			if checked[path] {
				continue
			}
			checked[path] = true
			if rec := get(f.web, path); rec.Code != 200 {
				t.Errorf("%s: the link %s answers %d", page, path, rec.Code)
			}
		}
	}
	if len(checked) < 15 {
		t.Errorf("only %d distinct links were followed", len(checked))
	}
}

// The glossary on /about defines every term a badge can show, and every term it defines is used on the page's own
// anchors: each id is unique and the badge words on the other pages are among them.
func TestAboutGlossaryAndBadgeTerms(t *testing.T) {
	f := newFixture(t)
	about := get(f.web, "/about").Body.String()
	for _, g := range glossary {
		if !strings.Contains(about, `id="term-`+g.ID+`"`) || !strings.Contains(about, g.Meaning[:20]) {
			t.Errorf("/about does not show the glossary entry %s", g.ID)
		}
	}
	ids := glossaryTerms()
	badge := regexp.MustCompile(`class="badge[^"]*" title="([a-z_]+)[:,]`)
	for _, p := range []string{"/", "/functions", "/functions/" + f.kb.String(), "/functions/" + f.ka.String(), "/trails", "/trails/1"} {
		for _, m := range badge.FindAllStringSubmatch(get(f.web, p).Body.String(), -1) {
			if !ids[m[1]] {
				t.Errorf("%s: the badge term %q is not in the glossary", p, m[1])
			}
		}
	}
	for _, want := range []string{"What Burrow is", "Why it exists", "four steps", "never hands back the wrong piece", "read-only window", "Glossary"} {
		if !strings.Contains(about, want) {
			t.Errorf("/about lacks %q", want)
		}
	}
}

// Badges carry the plain meaning twice: in a title attribute and as small visible text, so it works on a phone.
func TestBadgesExplainThemselves(t *testing.T) {
	f := newFixture(t)
	d := get(f.web, "/functions/"+f.ka.String()).Body.String()
	for _, want := range []string{`title="verified: tested and trusted"`, `>tested and trusted</span>`, `title="candidate: proposed, not yet trusted"`, `>proposed, not yet trusted</span>`} {
		if !strings.Contains(d, want) {
			t.Errorf("function page lacks %q", want)
		}
	}
	if !strings.Contains(get(f.web, "/functions").Body.String(), `title="candidate: proposed, not yet trusted"`) {
		t.Error("the list badges have no title")
	}
	trails := get(f.web, "/trails").Body.String()
	for _, want := range []string{`title="miss, no_candidate: nothing suitable to try`, "nothing suitable to try", `title="hit: a stored piece passed all of the asker&#39;s tests and was handed back"`, "How to read a lookup"} {
		if !strings.Contains(trails, want) {
			t.Errorf("trails page lacks %q", want)
		}
	}
	for reason, text := range reasonCopy {
		if !strings.Contains(trails, template.HTMLEscapeString(text)) {
			t.Errorf("the legend does not explain %s", reason)
		}
	}
}

// The table pages say what the table is and what each column means, on narrow and wide screens, and the tables list
// puts a plain description on every card.
func TestTablePagesDescribeThemselves(t *testing.T) {
	f := newFixture(t)
	list := get(f.web, "/tables").Body.String()
	for name, c := range tableCopies {
		if !strings.Contains(list, template.HTMLEscapeString(c.Blurb)) || !strings.Contains(list, ">"+c.Label+"</a>") {
			t.Errorf("the tables list does not describe %s", name)
		}
	}
	for _, c := range browse.Whitelist() {
		page := get(f.web, "/tables/"+c.Name).Body.String()
		if !strings.Contains(page, `<details class="colhelp"`) || !strings.Contains(page, `class="colhelp-wide"`) || !strings.Contains(page, "What the columns mean") {
			t.Errorf("/tables/%s has no column guide", c.Name)
		}
		for _, col := range c.Columns {
			if !strings.Contains(page, template.HTMLEscapeString(columnCopies[c.Name][col])) {
				t.Errorf("/tables/%s does not explain the column %s", c.Name, col)
			}
		}
		if !strings.Contains(page, template.HTMLEscapeString(tableCopies[c.Name].Blurb)) {
			t.Errorf("/tables/%s does not say what the table is", c.Name)
		}
	}
	row := get(f.web, "/tables/functions/"+f.ka.Hash).Body.String()
	if !strings.Contains(row, template.HTMLEscapeString(columnCopies["functions"]["intent_hash"])) {
		t.Error("the row page does not explain its columns")
	}
}

// The function page uses plain headings, each with a one-line explanation, and keeps the technical values.
func TestFunctionPagePlainHeadings(t *testing.T) {
	f := newFixture(t)
	body := get(f.web, "/functions/"+f.kb.String()).Body.String()
	for _, want := range []string{"<h2>What it is meant to do</h2>", "<h2>The tests it must pass</h2>", "<h2>The code</h2>", "<h2>It builds on</h2>", "<h2>Used by</h2>",
		"<h4>Parts it uses</h4>", "<details><summary>raw</summary>", "bundle version", "pinned_by 0"} {
		if !strings.Contains(body, want) {
			t.Errorf("function page lacks %q", want)
		}
	}
	prov := get(f.web, "/functions/"+f.ka.String()).Body.String()
	if !strings.Contains(prov, "<h4>Where it came from</h4>") {
		t.Error("the provenance section is not titled Where it came from")
	}
	if strings.Count(body, `class="explain`) < 5 {
		t.Error("the headings do not each carry an explanation")
	}
}

// The home page has its intro, plain count labels with one-line meanings, and the lookups explained.
func TestHomeIsPlain(t *testing.T) {
	f := newFixture(t)
	body := get(f.web, "/").Body.String()
	for _, want := range []string{"Burrow is a library of small, tested pieces of code", `href="/about"`, "What is in the library", "Functions", "Code versions", "Test sets", "Lookups",
		"The pieces the library knows about", "A lookup is a question someone asked Burrow", "read-only window"} {
		if !strings.Contains(body, want) {
			t.Errorf("home lacks %q", want)
		}
	}
}
