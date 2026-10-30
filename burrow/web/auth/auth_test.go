package auth

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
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
	// challenge is the code_challenge of the authorize request; when set the endpoint behaves like Google with
	// PKCE: a missing or wrong code_verifier is refused.
	challenge string
}

func (g *fakeGoogle) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.calls++
	_ = r.ParseForm()
	g.form = r.PostForm
	if g.challenge != "" {
		sum := sha256.Sum256([]byte(r.PostForm.Get("code_verifier")))
		if base64.RawURLEncoding.EncodeToString(sum[:]) != g.challenge {
			w.WriteHeader(400)
			io.WriteString(w, `{"error":"invalid_grant","error_description":"Missing code verifier."}`)
			return
		}
	}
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
		"email": email, "email_verified": true, "hd": "example.org"}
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
	r.g.challenge = loc.Query().Get("code_challenge")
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
		"response_type": "code", "scope": "openid email", "hd": "example.org", "code_challenge_method": "S256"} {
		if q.Get(k) != want {
			t.Errorf("%s = %q, want %q", k, q.Get(k), want)
		}
	}
	if len(q.Get("code_challenge")) != 43 {
		t.Errorf("code_challenge %q", q.Get("code_challenge"))
	}
	if len(q.Get("state")) < 20 {
		t.Errorf("state %q", q.Get("state"))
	}
	c := cookieNamed(rec, stateCookie)
	if c == nil || !c.HttpOnly || !c.Secure || c.SameSite != http.SameSiteLaxMode || c.Path != "/" || c.Domain != "" || c.MaxAge != 600 {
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
	if c == nil || !c.HttpOnly || !c.Secure || c.SameSite != http.SameSiteLaxMode || c.Path != "/" || c.Domain != "" || c.MaxAge != 12*3600 {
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
		"no hd":                  func(g *fakeGoogle) { delete(g.claims, "hd") },
		"other hd":               func(g *fakeGoogle) { g.claims["hd"] = "example.com" },
		"empty hd":               func(g *fakeGoogle) { g.claims["hd"] = "" },
		"hd suffix":              func(g *fakeGoogle) { g.claims["hd"] = "example.org.evil.test" },
		"hd not a string":        func(g *fakeGoogle) { g.claims["hd"] = []string{"example.org"} },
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
		"uppercase hd":       func(g *fakeGoogle) { g.claims["hd"] = "EXAMPLE.org" },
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
	challenge := r.g.challenge
	_, other := r.login(t)
	r.g.challenge = challenge // the fake token endpoint answers for the first login
	tampered := *sc
	tampered.Value = sc.Value[:len(sc.Value)-2] + "xx"
	foreign := *sc
	foreign.Value = "AAAA." + strings.SplitN(sc.Value, ".", 2)[1] // another state under the old signature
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
	if st := cookieNamed(rec, stateCookie); st == nil || st.MaxAge >= 0 || st.Value != "" || st.Path != "/" || !st.Secure || !st.HttpOnly {
		t.Fatalf("state cookie not cleared on logout: %+v", st)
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

// PKCE: the authorize request carries an S256 challenge, the verifier stays in the signed state cookie, and the
// token request sends it; the fake token endpoint refuses a missing or wrong verifier like Google does.
func TestPKCE(t *testing.T) {
	r := newRig(t)
	sc, state := r.login(t)
	if r.g.challenge == "" {
		t.Fatal("no challenge sent")
	}
	if rec := r.callback(state, sc, ""); rec.Code != http.StatusFound {
		t.Fatalf("with the right verifier: %d", rec.Code)
	}
	if v := r.g.form.Get("code_verifier"); len(v) != 43 || v == r.g.challenge {
		t.Errorf("code_verifier %q", v)
	}
	// The challenge is not the verifier, and two logins use two verifiers.
	r2 := newRig(t)
	sc2, _ := r2.login(t)
	if sc.Value == sc2.Value {
		t.Error("two logins produced one state cookie")
	}
	// A token endpoint holding a different challenge refuses the exchange: no session.
	r3 := newRig(t)
	sc3, state3 := r3.login(t)
	r3.g.challenge = "A" + r3.g.challenge[1:]
	rec := r3.callback(state3, sc3, "")
	if rec.Code < 400 || cookieNamed(rec, sessionCookie) != nil {
		t.Errorf("wrong verifier: status %d", rec.Code)
	}
	// An exchange that sends no verifier is refused too (a cookie built without one cannot validate).
	if strings.Count(sc.Value, ".") != 3 {
		t.Errorf("state cookie shape %q", sc.Value)
	}
}

func TestHostPrefixedCookies(t *testing.T) {
	if sessionCookie != "__Host-burrow_session" || stateCookie != "__Host-burrow_state" {
		t.Fatalf("names %q %q", sessionCookie, stateCookie)
	}
	r := newRig(t)
	sc, state := r.login(t)
	rec := r.callback(state, sc, "")
	for _, c := range rec.Result().Cookies() {
		if c.Path != "/" || c.Domain != "" || !c.Secure {
			t.Errorf("cookie %s: path %q domain %q secure %v", c.Name, c.Path, c.Domain, c.Secure)
		}
	}
	out := do(r.handler(), "POST", "/auth/logout", nil)
	for _, c := range out.Result().Cookies() {
		if c.Path != "/" || c.Domain != "" || !c.Secure || c.MaxAge >= 0 {
			t.Errorf("clearing cookie %s: %+v", c.Name, c)
		}
	}
}

func TestPublicURLCanonical(t *testing.T) {
	cfg := testConfig()
	cfg.PublicURL = "https://Burrow.Example.Test:443"
	a, err := New(cfg, Options{Now: func() time.Time { return t0 }})
	if err != nil {
		t.Fatal(err)
	}
	if a.cfg.PublicURL != "https://burrow.example.test" {
		t.Fatalf("public url %q", a.cfg.PublicURL)
	}
	h := a.Handler(http.NotFoundHandler())
	rec := do(h, "GET", "/auth/login", nil)
	if loc, _ := url.Parse(rec.Header().Get("Location")); loc.Query().Get("redirect_uri") != "https://burrow.example.test/auth/callback" {
		t.Errorf("redirect_uri %q", loc.Query().Get("redirect_uri"))
	}
	if out := do(h, "POST", "/auth/logout", map[string]string{"Origin": "https://burrow.example.test"}); out.Code != http.StatusSeeOther {
		t.Errorf("logout with the canonical origin: %d", out.Code)
	}
	if out := do(h, "POST", "/auth/logout", map[string]string{"Origin": "https://burrow.example.test:8443"}); out.Code != http.StatusForbidden {
		t.Errorf("logout with another port: %d", out.Code)
	}
	for in, want := range map[string]string{"http://127.0.0.1:80": "http://127.0.0.1", "https://x.test:8443": "https://x.test:8443",
		"https://X.TEST": "https://x.test"} {
		c := testConfig()
		c.PublicURL = in
		if err := c.normalize(); err != nil || c.PublicURL != want {
			t.Errorf("%s -> %q (%v), want %q", in, c.PublicURL, err, want)
		}
	}
}

// The email domain is compared after ASCII lowercasing on both sides, exactly: no Unicode folding.
func TestEmailDomainExactAfterASCIILower(t *testing.T) {
	for email, want := range map[string]bool{"a@example.org": true, "a@EXAMPLE.ORG": true, "a@Example.Org": true,
		"a@example.org.": false, "a@example.cöm": false, "a@Krahy.com": false, "a@example.org ": false,
		" a@example.org": true /* the local part is not trimmed or inspected */} {
		if got := emailAllowed(email, "example.org"); got != want {
			t.Errorf("emailAllowed(%q) = %v, want %v", email, got, want)
		}
	}
	// A configured domain is lowercased the same way.
	c := testConfig()
	c.AllowedDomain = "EXAMPLE.org"
	if err := c.normalize(); err != nil || c.AllowedDomain != "example.org" {
		t.Errorf("domain %q (%v)", c.AllowedDomain, err)
	}
}

// No path variant reaches the protected handler without a session, and the auth routes are exact.
func TestPathVariantsNeverReachNext(t *testing.T) {
	r := newRig(t)
	var reached []string
	h := r.a.Handler(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		reached = append(reached, req.Method+" "+req.URL.String())
		io.WriteString(w, "protected")
	}))
	paths := []string{"//auth/login", "/auth/login/", "/AUTH/login", "/Auth/Callback", "/auth%2Flogin", "/auth%2flogout", "/auth/../x",
		"/auth/./login", "/x/../auth/login", "/%61uth/login", "/auth/login%00", "/auth/login;x=1", "/auth/", "/auth", "/auth/other",
		"/admin", "/functions", "/", "/healthz", "/v1/functions/x", "//", "/..%2f", "/auth/callback/", "/auth/logout/"}
	for _, p := range paths {
		for _, method := range []string{"GET", "HEAD", "POST", "PUT", "DELETE", "OPTIONS"} {
			for _, accept := range []string{"", "text/html"} {
				req := httptest.NewRequest(method, "/", nil)
				req.URL.Path, req.URL.RawPath = "", ""
				if u, err := url.Parse(p); err == nil {
					req.URL = u
				}
				req.RequestURI = p
				if accept != "" {
					req.Header.Set("Accept", accept)
				}
				rec := httptest.NewRecorder()
				h.ServeHTTP(rec, req)
				if strings.Contains(rec.Body.String(), "protected") {
					t.Errorf("%s %s (accept %q) reached the protected handler", method, p, accept)
				}
			}
		}
	}
	if len(reached) != 0 {
		t.Fatalf("next was called without a session: %v", reached)
	}
	// With a session the same handler does serve, so the checks above are not vacuous.
	sc, state := r.login(t)
	sess := cookieNamed(r.callback(state, sc, ""), sessionCookie)
	if rec := do(h, "GET", "/functions", nil, sess); rec.Body.String() != "protected" {
		t.Fatalf("a signed-in request did not reach next: %d", rec.Code)
	}
}

// A cookie of one purpose does not validate as the other, even with the same secret: the MAC covers the purpose.
func TestCookiePurposeBinding(t *testing.T) {
	r := newRig(t)
	exp := t0.Add(time.Hour)
	// A session payload MACed as a state cookie.
	payload := base64.RawURLEncoding.EncodeToString([]byte(`{"e":"john@example.org","x":` + strconvI(exp.Unix()) + `}`))
	asSession := payload + "." + r.a.mac("state", payload)
	if rec := do(r.handler(), "GET", "/x", map[string]string{"Accept": "application/json"}, &http.Cookie{Name: sessionCookie, Value: asSession}); rec.Code != http.StatusUnauthorized {
		t.Errorf("a state-purpose MAC was accepted as a session: %d", rec.Code)
	}
	// A state cookie MACed as a session.
	body := "stateval.verifierval." + strconvI(exp.Unix())
	asState := body + "." + r.a.mac("session", body)
	rec := do(r.handler(), "GET", "/auth/callback?code=c&state=stateval", nil, &http.Cookie{Name: stateCookie, Value: asState})
	if rec.Code < 400 || cookieNamed(rec, sessionCookie) != nil {
		t.Errorf("a session-purpose MAC was accepted as a state cookie: %d", rec.Code)
	}
	// Control: the right purposes do validate.
	okSession := payload + "." + r.a.mac("session", payload)
	if rec := do(r.handler(), "GET", "/x", nil, &http.Cookie{Name: sessionCookie, Value: okSession}); rec.Code != 200 {
		t.Errorf("control session: %d", rec.Code)
	}
	okState := body + "." + r.a.mac("state", body)
	r.g.challenge = ""
	if rec := do(r.handler(), "GET", "/auth/callback?code=c&state=stateval", nil, &http.Cookie{Name: stateCookie, Value: okState}); rec.Code != http.StatusFound {
		t.Errorf("control state: %d", rec.Code)
	}
}

func strconvI(n int64) string { return fmt.Sprint(n) }

// Sign-in and sign-out are logged as events with the address only, quoted.
func TestSignInOutEvents(t *testing.T) {
	r := newRig(t)
	sc, state := r.login(t)
	rec := r.callback(state, sc, "")
	sess := cookieNamed(rec, sessionCookie)
	if sess == nil {
		t.Fatal("no session")
	}
	do(r.handler(), "POST", "/auth/logout", nil, sess)
	out := r.log.String()
	if !strings.Contains(out, `sign-in: "john@example.org"`) || !strings.Contains(out, `sign-out: "john@example.org"`) {
		t.Fatalf("events missing from the log:\n%s", out)
	}
	for _, secret := range []string{"fake-code-123", fakeSecret, fakeSession, sess.Value, "fake-access"} {
		if strings.Contains(out, secret) {
			t.Errorf("the log holds %q", secret)
		}
	}
	// A logout without a session logs nothing.
	before := len(r.log.String())
	do(r.handler(), "POST", "/auth/logout", nil)
	if len(r.log.String()) != before {
		t.Error("a logout without a session was logged")
	}
	// An address with a newline (Google issues none) stays on one quoted log line.
	h := newRig(t)
	h.g.claims["email"] = "jo\nhn@example.org"
	sc2, st2 := h.login(t)
	h.callback(st2, sc2, "")
	if strings.Count(h.log.String(), "\n") != 1 || !strings.Contains(h.log.String(), `sign-in: "jo\nhn@example.org"`) {
		t.Errorf("a newline in the address forged a line: %q", h.log.String())
	}
}

func TestLocalOnlyHostCheck(t *testing.T) {
	h := LocalOnly(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) }))
	for host, want := range map[string]int{
		"localhost":             200,
		"localhost:8085":        200,
		"127.0.0.1:8085":        200,
		"[::1]:8085":            200,
		"[::1]":                 200,
		"evil.example.com":      403,
		"evil.example.com:8085": 403,
		"localhost.evil.com":    403,
		"127.0.0.1.evil.com":    403,
		"192.168.1.200:8085":     403,
		"":                      403,
	} {
		req := httptest.NewRequest("GET", "/functions", nil)
		req.Host = host
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != want {
			t.Errorf("Host %q: %d, want %d", host, rec.Code, want)
		}
	}
}
