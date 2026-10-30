// Package auth is the Google sign-in of the Burrow web browser (burrow.example.org): the authorization-code flow
// with a state cookie, a domain check on the verified email, a signed stateless session cookie, logout and the
// middleware that keeps every other path behind the sign-in. It has no database and no Burrow dependency, so the
// web UI mounts it in front of its own pages and nothing under /v1.
//
// Flow: GET /auth/login sets a short-lived signed state cookie and redirects to Google. GET /auth/callback checks
// the state against the cookie, exchanges the code at Google's token endpoint over TLS with the client secret, and
// reads the claims of the returned id_token. The token comes straight from the token endpoint, so its signature is
// not verified (OIDC Core 3.1.3.7); iss, aud, exp, email_verified and the email domain are. A pass issues the session
// cookie. POST /auth/logout clears it. The redirect after login is always "/": no request value is ever used as a
// redirect target. The code exchange uses PKCE (S256); the verifier travels in the signed state cookie. The id_token
// must carry hd equal to the allowed domain as well as a verified email in it, which assumes the domain is a Google
// Workspace domain.
package auth

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const (
	// The __Host- prefix makes browsers accept the cookies only with Secure, Path=/ and no Domain, so a sibling
	// subdomain cannot set or shadow them.
	sessionCookie = "__Host-burrow_session"
	stateCookie   = "__Host-burrow_state"

	sessionTTL = 12 * time.Hour
	stateTTL   = 10 * time.Minute

	minSecretBytes = 32
	maxTokenBody   = 1 << 20

	defaultAuthURL  = "https://accounts.google.com/o/oauth2/v2/auth"
	defaultTokenURL = "https://oauth2.googleapis.com/token"
)

// Variable names, in the order a partial set reports them.
var envNames = []string{"BURROW_GOOGLE_CLIENT_ID", "BURROW_GOOGLE_CLIENT_SECRET", "BURROW_SESSION_SECRET", "BURROW_PUBLIC_URL"}

// Config is the sign-in configuration. PublicURL is the external base URL without a trailing slash; the redirect
// URI is PublicURL + "/auth/callback".
type Config struct {
	ClientID      string
	ClientSecret  string
	SessionSecret string
	PublicURL     string
	AllowedDomain string
}

// ConfigFromEnv reads the sign-in settings through getenv. None of BURROW_GOOGLE_CLIENT_ID,
// BURROW_GOOGLE_CLIENT_SECRET, BURROW_SESSION_SECRET and BURROW_PUBLIC_URL set means the web UI is off (enabled
// false, no error); a partial set is an error that names the missing variables, never a value.
// BURROW_ALLOWED_DOMAIN defaults to example.org.
func ConfigFromEnv(getenv func(string) string) (cfg Config, enabled bool, err error) {
	vals := make([]string, len(envNames))
	var missing []string
	for i, n := range envNames {
		vals[i] = getenv(n)
		if vals[i] == "" {
			missing = append(missing, n)
		}
	}
	if len(missing) == len(envNames) {
		return Config{}, false, nil
	}
	if len(missing) > 0 {
		return Config{}, false, fmt.Errorf("web sign-in needs all of %s; not set: %s", strings.Join(envNames, ", "), strings.Join(missing, ", "))
	}
	cfg = Config{ClientID: vals[0], ClientSecret: vals[1], SessionSecret: vals[2], PublicURL: vals[3],
		AllowedDomain: asciiLower(strings.TrimSpace(getenv("BURROW_ALLOWED_DOMAIN")))}
	if cfg.AllowedDomain == "" {
		cfg.AllowedDomain = "example.org"
	}
	if err := cfg.normalize(); err != nil {
		return Config{}, false, err
	}
	return cfg, true, nil
}

