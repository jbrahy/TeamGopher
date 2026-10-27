// Package ui is the read-only HTML interface to the catalog (burrow.example.org): server-rendered pages from
// html/template (every value escaped), one embedded stylesheet, no script. It reads through web/browse, so every
// query is a READ ONLY transaction over a fixed table whitelist, and it has no write path. The handler returned by
// New does not check sign-in: it is mounted behind web/auth (auth.Handler) by Mount's caller.
package ui

import (
	"bytes"
	"context"
	"crypto/rand"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io/fs"
	"log"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/TeamGopher/burrow/web/browse"
)

//go:embed templates/*.html
var templateFS embed.FS

//go:embed static/style.css
var staticFS embed.FS

const requestTimeout = 20 * time.Second

// Config is what the web handler needs. Email names the signed-in user for the nav bar (auth.Email in production).
type Config struct {
	Browser *browse.Browser
	Logger  *log.Logger
	Email   func(context.Context) (string, bool)
}

type handler struct {
	b     *browse.Browser
	log   *log.Logger
	email func(context.Context) (string, bool)
	pages map[string]*template.Template
	mux   *http.ServeMux
}

var funcs = template.FuncMap{
	"pretty":   pretty,
	"ts":       func(t time.Time) string { return t.UTC().Format("2006-01-02 15:04:05Z") },
	"tsp":      func(t *time.Time) string { return t.UTC().Format("2006-01-02 15:04:05Z") },
	"fnURL":    func(key string) string { return (&url.URL{Path: "/functions/" + key}).EscapedPath() },
	"tableURL": func(name string) string { return "/tables/" + url.PathEscape(name) },
	"rowURL":   func(table, id string) string { return "/tables/" + url.PathEscape(table) + "/" + url.PathEscape(id) },
	"trailURL": func(id int64) string { return "/trails/" + strconv.FormatInt(id, 10) },
	"label": func(table string) string {
		if c, ok := tableCopies[table]; ok {
			return c.Label
		}
		return table
	},
	"blurb":      func(table string) string { return tableCopies[table].Blurb },
	"colDesc":    func(table, col string) string { return columnCopies[table][col] },
	"statusText": func(s string) string { return statusCopy[s] },
	"resultText": func(s string) string { return resultCopy[s] },
	"reasonText": func(s string) string { return reasonCopy[s] },
	"rowWord": func(n int64, capped bool) string {
		if n == 1 && !capped {
			return "row"
		}
		return "rows"
	},
}

// pretty indents JSON text; text that is not valid JSON is returned as it is.
func pretty(s string) string {
	var b bytes.Buffer
	if json.Indent(&b, []byte(s), "", "  ") != nil {
		return s
	}
	return b.String()
}

// New returns the web handler: the pages, the stylesheet and the security headers. Only GET and HEAD are served.
func New(cfg Config) (http.Handler, error) {
	if cfg.Browser == nil {
		return nil, errors.New("web ui needs a browser")
	}
	h := &handler{b: cfg.Browser, log: cfg.Logger, email: cfg.Email, pages: map[string]*template.Template{}}
	if h.log == nil {
		h.log = log.New(discard{}, "", 0)
	}
	if h.email == nil {
		h.email = func(context.Context) (string, bool) { return "", false }
	}
	base, err := template.New("layout.html").Funcs(funcs).ParseFS(templateFS, "templates/layout.html", "templates/partials.html")
	if err != nil {
		return nil, fmt.Errorf("parse templates: %w", err)
	}
	for _, name := range []string{"home", "about", "functions", "function", "tables", "table", "row", "trails", "error"} {
		c, err := base.Clone()
		if err != nil {
			return nil, err
		}
		if _, err := c.ParseFS(templateFS, "templates/"+name+".html"); err != nil {
			return nil, fmt.Errorf("parse %s: %w", name, err)
		}
		h.pages[name] = c
	}
	h.mux = http.NewServeMux()
	h.mux.HandleFunc("/{$}", readOnly(h.home))
	h.mux.HandleFunc("/about", readOnly(h.about))
	h.mux.HandleFunc("/functions", readOnly(h.functions))
	h.mux.HandleFunc("/functions/{key...}", readOnly(h.function))
	h.mux.HandleFunc("/tables", readOnly(h.tables))
	h.mux.HandleFunc("/tables/{name}", readOnly(h.table))
	h.mux.HandleFunc("/tables/{name}/{id}", readOnly(h.row))
	h.mux.HandleFunc("/trails", readOnly(h.trails))
	h.mux.HandleFunc("/trails/{id}", readOnly(h.trail))
	h.mux.HandleFunc("/static/{file}", readOnly(h.static))
	h.mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) { h.fail(w, r, http.StatusNotFound, "page not found") })
	return h, nil
}

