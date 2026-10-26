package auth

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

// Everything here is fake: the client id, the secrets and the Google endpoints (an httptest server). No real
// credential appears in this file.
const (
	fakeClientID = "fake-client-id.apps.example.test"
	fakeSecret   = "fake-client-secret-value"
	fakeSession  = "0123456789abcdef0123456789abcdef-fake-session-secret"
	publicURL    = "https://burrow.example.test"
)

var t0 = time.Date(2026, 10, 26, 12, 0, 0, 0, time.UTC)

func testConfig() Config {
	return Config{ClientID: fakeClientID, ClientSecret: fakeSecret, SessionSecret: fakeSession,
		PublicURL: publicURL, AllowedDomain: "example.org"}
}

// fakeGoogle is the token endpoint. idToken is the claims it returns in an unsigned id_token.
type fakeGoogle struct {
	mu      sync.Mutex
	claims  map[string]any
	status  int
	noToken bool
	form    url.Values
	calls   int
}

func (g *fakeGoogle) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.calls++
	_ = r.ParseForm()
	g.form = r.PostForm
	if g.status != 0 {
		w.WriteHeader(g.status)
		io.WriteString(w, `{"error":"invalid_grant"}`)
		return
	}
	if g.noToken {
		io.WriteString(w, `{"access_token":"fake-access"}`)
		return
	}
	hdr := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RS256"}`))
	body, _ := json.Marshal(g.claims)
	tok := hdr + "." + base64.RawURLEncoding.EncodeToString(body) + ".c2ln"
	json.NewEncoder(w).Encode(map[string]any{"id_token": tok, "access_token": "fake-access"})
}

func goodClaims(email string) map[string]any {
	return map[string]any{"iss": "https://accounts.google.com", "aud": fakeClientID, "exp": t0.Add(time.Hour).Unix(),
		"email": email, "email_verified": true}
}

type rig struct {
	a   *Auth
	g   *fakeGoogle
	srv *httptest.Server
	log *bytes.Buffer
}

func newRig(t *testing.T) *rig {
	t.Helper()
	g := &fakeGoogle{claims: goodClaims("john@example.org")}
	srv := httptest.NewServer(g)
	t.Cleanup(srv.Close)
	var buf bytes.Buffer
	a, err := New(testConfig(), Options{Now: func() time.Time { return t0 }, TokenURL: srv.URL, HTTPClient: srv.Client(),
		Logger: log.New(&buf, "", 0)})
	if err != nil {
		t.Fatal(err)
	}
	return &rig{a: a, g: g, srv: srv, log: &buf}
}

func (r *rig) handler() http.Handler {
	return r.a.Handler(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		email, _ := Email(req.Context())
		io.WriteString(w, "protected for "+email)
	}))
}

