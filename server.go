package main

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

const sessionCookieName = "khnum_session"

// Server serves the loopback-only health panel and authenticated JSON API.
type Server struct {
	cfg      *PanelConfig
	store    *Store
	token    string
	now      func() time.Time
	mu       sync.RWMutex
	sessions map[string]time.Time
	mux      *http.ServeMux
}

func generateRandomToken() (string, error) {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

// validateLoopbackAddr ensures the server only binds to a loopback interface.
func validateLoopbackAddr(addr string) error {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("invalid listen address %q: %w", addr, err)
	}
	if host == "" {
		return fmt.Errorf("listen address %q must specify a loopback host (127.0.0.1, ::1 or localhost)", addr)
	}
	if port == "" {
		return fmt.Errorf("listen address %q must specify a port", addr)
	}
	if strings.EqualFold(host, "localhost") {
		return nil
	}
	ip := net.ParseIP(host)
	if ip == nil || !ip.IsLoopback() {
		return fmt.Errorf("refusing to listen on non-loopback address %q", addr)
	}
	return nil
}

func isLoopbackHost(host string) bool {
	h := host
	if strings.HasPrefix(h, "[") && strings.HasSuffix(h, "]") {
		h = strings.TrimPrefix(strings.TrimSuffix(h, "]"), "[")
	}
	if strings.EqualFold(h, "localhost") {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

func NewServer(cfg *PanelConfig, store *Store, token string, now func() time.Time) (*Server, error) {
	if token == "" {
		var err error
		token, err = generateRandomToken()
		if err != nil {
			return nil, fmt.Errorf("generate token: %w", err)
		}
	}
	if now == nil {
		now = func() time.Time { return time.Now().UTC() }
	}
	s := &Server{
		cfg:      cfg,
		store:    store,
		token:    token,
		now:      now,
		sessions: make(map[string]time.Time),
		mux:      http.NewServeMux(),
	}
	s.routes()
	return s, nil
}

func (s *Server) Token() string {
	return s.token
}

func (s *Server) routes() {
	s.mux.HandleFunc("/", s.handleIndex)
	s.mux.HandleFunc("/static/", s.handleStatic)
	s.mux.HandleFunc("/session", s.handleSessionCreate)
	s.mux.HandleFunc("/session/logout", s.handleSessionLogout)
	s.mux.HandleFunc("/api/overview", s.handleAPIOverview)
}

func (s *Server) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		setSecurityHeaders(w)
		if !isAllowedBrowserRequest(r) {
			writeJSONError(w, http.StatusForbidden, "foreign or cross-origin browser request rejected")
			return
		}
		s.mux.ServeHTTP(w, r)
	})
}

func setSecurityHeaders(w http.ResponseWriter) {
	h := w.Header()
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("X-Frame-Options", "DENY")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("Cache-Control", "no-store")
	h.Set("Content-Security-Policy", "default-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'")
}

// isAllowedBrowserRequest blocks DNS rebinding, cross-origin requests, and cross-port browser fetches.
func isAllowedBrowserRequest(r *http.Request) bool {
	reqHost := r.Host
	if reqHost == "" {
		return false
	}
	hostOnly := reqHost
	if h, _, err := net.SplitHostPort(reqHost); err == nil {
		hostOnly = h
	}
	if !isLoopbackHost(hostOnly) {
		return false
	}

	if origin := r.Header.Get("Origin"); origin != "" {
		if origin == "null" {
			return false
		}
		u, err := url.Parse(origin)
		if err != nil || u.Scheme != "http" || u.Host == "" {
			return false
		}
		if !isLoopbackHost(u.Hostname()) {
			return false
		}
		if !strings.EqualFold(u.Host, reqHost) {
			return false
		}
	}

	if site := r.Header.Get("Sec-Fetch-Site"); site != "" {
		// Reject cross-site and same-site (e.g. another localhost port) browser requests.
		if site != "same-origin" && site != "none" {
			return false
		}
	}

	return true
}

func (s *Server) validToken(candidate string) bool {
	if candidate == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(candidate), []byte(s.token)) == 1
}

func (s *Server) hasValidSession(r *http.Request) bool {
	c, err := r.Cookie(sessionCookieName)
	if err != nil || c.Value == "" {
		return false
	}
	s.mu.RLock()
	_, ok := s.sessions[c.Value]
	s.mu.RUnlock()
	return ok
}

func (s *Server) isAPIAuthenticated(r *http.Request) bool {
	if s.hasValidSession(r) {
		return true
	}
	auth := r.Header.Get("Authorization")
	if strings.HasPrefix(auth, "Bearer ") {
		return s.validToken(strings.TrimPrefix(auth, "Bearer "))
	}
	return false
}

func (s *Server) handleIndex(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write(indexHTML)
}

func (s *Server) handleStatic(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	serveStaticAsset(w, r)
}

func (s *Server) handleSessionCreate(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	var candidate string
	ct := r.Header.Get("Content-Type")
	if strings.HasPrefix(ct, "application/json") {
		var body struct {
			Token string `json:"token"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeJSONError(w, http.StatusBadRequest, "invalid request body")
			return
		}
		candidate = strings.TrimSpace(body.Token)
	} else {
		if err := r.ParseForm(); err != nil {
			writeJSONError(w, http.StatusBadRequest, "invalid form data")
			return
		}
		candidate = strings.TrimSpace(r.FormValue("token"))
	}

	if !s.validToken(candidate) {
		if strings.HasPrefix(ct, "application/json") {
			writeJSONError(w, http.StatusUnauthorized, "invalid session token")
			return
		}
		http.Redirect(w, r, "/?error=invalid_token", http.StatusSeeOther)
		return
	}

	sid, err := generateRandomToken()
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "could not create session")
		return
	}
	s.mu.Lock()
	s.sessions[sid] = s.now()
	s.mu.Unlock()

	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    sid,
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
	})
	if strings.HasPrefix(ct, "application/json") {
		writeJSON(w, http.StatusOK, map[string]bool{"authenticated": true})
		return
	}
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (s *Server) handleSessionLogout(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if c, err := r.Cookie(sessionCookieName); err == nil && c.Value != "" {
		s.mu.Lock()
		delete(s.sessions, c.Value)
		s.mu.Unlock()
	}
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
	})
	if strings.Contains(r.Header.Get("Accept"), "application/json") || strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
		writeJSON(w, http.StatusOK, map[string]bool{"authenticated": false})
		return
	}
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (s *Server) handleAPIOverview(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if !s.isAPIAuthenticated(r) {
		writeJSONError(w, http.StatusUnauthorized, "authentication required")
		return
	}
	// Reject any unexpected query parameters (e.g. client-supplied URLs or targets).
	q := r.URL.Query()
	for key := range q {
		if key != "scope" {
			writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("unsupported query parameter %q", key))
			return
		}
	}
	scopeID := q.Get("scope")
	states, err := s.store.AllStates(r.Context())
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "could not read check state")
		return
	}
	overview, err := EvaluateScope(s.cfg, scopeID, states, s.now())
	if err != nil {
		writeJSONError(w, http.StatusNotFound, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, overview)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeJSONError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}