func (c *Config) normalize() error {
	if len(c.SessionSecret) < minSecretBytes {
		return fmt.Errorf("BURROW_SESSION_SECRET must be at least %d bytes", minSecretBytes)
	}
	if c.ClientID == "" || c.ClientSecret == "" {
		return errors.New("the Google client id and secret must not be empty")
	}
	u, err := url.Parse(c.PublicURL)
	loopback := err == nil && (u.Hostname() == "localhost" || u.Hostname() == "127.0.0.1" || u.Hostname() == "::1")
	switch {
	case err != nil || u.Hostname() == "":
		return errors.New("BURROW_PUBLIC_URL is not a base URL with a host")
	case u.Scheme != "https" && !(u.Scheme == "http" && loopback):
		return errors.New("BURROW_PUBLIC_URL must be https (http only for a loopback host)")
	case (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" || u.User != nil:
		return errors.New("BURROW_PUBLIC_URL must be a base URL without a path, query or user")
	}
	host := asciiLower(u.Hostname())
	if strings.Contains(u.Host, ":") && strings.HasPrefix(u.Host, "[") {
		host = "[" + host + "]"
	}
	port := u.Port()
	if (u.Scheme == "https" && port == "443") || (u.Scheme == "http" && port == "80") {
		port = ""
	}
	if port != "" {
		host += ":" + port
	}
	c.PublicURL = u.Scheme + "://" + host
	c.AllowedDomain = asciiLower(c.AllowedDomain)
	if c.AllowedDomain == "" || strings.ContainsAny(c.AllowedDomain, "@ /") {
		return errors.New("BURROW_ALLOWED_DOMAIN must be a bare domain such as example.org")
	}
	return nil
}

// Options are the injection points of New; the zero value is production (Google's endpoints, the real clock).
type Options struct {
	Now        func() time.Time
	AuthURL    string
	TokenURL   string
	HTTPClient *http.Client
	Logger     *log.Logger // reasons only: never a code, a token, a cookie or a secret
}

// Auth is the sign-in handler.
type Auth struct {
	cfg      Config
	now      func() time.Time
	authURL  string
	tokenURL string
	client   *http.Client
	logger   *log.Logger
}

// New validates cfg and returns the handler.
func New(cfg Config, opts Options) (*Auth, error) {
	if err := cfg.normalize(); err != nil {
		return nil, err
	}
	a := &Auth{cfg: cfg, now: opts.Now, authURL: opts.AuthURL, tokenURL: opts.TokenURL, client: opts.HTTPClient, logger: opts.Logger}
	if a.now == nil {
		a.now = time.Now
	}
	if a.authURL == "" {
		a.authURL = defaultAuthURL
	}
	if a.tokenURL == "" {
		a.tokenURL = defaultTokenURL
	}
	if a.client == nil {
		a.client = &http.Client{Timeout: 10 * time.Second}
	}
	return a, nil
}

type ctxKey struct{}

// Email returns the signed-in user's address from a request that passed Handler.
func Email(ctx context.Context) (string, bool) {
	e, ok := ctx.Value(ctxKey{}).(string)
	return e, ok
}

// Handler serves /auth/login, /auth/callback and /auth/logout itself and sends every other path to next only for
// a request with a valid session. A browser GET (Accept text/html) without one is redirected to /auth/login;
// anything else gets 401.
func (a *Auth) Handler(next http.Handler) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /auth/login", a.login)
	mux.HandleFunc("GET /auth/callback", a.callback)
	mux.HandleFunc("POST /auth/logout", a.logout)
	mux.HandleFunc("/auth/", func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/auth/login", "/auth/callback", "/auth/logout":
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		default:
			http.NotFound(w, r)
		}
	})
	mux.Handle("/", a.require(next))
	return mux
}

// LocalOnly is the web interface's no-login mode, for a laptop with no network. It passes a request to next only
// when its Host header names a loopback address, so a web page on another site cannot read the catalog through
// DNS rebinding; any other Host gets 403. It does no sign-in at all, so it is safe only on a loopback listener,
// which BURROW_WEB_LOCAL=1 insists on.
func LocalOnly(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host := r.Host
		if h, _, err := net.SplitHostPort(host); err == nil {
			host = h
		}
		host = strings.Trim(host, "[]")
		if host != "localhost" && host != "127.0.0.1" && host != "::1" {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (a *Auth) require(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if c, err := r.Cookie(sessionCookie); err == nil {
			if email, ok := a.readSession(c.Value); ok {
				next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), ctxKey{}, email)))
				return
			}
		}
		w.Header().Set("Cache-Control", "no-store")
		if (r.Method == http.MethodGet || r.Method == http.MethodHead) && strings.Contains(r.Header.Get("Accept"), "text/html") {
			http.Redirect(w, r, "/auth/login", http.StatusFound)
			return
		}
		http.Error(w, "unauthorized", http.StatusUnauthorized)
	})
}

func (a *Auth) logf(format string, args ...any) {
	if a.logger != nil {
		a.logger.Printf(format, args...)
	}
}

func (a *Auth) login(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	raw := make([]byte, 16)
	if _, err := rand.Read(raw); err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	state := base64.RawURLEncoding.EncodeToString(raw)
	vraw := make([]byte, 32)
	if _, err := rand.Read(vraw); err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	verifier := base64.RawURLEncoding.EncodeToString(vraw)
	challenge := sha256.Sum256([]byte(verifier))
	exp := a.now().Add(stateTTL)
	http.SetCookie(w, &http.Cookie{Name: stateCookie, Value: a.sign("state", state, verifier, strconv.FormatInt(exp.Unix(), 10)),
		Path: "/", MaxAge: int(stateTTL / time.Second), Expires: exp, HttpOnly: true, Secure: true, SameSite: http.SameSiteLaxMode})
	q := url.Values{
		"client_id": {a.cfg.ClientID}, "redirect_uri": {a.cfg.PublicURL + "/auth/callback"}, "response_type": {"code"},
		"scope": {"openid email"}, "state": {state}, "hd": {a.cfg.AllowedDomain}, "prompt": {"select_account"},
		"code_challenge": {base64.RawURLEncoding.EncodeToString(challenge[:])}, "code_challenge_method": {"S256"},
	}
	http.Redirect(w, r, a.authURL+"?"+q.Encode(), http.StatusFound)
}

