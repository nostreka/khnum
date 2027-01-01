package main

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const sessionCookieName = "khnum_session"

type sessionRecord struct {
	access     string
	expires    time.Time
	actor      string
	canRecheck bool
}

// Principal identifies an authenticated caller and its allowed actions.
type Principal struct {
	Actor      string
	CanApply   bool
	CanRecheck bool
	CanEdit    bool
	CanCommit  bool
	agent      *AgentSpec // set when a program with its own token calls
}

// Server serves the health panel and authenticated JSON API.
type Server struct {
	remote        *remoteAuth
	cfg           atomic.Pointer[PanelConfig] // replaced when a runner sends a new list
	store         *Store
	rechecks      *RecheckManager
	runs          *OperationRuns
	token         string
	readOnlyToken string
	now           func() time.Time
	mu            sync.RWMutex
	sessions      map[string]sessionRecord
	mux           *http.ServeMux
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
		store:    store,
		rechecks: NewRecheckManager(context.Background(), cfg, store, now),
		runs:     NewOperationRuns(context.Background(), store, now, log.New(os.Stderr, "khnum: ", log.LstdFlags)),
		token:    token,
		now:      now,
		sessions: make(map[string]sessionRecord),
		mux:      http.NewServeMux(),
	}
	s.cfg.Store(cfg)
	s.routes()
	return s, nil
}

func (s *Server) config() *PanelConfig { return s.cfg.Load() }

func (s *Server) SetRecheckManager(m *RecheckManager) {
	if m != nil {
		s.rechecks = m
	}
}

func (s *Server) RecheckManager() *RecheckManager {
	return s.rechecks
}

func (s *Server) SetReadOnlyToken(token string) {
	s.readOnlyToken = token
}

func (s *Server) Token() string {
	return s.token
}

func (s *Server) routes() {
	s.mux.HandleFunc("/", s.handleIndex)
	s.mux.HandleFunc("/static/", s.handleStatic)
	s.mux.HandleFunc("/session", s.handleSessionCreate)
	s.mux.HandleFunc("/session/logout", s.handleSessionLogout)
	s.mux.HandleFunc("/api/resources", s.handleResources)
	s.mux.HandleFunc("/api/machines", s.handleMachines)
	s.mux.HandleFunc("/api/checks", s.handleChecks)
	s.mux.HandleFunc("/api/operations", s.handleOperations)
	s.mux.HandleFunc(operationRunsPath, s.handleOperationRuns)
	s.mux.HandleFunc(operationRunsPath+"/", s.handleOperationRuns)
	s.mux.HandleFunc("/api/declaration", s.handleDeclaration)
	s.mux.HandleFunc(changePath, s.handleChange)
	s.mux.HandleFunc("/api/events", s.handleEvents)
	s.mux.HandleFunc("/mcp", s.handleMCP())
	s.mux.HandleFunc("/api/overview", s.handleAPIOverview)
	s.mux.HandleFunc("/api/rechecks", s.handleAPIRechecks)
	s.mux.HandleFunc("/api/rechecks/", s.handleAPIRecheckByID)
}

func (s *Server) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		setSecurityHeaders(w)
		// Machines report with their own token and never with a browser session,
		// so the browser rules below do not apply to them.
		if r.URL.Path == filesystemReportPath {
			s.handleFilesystemReport(w, r)
			return
		}
		if s.remote != nil {
			if !s.remote.allowed(r, s.agent(r) != nil) {
				writeJSONError(w, 403, "foreign browser request rejected")
				return
			}
			if r.Method == http.MethodGet {
				switch r.URL.Path {
				case "/oidc/login":
					s.remote.login(w, r)
					return
				case "/oidc/callback":
					s.callback(w, r)
					return
				}
			}
		} else if !isAllowedBrowserRequest(r) {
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

func tokenEqual(candidate, expected string) bool {
	if candidate == "" || expected == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(candidate), []byte(expected)) == 1
}

func (s *Server) matchToken(candidate string) (actor string, canRecheck bool, ok bool) {
	if tokenEqual(candidate, s.token) {
		return "local-token", true, true
	}
	if s.readOnlyToken != "" && tokenEqual(candidate, s.readOnlyToken) {
		return "readonly-token", false, true
	}
	return "", false, false
}

