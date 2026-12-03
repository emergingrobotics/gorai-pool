package main

// Login with Cognito (web/VISION.md, "Security"): the Hosted UI, OAuth
// authorization code with PKCE, a confidential client (the code exchange
// happens here, with the client secret). The ID token must carry the
// configured Cognito group. Sessions live in memory; the browser holds only an
// HttpOnly session cookie. Every change needs the session's CSRF token.

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"
)

const (
	sessionCookie = "pool_session"
	loginCookie   = "pool_login"
	sessionTTL    = 12 * time.Hour
	loginTTL      = 10 * time.Minute
)

type session struct {
	email   string
	csrf    string
	expires time.Time
}

// Auth handles login, logout and sessions.
type Auth struct {
	cfg      *Config
	key      []byte // signs the login cookie
	oauth    *oauth2.Config
	verifier *oidc.IDTokenVerifier
	logout   string // Cognito's /logout endpoint ("" in dev mode)
	now      func() time.Time

	mu       sync.Mutex
	sessions map[string]*session
	limiter  *limiter
}

func newAuth(ctx context.Context, cfg *Config) (*Auth, error) {
	a := &Auth{cfg: cfg, now: time.Now, sessions: map[string]*session{}, limiter: newLimiter(20, time.Minute)}
	a.key = make([]byte, 32)
	if _, err := rand.Read(a.key); err != nil {
		return nil, err
	}
	if cfg.DevUser != "" {
		return a, nil
	}
	provider, err := oidc.NewProvider(ctx, cfg.Issuer)
	if err != nil {
		return nil, fmt.Errorf("Cognito discovery (%s): %w", cfg.Issuer, err)
	}
	a.oauth = &oauth2.Config{
		ClientID:     cfg.ClientID,
		ClientSecret: cfg.ClientSecret,
		Endpoint:     provider.Endpoint(),
		RedirectURL:  cfg.BaseURL + "/callback",
		Scopes:       []string{oidc.ScopeOpenID, "email", "profile"},
	}
	a.verifier = provider.Verifier(&oidc.Config{ClientID: cfg.ClientID})
	au, err := url.Parse(provider.Endpoint().AuthURL)
	if err != nil {
		return nil, err
	}
	a.logout = au.Scheme + "://" + au.Host + "/logout"
	return a, nil
}