func do(h http.Handler, method, target string, hdr map[string]string, cookies ...*http.Cookie) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, target, nil)
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	for _, c := range cookies {
		req.AddCookie(c)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func cookieNamed(rec *httptest.ResponseRecorder, name string) *http.Cookie {
	for _, c := range rec.Result().Cookies() {
		if c.Name == name {
			return c
		}
	}
	return nil
}

// login runs /auth/login and returns the state cookie and the state sent to Google.
func (r *rig) login(t *testing.T) (*http.Cookie, string) {
	t.Helper()
	rec := do(r.handler(), "GET", "/auth/login", nil)
	if rec.Code != http.StatusFound {
		t.Fatalf("login status %d", rec.Code)
	}
	loc, err := url.Parse(rec.Header().Get("Location"))
	if err != nil {
		t.Fatal(err)
	}
	c := cookieNamed(rec, stateCookie)
	if c == nil {
		t.Fatal("no state cookie")
	}
	return c, loc.Query().Get("state")
}

func (r *rig) callback(state string, sc *http.Cookie, extra string) *httptest.ResponseRecorder {
	target := "/auth/callback?code=fake-code-123&state=" + url.QueryEscape(state) + extra
	if sc == nil {
		return do(r.handler(), "GET", target, nil)
	}
	return do(r.handler(), "GET", target, nil, sc)
}

func TestConfigFromEnv(t *testing.T) {
	env := func(kv ...string) func(string) string {
		m := map[string]string{}
		for i := 0; i+1 < len(kv); i += 2 {
			m[kv[i]] = kv[i+1]
		}
		return func(k string) string { return m[k] }
	}
	full := []string{"BURROW_GOOGLE_CLIENT_ID", fakeClientID, "BURROW_GOOGLE_CLIENT_SECRET", fakeSecret,
		"BURROW_SESSION_SECRET", fakeSession, "BURROW_PUBLIC_URL", publicURL}
	cfg, on, err := ConfigFromEnv(env())
	if err != nil || on || cfg != (Config{}) {
		t.Fatalf("none set: %+v %v %v", cfg, on, err)
	}
	cfg, on, err = ConfigFromEnv(env(full...))
	if err != nil || !on || cfg.AllowedDomain != "example.org" || cfg.PublicURL != publicURL {
		t.Fatalf("full: %+v %v %v", cfg, on, err)
	}
	cfg, _, _ = ConfigFromEnv(env(append(full, "BURROW_ALLOWED_DOMAIN", "Example.TEST")...))
	if cfg.AllowedDomain != "example.test" {
		t.Errorf("domain %q", cfg.AllowedDomain)
	}
	// A partial set refuses, and the error names the missing variables but never a value.
	for i := 0; i < len(full); i += 2 {
		var part []string
		part = append(part, full[:i]...)
		part = append(part, full[i+2:]...)
		_, on, err := ConfigFromEnv(env(part...))
		if err == nil || on || !strings.Contains(err.Error(), full[i]) {
			t.Errorf("without %s: on=%v err=%v", full[i], on, err)
			continue
		}
		for j := 1; j < len(full); j += 2 {
			if strings.Contains(err.Error(), full[j]) {
				t.Errorf("without %s: the error holds a value", full[i])
			}
		}
	}
	// Bad values refuse even when all four are set.
	bad := map[string][]string{
		"short session secret": {"BURROW_SESSION_SECRET", "too-short"},
		"http public url":      {"BURROW_PUBLIC_URL", "http://burrow.example.test"},
		"public url with path": {"BURROW_PUBLIC_URL", "https://burrow.example.test/app"},
		"no host":              {"BURROW_PUBLIC_URL", "https://"},
		"domain with at":       {"BURROW_ALLOWED_DOMAIN", "@example.org"},
	}
	for name, kv := range bad {
		if _, _, err := ConfigFromEnv(env(append(append([]string{}, full...), kv...)...)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	// A trailing slash on the public url is dropped; a loopback http url is allowed for local development.
	cfg, _, err = ConfigFromEnv(env(append(append([]string{}, full...), "BURROW_PUBLIC_URL", publicURL+"/")...))
	if err != nil || cfg.PublicURL != publicURL {
		t.Errorf("trailing slash: %+v %v", cfg, err)
	}
	if _, _, err = ConfigFromEnv(env(append(append([]string{}, full...), "BURROW_PUBLIC_URL", "http://127.0.0.1:8085")...)); err != nil {
		t.Errorf("loopback http: %v", err)
	}
}

func TestLoginRedirect(t *testing.T) {
	r := newRig(t)
	rec := do(r.handler(), "GET", "/auth/login", nil)
	if rec.Code != http.StatusFound {
		t.Fatalf("status %d", rec.Code)
	}
	loc, _ := url.Parse(rec.Header().Get("Location"))
	if loc.Host != "accounts.google.com" || loc.Path != "/o/oauth2/v2/auth" {
		t.Errorf("location %s", loc)
	}
	q := loc.Query()
	for k, want := range map[string]string{"client_id": fakeClientID, "redirect_uri": publicURL + "/auth/callback",
		"response_type": "code", "scope": "openid email", "hd": "example.org"} {
		if q.Get(k) != want {
			t.Errorf("%s = %q, want %q", k, q.Get(k), want)
		}
	}
	if len(q.Get("state")) < 20 {
		t.Errorf("state %q", q.Get("state"))
	}
	c := cookieNamed(rec, stateCookie)
	if c == nil || !c.HttpOnly || !c.Secure || c.SameSite != http.SameSiteLaxMode || c.Path != "/auth" || c.MaxAge != 600 {
		t.Fatalf("state cookie %+v", c)
	}
	if strings.Contains(c.Value, fakeSession) {
		t.Error("the state cookie holds the secret")
	}
	if strings.Contains(rec.Header().Get("Location"), fakeSecret) {
		t.Error("the redirect holds the client secret")
	}
	if rec.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("cache-control %q", rec.Header().Get("Cache-Control"))
	}
	// Each login has its own state.
	_, s2 := r.login(t)
	if s2 == q.Get("state") {
		t.Error("state repeated")
	}
}

func TestCallbackSuccess(t *testing.T) {
	r := newRig(t)
	sc, state := r.login(t)
	rec := r.callback(state, sc, "")
	if rec.Code != http.StatusFound || rec.Header().Get("Location") != "/" {
		t.Fatalf("status %d location %q", rec.Code, rec.Header().Get("Location"))
	}
	c := cookieNamed(rec, sessionCookie)
	if c == nil || !c.HttpOnly || !c.Secure || c.SameSite != http.SameSiteLaxMode || c.Path != "/" || c.MaxAge != 12*3600 {
		t.Fatalf("session cookie %+v", c)
	}
	if !c.Expires.Equal(t0.Add(12 * time.Hour)) {
		t.Errorf("expires %v", c.Expires)
	}
	// The state cookie is cleared.
	if sc2 := cookieNamed(rec, stateCookie); sc2 == nil || sc2.MaxAge >= 0 {
		t.Errorf("state cookie not cleared: %+v", sc2)
	}
	// The exchange sent the code and the client credentials to the token endpoint.
	f := r.g.form
	for k, want := range map[string]string{"code": "fake-code-123", "client_id": fakeClientID, "client_secret": fakeSecret,
		"redirect_uri": publicURL + "/auth/callback", "grant_type": "authorization_code"} {
		if f.Get(k) != want {
			t.Errorf("token request %s = %q", k, f.Get(k))
		}
	}
	// The session opens the protected page and names the user.
	page := do(r.handler(), "GET", "/anything", nil, c)
	if page.Code != 200 || page.Body.String() != "protected for john@example.org" {
		t.Fatalf("protected: %d %q", page.Code, page.Body.String())
	}
}

func TestCallbackRefusals(t *testing.T) {
	cases := map[string]func(g *fakeGoogle){
		"wrong domain":           func(g *fakeGoogle) { g.claims["email"] = "john@example.com" },
		"suffix domain":          func(g *fakeGoogle) { g.claims["email"] = "john@example.org.evil.test" },
		"prefix domain":          func(g *fakeGoogle) { g.claims["email"] = "john@evilexample.org" },
		"two at signs":           func(g *fakeGoogle) { g.claims["email"] = "a@evil.test@example.org" },
		"empty local part":       func(g *fakeGoogle) { g.claims["email"] = "@example.org" },
		"no email":               func(g *fakeGoogle) { delete(g.claims, "email") },
		"unverified email":       func(g *fakeGoogle) { g.claims["email_verified"] = false },
		"verified missing":       func(g *fakeGoogle) { delete(g.claims, "email_verified") },
		"verified as text false": func(g *fakeGoogle) { g.claims["email_verified"] = "false" },
		"wrong issuer":           func(g *fakeGoogle) { g.claims["iss"] = "https://evil.example.test" },
		"wrong audience":         func(g *fakeGoogle) { g.claims["aud"] = "someone-else" },
		"audience list without":  func(g *fakeGoogle) { g.claims["aud"] = []string{"a", "b"} },
		"expired token":          func(g *fakeGoogle) { g.claims["exp"] = t0.Add(-time.Second).Unix() },
		"no expiry":              func(g *fakeGoogle) { delete(g.claims, "exp") },
		"token endpoint 400":     func(g *fakeGoogle) { g.status = 400 },
		"token endpoint 500":     func(g *fakeGoogle) { g.status = 500 },
		"no id_token":            func(g *fakeGoogle) { g.noToken = true },
	}
	for name, mut := range cases {
		r := newRig(t)
		mut(r.g)
		sc, state := r.login(t)
		rec := r.callback(state, sc, "")
		if rec.Code != http.StatusForbidden && rec.Code != http.StatusBadGateway {
			t.Errorf("%s: status %d", name, rec.Code)
		}
		if cookieNamed(rec, sessionCookie) != nil {
			t.Errorf("%s: a session was issued", name)
		}
	}
	// Accepted spellings: the domain compares case-insensitively; aud may be a list holding the client id;
	// both issuer spellings; email_verified as the text "true".
	ok := map[string]func(g *fakeGoogle){
		"uppercase email":    func(g *fakeGoogle) { g.claims["email"] = "John@EXAMPLE.ORG" },
		"aud list":           func(g *fakeGoogle) { g.claims["aud"] = []string{"x", fakeClientID} },
		"bare issuer":        func(g *fakeGoogle) { g.claims["iss"] = "accounts.google.com" },
		"verified as string": func(g *fakeGoogle) { g.claims["email_verified"] = "true" },
	}
	for name, mut := range ok {
		r := newRig(t)
		mut(r.g)
		sc, state := r.login(t)
		if rec := r.callback(state, sc, ""); rec.Code != http.StatusFound || cookieNamed(rec, sessionCookie) == nil {
			t.Errorf("%s: status %d", name, rec.Code)
		}
	}
}

func TestCallbackStateChecks(t *testing.T) {
	r := newRig(t)
	sc, state := r.login(t)
	_, other := r.login(t)
	tampered := *sc
	tampered.Value = sc.Value[:len(sc.Value)-2] + "xx"
	foreign := *sc
	foreign.Value = "AAAA." + strings.SplitN(sc.Value, ".", 2)[1]
	cases := map[string]*httptest.ResponseRecorder{
		"state mismatch":   r.callback(other, sc, ""),
		"no state cookie":  r.callback(state, nil, ""),
		"empty state":      r.callback("", sc, ""),
		"tampered cookie":  r.callback(state, &tampered, ""),
		"swapped state":    r.callback(state, &foreign, ""),
		"google error":     r.callback(state, sc, "&error=access_denied"),
		"missing code":     do(r.handler(), "GET", "/auth/callback?state="+url.QueryEscape(state), nil, sc),
		"post not allowed": do(r.handler(), "POST", "/auth/callback?code=c&state="+url.QueryEscape(state), nil, sc),
	}
	for name, rec := range cases {
		if rec.Code < 400 || cookieNamed(rec, sessionCookie) != nil {
			t.Errorf("%s: status %d, session issued %v", name, rec.Code, cookieNamed(rec, sessionCookie) != nil)
		}
	}
	if r.g.calls != 0 {
		t.Errorf("the token endpoint was called %d times for a refused state", r.g.calls)
	}
	// An expired state cookie is refused too.
	late := &Auth{}
	*late = *r.a
	late.now = func() time.Time { return t0.Add(11 * time.Minute) }
	rec := do(late.Handler(http.NotFoundHandler()), "GET", "/auth/callback?code=c&state="+url.QueryEscape(state), nil, sc)
	if rec.Code < 400 || cookieNamed(rec, sessionCookie) != nil {
		t.Errorf("expired state: status %d", rec.Code)
	}
	// A state cookie works once per cookie, but a replay after success has no cookie (it was cleared), and a
	// session cookie is never accepted as a state cookie.
	good := do(r.handler(), "GET", "/auth/callback?code=c&state="+url.QueryEscape(state), nil, sc)
	sess := cookieNamed(good, sessionCookie)
	if sess == nil {
		t.Fatal("no session")
	}
	asState := &http.Cookie{Name: stateCookie, Value: sess.Value}
	if rec := do(r.handler(), "GET", "/auth/callback?code=c&state="+url.QueryEscape(state), nil, asState); rec.Code < 400 {
		t.Errorf("a session cookie was accepted as a state cookie: %d", rec.Code)
	}
}

func TestSessionCookieChecks(t *testing.T) {
	r := newRig(t)
	sc, state := r.login(t)
	sess := cookieNamed(r.callback(state, sc, ""), sessionCookie)
	h := r.handler()
	if rec := do(h, "GET", "/x", nil, sess); rec.Code != 200 {
		t.Fatalf("valid session: %d", rec.Code)
	}
	parts := strings.SplitN(sess.Value, ".", 2)
	payload, _ := base64.RawURLEncoding.DecodeString(parts[0])
	var claims map[string]any
	json.Unmarshal(payload, &claims)
	forge := func(email string, exp int64) string {
		b, _ := json.Marshal(map[string]any{"e": email, "x": exp})
		return base64.RawURLEncoding.EncodeToString(b) + "." + parts[1] // the old signature
	}
	cases := map[string]string{
		"tampered signature": parts[0] + "." + parts[1][:len(parts[1])-2] + "xx",
		"payload swapped":    forge("attacker@example.org", t0.Add(time.Hour).Unix()),
		"no dot":             strings.ReplaceAll(sess.Value, ".", ""),
		"empty":              "",
		"garbage":            "not a cookie",
		"state-shaped":       sc.Value,
	}
	for name, v := range cases {
		rec := do(h, "GET", "/x", map[string]string{"Accept": "application/json"}, &http.Cookie{Name: sessionCookie, Value: v})
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("%s: status %d", name, rec.Code)
		}
	}
	// Expired: the same cookie, later.
	late := *r.a
	late.now = func() time.Time { return t0.Add(12*time.Hour + time.Second) }
	if rec := do(late.Handler(http.NotFoundHandler()), "GET", "/x", map[string]string{"Accept": "application/json"}, sess); rec.Code != http.StatusUnauthorized {
		t.Errorf("expired: status %d", rec.Code)
	}
	// Signed under another secret.
	other := testConfig()
	other.SessionSecret = "another-session-secret-of-thirty-two-bytes-or-more"
	a2, _ := New(other, Options{Now: func() time.Time { return t0 }})
	if rec := do(a2.Handler(http.NotFoundHandler()), "GET", "/x", map[string]string{"Accept": "application/json"}, sess); rec.Code != http.StatusUnauthorized {
		t.Errorf("other secret: status %d", rec.Code)
	}
	// A cookie for an address outside the domain is refused even with a valid signature (domain change after issue).
	narrow := testConfig()
	narrow.AllowedDomain = "other.test"
	a3, _ := New(narrow, Options{Now: func() time.Time { return t0 }})
	if rec := do(a3.Handler(http.NotFoundHandler()), "GET", "/x", map[string]string{"Accept": "application/json"}, sess); rec.Code != http.StatusUnauthorized {
		t.Errorf("domain no longer allowed: status %d", rec.Code)
	}
}

func TestMiddleware(t *testing.T) {
	r := newRig(t)
	h := r.handler()
	// A browser GET goes to the login page; anything else is a plain 401.
	rec := do(h, "GET", "/functions?q=x", map[string]string{"Accept": "text/html,application/xhtml+xml"})
	if rec.Code != http.StatusFound || rec.Header().Get("Location") != "/auth/login" {
		t.Errorf("browser: %d %q", rec.Code, rec.Header().Get("Location"))
	}
	for name, tc := range map[string]struct {
		method string
		hdr    map[string]string
	}{
		"json get":      {"GET", map[string]string{"Accept": "application/json"}},
		"no accept":     {"GET", nil},
		"html post":     {"POST", map[string]string{"Accept": "text/html"}},
		"bearer header": {"GET", map[string]string{"Authorization": "Bearer fake-token"}},
	} {
		rec := do(h, tc.method, "/functions", tc.hdr)
		if rec.Code != http.StatusUnauthorized || rec.Header().Get("Location") != "" {
			t.Errorf("%s: %d location %q", name, rec.Code, rec.Header().Get("Location"))
		}
	}
	if strings.Contains(do(h, "GET", "/x", nil).Body.String(), "protected") {
		t.Error("the protected body leaked")
	}
	// The login redirect never carries a target from the request (no open redirect).
	rec = do(h, "GET", "/auth/login?next=https://evil.test&redirect=//evil.test", nil)
	if strings.Contains(rec.Header().Get("Location"), "evil") {
		t.Errorf("redirect holds the request: %s", rec.Header().Get("Location"))
	}
	sc, state := r.login(t)
	cb := r.callback(state, sc, "&next=https://evil.test")
	if cb.Header().Get("Location") != "/" {
		t.Errorf("callback redirect %q", cb.Header().Get("Location"))
	}
}

func TestLogout(t *testing.T) {
	r := newRig(t)
	sc, state := r.login(t)
	sess := cookieNamed(r.callback(state, sc, ""), sessionCookie)
	h := r.handler()
	rec := do(h, "POST", "/auth/logout", nil, sess)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("status %d", rec.Code)
	}
	c := cookieNamed(rec, sessionCookie)
	if c == nil || c.MaxAge >= 0 || c.Value != "" || !c.HttpOnly || !c.Secure || c.Path != "/" {
		t.Fatalf("cookie not cleared: %+v", c)
	}
	if rec := do(h, "GET", "/auth/logout", nil, sess); rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("GET logout: %d", rec.Code)
	}
	if rec := do(h, "POST", "/auth/logout", map[string]string{"Origin": "https://evil.example.test"}, sess); rec.Code != http.StatusForbidden {
		t.Errorf("cross-origin logout: %d", rec.Code)
	}
	if rec := do(h, "POST", "/auth/logout", map[string]string{"Origin": publicURL}, sess); rec.Code != http.StatusSeeOther {
		t.Errorf("same-origin logout: %d", rec.Code)
	}
}

// The callback never logs the code, the id token, the access token or any secret, in success or failure.
func TestCallbackNeverLogsCredentials(t *testing.T) {
	for _, status := range []int{0, 400} {
		r := newRig(t)
		r.g.status = status
		sc, state := r.login(t)
		r.callback(state, sc, "")
		r.callback("wrong-state", sc, "")
		out := r.log.String()
		for _, secret := range []string{"fake-code-123", fakeSecret, fakeSession, "fake-access", "c2ln", state, sc.Value, "invalid_grant"} {
			if strings.Contains(out, secret) {
				t.Errorf("status %d: the log holds %q:\n%s", status, secret, out)
			}
		}
	}
}