// fail answers a refused sign-in. The reason is logged as fixed text, never with request or token values.
func (a *Auth) fail(w http.ResponseWriter, status int, reason string) {
	a.logf("sign-in refused: %s", reason)
	http.Error(w, "sign-in failed", status)
}

func (a *Auth) callback(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	q := r.URL.Query()
	c, err := r.Cookie(stateCookie)
	if err != nil {
		a.fail(w, http.StatusForbidden, "no state cookie")
		return
	}
	// The state cookie is single use: it is cleared whatever the outcome.
	http.SetCookie(w, &http.Cookie{Name: stateCookie, Path: "/", MaxAge: -1, HttpOnly: true, Secure: true, SameSite: http.SameSiteLaxMode})
	state, verifier, ok := a.readState(c.Value)
	if !ok || q.Get("state") == "" || !hmac.Equal([]byte(q.Get("state")), []byte(state)) {
		a.fail(w, http.StatusForbidden, "state does not match")
		return
	}
	if q.Get("error") != "" {
		a.fail(w, http.StatusForbidden, "Google returned an error")
		return
	}
	if q.Get("code") == "" {
		a.fail(w, http.StatusBadRequest, "no code")
		return
	}
	claims, err := a.exchange(r.Context(), q.Get("code"), verifier)
	if err != nil {
		a.fail(w, http.StatusBadGateway, err.Error())
		return
	}
	email, err := a.check(claims)
	if err != nil {
		a.fail(w, http.StatusForbidden, err.Error())
		return
	}
	exp := a.now().Add(sessionTTL)
	http.SetCookie(w, &http.Cookie{Name: sessionCookie, Value: a.sessionValue(email, exp), Path: "/",
		MaxAge: int(sessionTTL / time.Second), Expires: exp, HttpOnly: true, Secure: true, SameSite: http.SameSiteLaxMode})
	a.logf("sign-in: %q", email)
	http.Redirect(w, r, "/", http.StatusFound)
}

func (a *Auth) logout(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if o := r.Header.Get("Origin"); o != "" && o != a.cfg.PublicURL {
		http.Error(w, "cross-origin request refused", http.StatusForbidden)
		return
	}
	if c, err := r.Cookie(sessionCookie); err == nil {
		if email, ok := a.readSession(c.Value); ok {
			a.logf("sign-out: %q", email)
		}
	}
	for _, name := range []string{sessionCookie, stateCookie} {
		http.SetCookie(w, &http.Cookie{Name: name, Path: "/", MaxAge: -1, HttpOnly: true, Secure: true, SameSite: http.SameSiteLaxMode})
	}
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

type idClaims struct {
	Iss           string          `json:"iss"`
	Aud           json.RawMessage `json:"aud"`
	Exp           json.Number     `json:"exp"`
	Email         string          `json:"email"`
	EmailVerified json.RawMessage `json:"email_verified"`
	HD            string          `json:"hd"`
}

// exchange trades the code for the id_token claims. Errors are fixed strings without any response content.
func (a *Auth) exchange(ctx context.Context, code, verifier string) (idClaims, error) {
	form := url.Values{"code": {code}, "client_id": {a.cfg.ClientID}, "client_secret": {a.cfg.ClientSecret},
		"redirect_uri": {a.cfg.PublicURL + "/auth/callback"}, "grant_type": {"authorization_code"}, "code_verifier": {verifier}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.tokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return idClaims{}, errors.New("cannot build the token request")
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := a.client.Do(req)
	if err != nil {
		return idClaims{}, errors.New("token endpoint unreachable")
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxTokenBody))
	if err != nil {
		return idClaims{}, errors.New("token response unreadable")
	}
	if resp.StatusCode != http.StatusOK {
		return idClaims{}, fmt.Errorf("token endpoint answered %d", resp.StatusCode)
	}
	var tr struct {
		IDToken string `json:"id_token"`
	}
	if json.Unmarshal(body, &tr) != nil || tr.IDToken == "" {
		return idClaims{}, errors.New("token response has no id_token")
	}
	parts := strings.Split(tr.IDToken, ".")
	if len(parts) != 3 {
		return idClaims{}, errors.New("id_token is malformed")
	}
	payload, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[1], "="))
	if err != nil {
		return idClaims{}, errors.New("id_token is malformed")
	}
	var c idClaims
	if json.Unmarshal(payload, &c) != nil {
		return idClaims{}, errors.New("id_token is malformed")
	}
	return c, nil
}