func (s *Server) authenticate(r *http.Request) (Principal, bool) {
	if a := s.agent(r); a != nil {
		return a.principal(), true
	}
	if s.remote != nil {
		c, err := r.Cookie(remoteCookie)
		if err != nil {
			return Principal{}, false
		}
		return s.remotePrincipal(r.Context(), c.Value)
	}
	if c, err := r.Cookie(sessionCookieName); err == nil && c.Value != "" {
		s.mu.RLock()
		rec, ok := s.sessions[c.Value]
		s.mu.RUnlock()
		if ok {
			return Principal{Actor: rec.actor, CanRecheck: rec.canRecheck, CanApply: rec.canRecheck, CanEdit: rec.canRecheck, CanCommit: rec.canRecheck}, true
		}
	}
	auth := r.Header.Get("Authorization")
	if strings.HasPrefix(auth, "Bearer ") {
		if actor, canRecheck, ok := s.matchToken(strings.TrimPrefix(auth, "Bearer ")); ok {
			return Principal{Actor: actor, CanRecheck: canRecheck, CanApply: canRecheck, CanEdit: canRecheck, CanCommit: canRecheck}, true
		}
	}
	return Principal{}, false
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
	page := strings.Replace(string(indexHTML), `lang="en"`, `lang="`+s.config().Language+`"`, 1)
	if s.remote != nil {
		page = strings.Replace(page, "<body>", `<body data-remote>`, 1)
	}
	_, _ = io.WriteString(w, page)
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
	if s.remote != nil {
		writeJSONError(w, 403, "OIDC sign-in required")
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

	_, canRecheck, ok := s.matchToken(candidate)
	if !ok {
		if strings.HasPrefix(ct, "application/json") {
			writeJSONError(w, http.StatusUnauthorized, "invalid session token")
			return
		}
		http.Redirect(w, r, "/?error=invalid_token", http.StatusSeeOther)
		return
	}
	actor := "local-session"
	if !canRecheck {
		actor = "readonly-session"
	}

	sid, err := generateRandomToken()
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "could not create session")
		return
	}
	s.mu.Lock()
	s.sessions[sid] = sessionRecord{
		actor:      actor,
		canRecheck: canRecheck,
	}
	s.mu.Unlock()

	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    sid,
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
	})
	if strings.HasPrefix(ct, "application/json") {
		writeJSON(w, http.StatusOK, map[string]any{"authenticated": true, "can_recheck": canRecheck})
		return
	}
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (s *Server) handleSessionLogout(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	name := sessionCookieName
	if s.remote != nil {
		name = remoteCookie
	}
	if c, err := r.Cookie(name); err == nil {
		s.mu.Lock()
		delete(s.sessions, c.Value)
		s.mu.Unlock()
	}
	if s.remote != nil {
		setRemoteCookie(w, name, "", -1)
	} else {
		http.SetCookie(w, &http.Cookie{
			Name:     sessionCookieName,
			Value:    "",
			Path:     "/",
			MaxAge:   -1,
			HttpOnly: true,
			SameSite: http.SameSiteStrictMode,
		})
	}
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
	principal, ok := s.authenticate(r)
	if !ok {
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
	cfg := s.config()
	states, err := s.store.AllStates(r.Context())
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "could not read check state")
		return
	}
	overview, err := EvaluateScope(cfg, scopeID, states, s.now())
	if err != nil {
		writeJSONError(w, http.StatusNotFound, err.Error())
		return
	}
	if cfg.Updates != nil {
		s.store.updates.apply(cfg, overview.Resources, s.now())
	}
	if cfg.Backups != nil {
		feed, copies, err := s.store.Backups(r.Context())
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, "could not read backup state")
			return
		}
		view := cfg.Backups.EvaluateBackups(feed, copies, s.now())
		cfg.linkBackups(view)
		overview.addBackups(view)
	}
	if cfg.Deployments != nil {
		feed, err := s.store.Deployments(r.Context())
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, "could not read deployment state")
			return
		}
		overview.addDeployments(cfg.EvaluateDeployments(feed, s.now()))
	}
	overview.Capabilities = &SessionCapabilities{
		Actor:       principal.Actor,
		CanRecheck:  principal.CanRecheck,
		CanApply:    principal.CanApply,
		Declaration: cfg.Declaration != nil,
	}
	writeJSON(w, http.StatusOK, overview)
}