type ctxKey struct{}

// logKey carries the access-log record Mount makes for a request; the page handler fills in the signed-in user.
type logKey struct{}

type logInfo struct{ email string }

// requestID returns the id the handler gave the request.
func requestID(ctx context.Context) string {
	id, _ := ctx.Value(ctxKey{}).(string)
	return id
}

type discard struct{}

func (discard) Write(p []byte) (int, error) { return len(p), nil }

// SetSecurityHeaders puts the headers every web response carries, whatever produced it.
func SetSecurityHeaders(h http.Header) {
	h.Set("Content-Security-Policy", "default-src 'self'; frame-ancestors 'none'; form-action 'self'; base-uri 'none'")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("X-Frame-Options", "DENY")
	h.Set("Cache-Control", "no-store")
}

// newRequestID returns 16 hex characters.
func newRequestID() string {
	var raw [8]byte
	_, _ = rand.Read(raw[:])
	return hex.EncodeToString(raw[:])
}

// ServeHTTP sets the security headers, gives the request an id (unless Mount already did) and routes.
func (h *handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	SetSecurityHeaders(w.Header())
	ctx := r.Context()
	if requestID(ctx) == "" {
		id := newRequestID()
		w.Header().Set("X-Request-Id", id)
		ctx = context.WithValue(ctx, ctxKey{}, id)
	}
	if li, ok := ctx.Value(logKey{}).(*logInfo); ok {
		li.email, _ = h.email(ctx)
	}
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	h.mux.ServeHTTP(w, r.WithContext(ctx))
}

// readOnly answers anything but GET and HEAD with 405.
func readOnly(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		next(w, r)
	}
}

type pageData struct {
	Title string
	Email string
	D     any
}

// render executes the page into a buffer first, so a template failure is a clean 500 and not a half page.
func (h *handler) render(w http.ResponseWriter, r *http.Request, status int, page, title string, data any) {
	email, _ := h.email(r.Context())
	var buf bytes.Buffer
	if err := h.pages[page].ExecuteTemplate(&buf, "layout.html", pageData{Title: title, Email: email, D: data}); err != nil {
		h.log.Printf("web: id=%s render %s: %v", requestID(r.Context()), page, err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	if r.Method != http.MethodHead {
		_, _ = w.Write(buf.Bytes())
	}
}

type errorData struct {
	Status  int
	Text    string
	Message string
}

// fail writes a plain error page. The message is fixed text, never the request or an internal error.
func (h *handler) fail(w http.ResponseWriter, r *http.Request, status int, message string) {
	h.render(w, r, status, "error", fmt.Sprintf("%d", status), errorData{Status: status, Text: http.StatusText(status), Message: message})
}

// problem maps an error from the browser or from parameter parsing to an error page.
func (h *handler) problem(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, browse.ErrNotFound), errors.Is(err, browse.ErrUnknownTable):
		h.fail(w, r, http.StatusNotFound, "not found")
	case errors.Is(err, browse.ErrBusy):
		w.Header().Set("Retry-After", "2")
		h.fail(w, r, http.StatusServiceUnavailable, "busy, try again in a moment")
	case errors.Is(err, browse.ErrBadRequest):
		h.fail(w, r, http.StatusBadRequest, strings.TrimPrefix(err.Error(), browse.ErrBadRequest.Error()+": "))
	default:
		// Never the error text: it can name tables, queries or a connection. It goes to the log with the request id,
		// and the page gives the id so an operator can find the line.
		id := requestID(r.Context())
		h.log.Printf("web: id=%s %s %q: %v", id, r.Method, r.URL.Path, err)
		h.fail(w, r, http.StatusInternalServerError, "internal error, request id "+id)
	}
}