func randomString(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

func (a *Auth) secure() bool { return strings.HasPrefix(a.cfg.BaseURL, "https://") }

func (a *Auth) setCookie(w http.ResponseWriter, name, value string, maxAge time.Duration) {
	http.SetCookie(w, &http.Cookie{Name: name, Value: value, Path: "/", HttpOnly: true, Secure: a.secure(),
		SameSite: http.SameSiteLaxMode, MaxAge: int(maxAge.Seconds())})
}

// loginState is what /login hands to /callback, in a signed cookie.
type loginState struct {
	State    string `json:"s"`
	Nonce    string `json:"n"`
	Verifier string `json:"v"`
	Expires  int64  `json:"e"`
}

func (a *Auth) sign(b []byte) string {
	m := hmac.New(sha256.New, a.key)
	m.Write(b)
	return base64.RawURLEncoding.EncodeToString(b) + "." + base64.RawURLEncoding.EncodeToString(m.Sum(nil))
}

func (a *Auth) unsign(s string) ([]byte, bool) {
	p, sig, ok := strings.Cut(s, ".")
	if !ok {
		return nil, false
	}
	b, err1 := base64.RawURLEncoding.DecodeString(p)
	want, err2 := base64.RawURLEncoding.DecodeString(sig)
	if err1 != nil || err2 != nil {
		return nil, false
	}
	m := hmac.New(sha256.New, a.key)
	m.Write(b)
	return b, hmac.Equal(m.Sum(nil), want)
}

// handleLogin sends the browser to Cognito's Hosted UI.
func (a *Auth) handleLogin(w http.ResponseWriter, r *http.Request) {
	if !a.limiter.allow(clientIP(r)) {
		http.Error(w, "too many attempts; wait a minute", http.StatusTooManyRequests)
		return
	}
	if a.cfg.DevUser != "" {
		a.startSession(w, a.cfg.DevUser)
		http.Redirect(w, r, "/", http.StatusFound)
		return
	}
	st := loginState{State: randomString(24), Nonce: randomString(24), Verifier: oauth2.GenerateVerifier(),
		Expires: a.now().Add(loginTTL).Unix()}
	b, _ := json.Marshal(st)
	a.setCookie(w, loginCookie, a.sign(b), loginTTL)
	http.Redirect(w, r, a.oauth.AuthCodeURL(st.State, oidc.Nonce(st.Nonce), oauth2.S256ChallengeOption(st.Verifier)), http.StatusFound)
}

// handleCallback finishes the login: checks state, exchanges the code, checks
// the ID token, its nonce and the group, and starts a session.
func (a *Auth) handleCallback(w http.ResponseWriter, r *http.Request) {
	if !a.limiter.allow(clientIP(r)) {
		http.Error(w, "too many attempts; wait a minute", http.StatusTooManyRequests)
		return
	}
	if a.cfg.DevUser != "" {
		http.Redirect(w, r, "/", http.StatusFound)
		return
	}
	c, err := r.Cookie(loginCookie)
	a.setCookie(w, loginCookie, "", -time.Second)
	if err != nil {
		a.fail(w, "the login took too long or cookies are blocked; try again", http.StatusBadRequest)
		return
	}
	b, ok := a.unsign(c.Value)
	var st loginState
	if !ok || json.Unmarshal(b, &st) != nil || a.now().Unix() > st.Expires {
		a.fail(w, "the login took too long; try again", http.StatusBadRequest)
		return
	}
	if e := r.URL.Query().Get("error"); e != "" {
		a.fail(w, "Cognito said: "+e, http.StatusUnauthorized)
		return
	}
	if subtle.ConstantTimeCompare([]byte(r.URL.Query().Get("state")), []byte(st.State)) != 1 {
		a.fail(w, "the login did not match; try again", http.StatusBadRequest)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	tok, err := a.oauth.Exchange(ctx, r.URL.Query().Get("code"), oauth2.VerifierOption(st.Verifier))
	if err != nil {
		a.fail(w, "the login could not be completed; try again", http.StatusBadGateway)
		return
	}
	raw, _ := tok.Extra("id_token").(string)
	idt, err := a.verifier.Verify(ctx, raw)
	if err != nil || subtle.ConstantTimeCompare([]byte(idt.Nonce), []byte(st.Nonce)) != 1 {
		a.fail(w, "the login could not be verified; try again", http.StatusUnauthorized)
		return
	}
	var claims map[string]any
	if err := idt.Claims(&claims); err != nil {
		a.fail(w, "the login could not be verified; try again", http.StatusUnauthorized)
		return
	}
	email, err := allowed(claims, a.cfg.Group)
	if err != nil {
		a.fail(w, err.Error(), http.StatusForbidden)
		return
	}
	a.startSession(w, email)
	http.Redirect(w, r, "/", http.StatusFound)
}

// allowed checks the ID token's claims: a verified email and membership of group.
func allowed(claims map[string]any, group string) (string, error) {
	email, _ := claims["email"].(string)
	if email == "" {
		return "", errors.New("your account has no email address")
	}
	if v, ok := claims["email_verified"]; ok && v != true && v != "true" {
		return "", errors.New("your email address is not verified")
	}
	groups, _ := claims["cognito:groups"].([]any)
	for _, g := range groups {
		if g == group {
			return email, nil
		}
	}
	return "", fmt.Errorf("%s is not allowed to control the pool (ask to be added to the %q group)", email, group)
}

func (a *Auth) fail(w http.ResponseWriter, msg string, code int) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(code)
	fmt.Fprintln(w, msg)
	fmt.Fprintln(w, "\nBack to the pool: /")
}

func (a *Auth) startSession(w http.ResponseWriter, email string) {
	id := randomString(32)
	a.mu.Lock()
	now := a.now()
	for k, s := range a.sessions {
		if now.After(s.expires) {
			delete(a.sessions, k)
		}
	}
	a.sessions[id] = &session{email: email, csrf: randomString(24), expires: now.Add(sessionTTL)}
	a.mu.Unlock()
	a.setCookie(w, sessionCookie, id, sessionTTL)
}

// session returns the request's session, or nil.
func (a *Auth) session(r *http.Request) *session {
	c, err := r.Cookie(sessionCookie)
	if err != nil {
		return nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	s := a.sessions[c.Value]
	if s == nil || a.now().After(s.expires) {
		delete(a.sessions, c.Value)
		return nil
	}
	return s
}

func (a *Auth) handleLogout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(sessionCookie); err == nil {
		a.mu.Lock()
		delete(a.sessions, c.Value)
		a.mu.Unlock()
	}
	a.setCookie(w, sessionCookie, "", -time.Second)
	if a.logout == "" {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	q := url.Values{"client_id": {a.cfg.ClientID}, "logout_uri": {a.cfg.BaseURL + "/"}}
	http.Redirect(w, r, a.logout+"?"+q.Encode(), http.StatusSeeOther)
}

func (a *Auth) validToken(s *session, tok string) bool {
	return tok != "" && subtle.ConstantTimeCompare([]byte(tok), []byte(s.csrf)) == 1
}

// checkCSRF: a change must carry the session's token, and come from our origin.
func (a *Auth) checkCSRF(r *http.Request, s *session) bool {
	if !a.validToken(s, r.Header.Get("X-CSRF-Token")) {
		return false
	}
	if o := r.Header.Get("Origin"); o != "" && o != a.cfg.BaseURL {
		return false
	}
	return true
}

// clientIP is the browser's address: Caddy's X-Forwarded-For when the request
// comes from it (localhost), else the peer.
func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
		if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
			parts := strings.Split(xff, ",")
			return strings.TrimSpace(parts[len(parts)-1])
		}
	}
	return host
}

// limiter allows n requests per window per key.
type limiter struct {
	n      int
	window time.Duration
	mu     sync.Mutex
	seen   map[string][]time.Time
}

func newLimiter(n int, window time.Duration) *limiter {
	return &limiter{n: n, window: window, seen: map[string][]time.Time{}}
}

func (l *limiter) allow(key string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	if len(l.seen) > 10000 {
		l.seen = map[string][]time.Time{}
	}
	keep := l.seen[key][:0]
	for _, t := range l.seen[key] {
		if now.Sub(t) < l.window {
			keep = append(keep, t)
		}
	}
	if len(keep) >= l.n {
		l.seen[key] = keep
		return false
	}
	l.seen[key] = append(keep, now)
	return true
}