func (s *Server) handleAPIRechecks(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		s.handleAPIListRechecks(w, r)
	case http.MethodPost:
		s.handleAPITriggerRecheck(w, r)
	default:
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

func (s *Server) handleAPIListRechecks(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.authenticate(r); !ok {
		writeJSONError(w, http.StatusUnauthorized, "authentication required")
		return
	}
	q := r.URL.Query()
	for key := range q {
		if key != "check_id" && key != "limit" {
			writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("unsupported query parameter %q", key))
			return
		}
	}
	checkID := strings.TrimSpace(q.Get("check_id"))
	if checkID != "" {
		if _, ok := s.config().Check(checkID); !ok {
			writeJSONError(w, http.StatusNotFound, fmt.Sprintf("unknown check %q", checkID))
			return
		}
	}
	limit := 20
	if rawLimit := q.Get("limit"); rawLimit != "" {
		parsed, err := strconv.Atoi(rawLimit)
		if err != nil || parsed <= 0 || parsed > 100 {
			writeJSONError(w, http.StatusBadRequest, "limit must be an integer between 1 and 100")
			return
		}
		limit = parsed
	}
	ops, err := s.store.ListRecheckOperations(r.Context(), checkID, limit)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "could not read recheck history")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"operations": ops})
}

func (s *Server) handleAPITriggerRecheck(w http.ResponseWriter, r *http.Request) {
	principal, ok := s.authenticate(r)
	if !ok {
		writeJSONError(w, http.StatusUnauthorized, "authentication required")
		return
	}
	if !principal.CanRecheck {
		writeJSONError(w, http.StatusForbidden, "recheck permission required")
		return
	}
	if len(r.URL.Query()) > 0 {
		writeJSONError(w, http.StatusBadRequest, "query parameters are not supported for recheck creation")
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	var body struct {
		CheckID string `json:"check_id"`
	}
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&body); err != nil {
		writeJSONError(w, http.StatusBadRequest, "expected JSON body with only check_id")
		return
	}
	if err := dec.Decode(new(any)); err != io.EOF {
		writeJSONError(w, http.StatusBadRequest, "expected a single JSON object")
		return
	}
	body.CheckID = strings.TrimSpace(body.CheckID)
	if body.CheckID == "" {
		writeJSONError(w, http.StatusBadRequest, "check_id is required")
		return
	}

	var authorize func(context.Context) bool
	if principal.agent != nil {
		authorize = func(context.Context) bool {
			a := s.agent(r)
			return a != nil && a.Recheck && a.ID == principal.agent.ID
		}
	} else if s.remote != nil {
		cookie, _ := r.Cookie(remoteCookie) // authenticated above
		authorize = func(ctx context.Context) bool {
			p, ok := s.remotePrincipal(ctx, cookie.Value)
			return ok && p.CanRecheck && p.Actor == principal.Actor
		}
	}
	op, dedup, err := s.rechecks.Trigger(body.CheckID, principal.Actor, authorize)
	if err != nil {
		switch {
		case errors.Is(err, errUnknownCheck):
			writeJSONError(w, http.StatusNotFound, err.Error())
		case errors.Is(err, errCheckNotRecheckable):
			writeJSONError(w, http.StatusBadRequest, err.Error())
		case errors.Is(err, errTooManyRechecks):
			writeJSONError(w, http.StatusTooManyRequests, err.Error())
		default:
			writeJSONError(w, http.StatusInternalServerError, "could not start recheck")
		}
		return
	}

	writeJSON(w, http.StatusAccepted, map[string]any{
		"operation":    op,
		"deduplicated": dedup,
	})
}

func (s *Server) handleAPIRecheckByID(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if _, ok := s.authenticate(r); !ok {
		writeJSONError(w, http.StatusUnauthorized, "authentication required")
		return
	}
	if len(r.URL.Query()) > 0 {
		writeJSONError(w, http.StatusBadRequest, "query parameters are not supported")
		return
	}
	id := strings.TrimPrefix(r.URL.Path, "/api/rechecks/")
	if id == "" || strings.Contains(id, "/") {
		writeJSONError(w, http.StatusNotFound, "operation not found")
		return
	}
	op, err := s.store.GetRecheckOperation(r.Context(), id)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "could not read recheck operation")
		return
	}
	if op == nil {
		writeJSONError(w, http.StatusNotFound, "operation not found")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"operation": op})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeJSONError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}