// intParam reads a whole-number query parameter from 1 to max, def when it is absent.
func intParam(r *http.Request, name string, def, max int) (int, error) {
	v := r.URL.Query().Get(name)
	if v == "" {
		return def, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 1 || n > max {
		return 0, fmt.Errorf("%w: %s must be a whole number from 1 to %d", browse.ErrBadRequest, name, max)
	}
	return n, nil
}

type pager struct {
	Prev, Next string
	Page       int
	Pages      int // the last page; 0 when the count is capped and the end is not known
	Total      int64
	Capped     bool  // the count stops at Total
	Estimate   int64 // with Capped: the planner's estimate of the whole count, 0 when unknown
}

func newPager(base string, q url.Values, page, size int, hasNext bool, total int64, capped bool) pager {
	link := func(p int) string {
		v := url.Values{}
		for k, vs := range q {
			v[k] = vs
		}
		v.Set("page", strconv.Itoa(p))
		return base + "?" + v.Encode()
	}
	p := pager{Page: page, Total: total, Capped: capped}
	if !capped && size > 0 {
		p.Pages = int((total + int64(size) - 1) / int64(size))
		if p.Pages < 1 {
			p.Pages = 1
		}
	}
	if page > 1 {
		p.Prev = link(page - 1)
	}
	if hasNext {
		p.Next = link(page + 1)
	}
	return p
}

// ---- pages ----

// readingOrder is the order the home and tables pages list the tables in: the main ones first, then the supporting ones.
var readingOrder = []string{"functions", "renderings", "test_vectors", "lookup_trails", "rendering_helpers", "rendering_provenance",
	"builds", "build_attempts", "verifier_verdicts", "schema_migrations"}

// inReadingOrder returns ts sorted by readingOrder; a table not in the list goes last, in its given order.
func inReadingOrder(ts []browse.TableInfo) []browse.TableInfo {
	rank := map[string]int{}
	for i, n := range readingOrder {
		rank[n] = i
	}
	out := append([]browse.TableInfo(nil), ts...)
	sort.SliceStable(out, func(i, j int) bool {
		ri, iok := rank[out[i].Name]
		rj, jok := rank[out[j].Name]
		switch {
		case iok && jok:
			return ri < rj
		case iok:
			return true
		default:
			return false
		}
	})
	return out
}

func (h *handler) home(w http.ResponseWriter, r *http.Request) {
	ts, err := h.b.Tables(r.Context())
	if err != nil {
		h.problem(w, r, err)
		return
	}
	tr, err := h.b.LastTrails(r.Context(), 10)
	if err != nil {
		h.problem(w, r, err)
		return
	}
	h.render(w, r, 200, "home", "Catalog", struct {
		Tables []browse.TableInfo
		Trails []browse.TrailRow
	}{inReadingOrder(ts), tr})
}

func (h *handler) about(w http.ResponseWriter, r *http.Request) {
	h.render(w, r, 200, "about", "About", struct{ Glossary []glossaryEntry }{glossary})
}

func (h *handler) functions(w http.ResponseWriter, r *http.Request) {
	page, err := intParam(r, "page", 1, browse.MaxPage)
	if err != nil {
		h.problem(w, r, err)
		return
	}
	q := r.URL.Query().Get("q")
	pg, err := h.b.Functions(r.Context(), q, page)
	if err != nil {
		h.problem(w, r, err)
		return
	}
	keep := url.Values{}
	if q != "" {
		keep.Set("q", q)
	}
	h.render(w, r, 200, "functions", "Functions", struct {
		Search string
		Rows   []browse.FunctionRow
		Pager  pager
	}{q, pg.Rows, newPager("/functions", keep, pg.Page, pg.PageSize, pg.HasNext, pg.Total, false)})
}

// largeJSON is the size above which a JSON value is shown once, raw and collapsed, and not also pretty-printed.
const largeJSON = 16 << 10

type jsonView struct {
	Text      string
	Truncated bool
	Limit     int
	Large     bool
}

func newJSONView(text string, truncated bool) jsonView {
	return jsonView{Text: text, Truncated: truncated, Limit: browse.RowCellLimit, Large: len(text) > largeJSON}
}

func (h *handler) function(w http.ResponseWriter, r *http.Request) {
	d, err := h.b.FunctionDetail(r.Context(), r.PathValue("key"))
	if err != nil {
		h.problem(w, r, err)
		return
	}
	h.render(w, r, 200, "function", d.Key, struct {
		F        browse.FunctionDetail
		Contract jsonView
		Vectors  jsonView
		Limit    int
	}{d, newJSONView(d.Contract, d.ContractTruncated),
		newJSONView(d.Suite.Vectors, d.Suite.VectorsTruncated), browse.RowCellLimit})
}

func (h *handler) tables(w http.ResponseWriter, r *http.Request) {
	ts, err := h.b.Tables(r.Context())
	if err != nil {
		h.problem(w, r, err)
		return
	}
	h.render(w, r, 200, "tables", "Tables", inReadingOrder(ts))
}

type rowV struct {
	ID           string
	Cells        []browse.Cell
	AnyTruncated bool
}

func (h *handler) table(w http.ResponseWriter, r *http.Request) {
	page, err := intParam(r, "page", 1, browse.MaxPage)
	if err != nil {
		h.problem(w, r, err)
		return
	}
	size, err := intParam(r, "size", browse.DefaultPageSize, browse.MaxPageSize)
	if err != nil {
		h.problem(w, r, err)
		return
	}
	pg, err := h.b.Rows(r.Context(), r.PathValue("name"), page, size)
	if err != nil {
		h.problem(w, r, err)
		return
	}
	rows := make([]rowV, len(pg.Rows))
	for i, rv := range pg.Rows {
		rows[i] = rowV{ID: rv.ID, Cells: rv.Cells}
		for _, c := range rv.Cells {
			rows[i].AnyTruncated = rows[i].AnyTruncated || c.Truncated
		}
	}
	keep := url.Values{}
	if r.URL.Query().Get("size") != "" {
		keep.Set("size", strconv.Itoa(pg.PageSize))
	}
	pgr := newPager("/tables/"+url.PathEscape(pg.Table), keep, pg.Page, pg.PageSize, pg.HasNext, pg.Total, pg.TotalCapped)
	pgr.Estimate = pg.Estimate
	h.render(w, r, 200, "table", tableTitle(pg.Table), struct {
		Table   string
		Columns []string
		Rows    []rowV
		Pager   pager
	}{pg.Table, pg.Columns, rows, pgr})
}

type fieldV struct {
	Name      string
	Desc      string
	Null      bool
	JSON      bool
	Truncated bool
	Value     string
	Block     jsonView
}

// tableTitle is the friendly name of a table for a page title.
func tableTitle(table string) string {
	if c, ok := tableCopies[table]; ok {
		return c.Label
	}
	return table
}

func (h *handler) rowPage(w http.ResponseWriter, r *http.Request, rd browse.RowDetail, err error, title string) {
	if err != nil {
		h.problem(w, r, err)
		return
	}
	fields := make([]fieldV, len(rd.Columns))
	for i, name := range rd.Columns {
		c := rd.Cells[i]
		fields[i] = fieldV{Name: name, Desc: columnCopies[rd.Table][name], Null: c.Null, JSON: rd.JSON[i], Truncated: c.Truncated, Value: c.Value,
			Block: newJSONView(c.Value, c.Truncated)}
	}
	h.render(w, r, 200, "row", title, struct {
		Table  string
		Fields []fieldV
		Limit  int
	}{rd.Table, fields, browse.RowCellLimit})
}

func (h *handler) row(w http.ResponseWriter, r *http.Request) {
	rd, err := h.b.Row(r.Context(), r.PathValue("name"), r.PathValue("id"))
	h.rowPage(w, r, rd, err, "Row")
}

func (h *handler) trails(w http.ResponseWriter, r *http.Request) {
	page, err := intParam(r, "page", 1, browse.MaxPage)
	if err != nil {
		h.problem(w, r, err)
		return
	}
	pg, err := h.b.Trails(r.Context(), page)
	if err != nil {
		h.problem(w, r, err)
		return
	}
	pgr := newPager("/trails", url.Values{}, pg.Page, pg.PageSize, pg.HasNext, pg.Total, pg.TotalCapped)
	h.render(w, r, 200, "trails", "Lookup trails", struct {
		Rows  []browse.TrailRow
		Pager pager
	}{pg.Rows, pgr})
}

func (h *handler) trail(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id < 1 {
		h.fail(w, r, http.StatusNotFound, "not found")
		return
	}
	rd, err := h.b.Trail(r.Context(), id)
	h.rowPage(w, r, rd, err, "Lookup trail "+strconv.FormatInt(id, 10))
}

var staticNameRE = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]*$`)

func (h *handler) static(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("file")
	if !staticNameRE.MatchString(name) {
		h.fail(w, r, http.StatusNotFound, "not found")
		return
	}
	b, err := fs.ReadFile(staticFS, "static/"+name)
	if err != nil {
		h.fail(w, r, http.StatusNotFound, "not found")
		return
	}
	w.Header().Set("Content-Type", "text/css; charset=utf-8")
	if r.Method != http.MethodHead {
		_, _ = w.Write(b)
	}
}

// ---- mounting ----

// IsWebPath reports whether path belongs to the web interface: the home page, /about, /functions, /tables, /trails,
// /static and /auth. Everything else, including all of /v1 and /healthz, is the API's.
func IsWebPath(path string) bool {
	if path == "/" {
		return true
	}
	for _, p := range []string{"/about", "/functions", "/tables", "/trails"} {
		if path == p || strings.HasPrefix(path, p+"/") {
			return true
		}
	}
	return strings.HasPrefix(path, "/static/") || strings.HasPrefix(path, "/auth/")
}

// statusRecorder remembers the status a handler wrote.
type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (s *statusRecorder) WriteHeader(code int) {
	if s.status == 0 {
		s.status = code
	}
	s.ResponseWriter.WriteHeader(code)
}

func (s *statusRecorder) Write(b []byte) (int, error) {
	if s.status == 0 {
		s.status = http.StatusOK
	}
	return s.ResponseWriter.Write(b)
}

// Mount returns the handler that serves web paths with web and every other path with api, untouched: the API
// answers exactly as without the web interface. For a web path (the pages and /auth/*, sign-in redirects and
// refusals included) Mount sets the security headers, gives the request an id (header X-Request-Id) and writes one
// access-log line: method, path (quoted, decoded, never the query string), status, milliseconds, id and the
// signed-in address or "-". No cookie, code or token is ever in it. A nil logger writes no line.
func Mount(api, web http.Handler, logger *log.Logger) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !IsWebPath(r.URL.Path) {
			api.ServeHTTP(w, r)
			return
		}
		start := time.Now()
		SetSecurityHeaders(w.Header())
		id := newRequestID()
		w.Header().Set("X-Request-Id", id)
		li := &logInfo{}
		ctx := context.WithValue(context.WithValue(r.Context(), ctxKey{}, id), logKey{}, li)
		rec := &statusRecorder{ResponseWriter: w}
		defer func() {
			if logger == nil {
				return
			}
			user := "-"
			if li.email != "" {
				user = fmt.Sprintf("%q", li.email)
			}
			logger.Printf("web: %s %q %d %dms id=%s user=%s", r.Method, r.URL.Path, rec.status, time.Since(start).Milliseconds(), id, user)
		}()
		web.ServeHTTP(rec, r.WithContext(ctx))
	})
}