// check applies the claim rules and returns the lowercased email.
func (a *Auth) check(c idClaims) (string, error) {
	if c.Iss != "https://accounts.google.com" && c.Iss != "accounts.google.com" {
		return "", errors.New("id_token issuer is not Google")
	}
	if !audienceHas(c.Aud, a.cfg.ClientID) {
		return "", errors.New("id_token audience is not this client")
	}
	exp, err := c.Exp.Int64()
	if err != nil || exp <= a.now().Unix() {
		return "", errors.New("id_token is expired or has no expiry")
	}
	if !truthy(c.EmailVerified) {
		return "", errors.New("email is not verified")
	}
	if asciiLower(c.HD) != a.cfg.AllowedDomain {
		return "", errors.New("id_token hosted domain is not the allowed domain")
	}
	if !emailAllowed(c.Email, a.cfg.AllowedDomain) {
		return "", errors.New("email is outside the allowed domain")
	}
	return asciiLower(c.Email), nil
}

// audienceHas reports whether the aud claim, a string or a list of strings, holds id.
func audienceHas(raw json.RawMessage, id string) bool {
	var one string
	if json.Unmarshal(raw, &one) == nil {
		return one == id
	}
	var many []string
	if json.Unmarshal(raw, &many) == nil {
		for _, s := range many {
			if s == id {
				return true
			}
		}
	}
	return false
}

// truthy accepts the JSON true and the text "true", the two spellings Google has used.
func truthy(raw json.RawMessage) bool {
	var b bool
	if json.Unmarshal(raw, &b) == nil {
		return b
	}
	var s string
	return json.Unmarshal(raw, &s) == nil && s == "true"
}

// asciiLower lowercases A to Z only. The domain checks compare exactly after it, with no Unicode case folding.
func asciiLower(s string) string {
	b := []byte(s)
	for i, c := range b {
		if c >= 'A' && c <= 'Z' {
			b[i] = c + 'a' - 'A'
		}
	}
	return string(b)
}

// emailAllowed reports whether email has one "@", a local part and exactly the domain, both sides ASCII-lowercased.
func emailAllowed(email, domain string) bool {
	local, dom, ok := strings.Cut(email, "@")
	return ok && local != "" && !strings.Contains(dom, "@") && asciiLower(dom) == asciiLower(domain)
}

// ---- signed cookies ----

// sign returns "<fields joined by .>.<mac>" under the session secret, bound to purpose so a cookie of one kind
// cannot be read as another.
func (a *Auth) sign(purpose string, fields ...string) string {
	body := strings.Join(fields, ".")
	return body + "." + a.mac(purpose, body)
}

func (a *Auth) mac(purpose, body string) string {
	m := hmac.New(sha256.New, []byte(a.cfg.SessionSecret))
	m.Write([]byte("burrow-" + purpose + "\n" + body))
	return base64.RawURLEncoding.EncodeToString(m.Sum(nil))
}

// readState returns the state and the PKCE verifier of a valid, unexpired state cookie value
// "<state>.<verifier>.<exp>.<mac>".
func (a *Auth) readState(v string) (state, verifier string, ok bool) {
	parts := strings.Split(v, ".")
	if len(parts) != 4 || parts[0] == "" || parts[1] == "" {
		return "", "", false
	}
	if !hmac.Equal([]byte(parts[3]), []byte(a.mac("state", strings.Join(parts[:3], ".")))) {
		return "", "", false
	}
	exp, err := strconv.ParseInt(parts[2], 10, 64)
	if err != nil || exp <= a.now().Unix() {
		return "", "", false
	}
	return parts[0], parts[1], true
}

type sessionPayload struct {
	Email string `json:"e"`
	Exp   int64  `json:"x"`
}

func (a *Auth) sessionValue(email string, exp time.Time) string {
	b, _ := json.Marshal(sessionPayload{Email: email, Exp: exp.Unix()})
	p := base64.RawURLEncoding.EncodeToString(b)
	return p + "." + a.mac("session", p)
}

// readSession returns the email of a valid, unexpired session cookie value "<payload>.<mac>" whose address is
// still inside the allowed domain.
func (a *Auth) readSession(v string) (string, bool) {
	parts := strings.Split(v, ".")
	if len(parts) != 2 || !hmac.Equal([]byte(parts[1]), []byte(a.mac("session", parts[0]))) {
		return "", false
	}
	b, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return "", false
	}
	var p sessionPayload
	if json.Unmarshal(b, &p) != nil || p.Exp <= a.now().Unix() || !emailAllowed(p.Email, a.cfg.AllowedDomain) {
		return "", false
	}
	return p.Email, true
}
