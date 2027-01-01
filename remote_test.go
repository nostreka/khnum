package main

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
	"golang.org/x/oauth2"
)

func TestRemotePanel(t *testing.T) {
	const origin = "https://panel.example.org"
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: key}, nil)
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	provider := httptest.NewTLSServer(mux)
	defer provider.Close()
	issuer := provider.URL
	expiry := time.Now().Add(time.Hour).Unix()
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]string{"issuer": issuer, "authorization_endpoint": issuer + "/auth", "token_endpoint": issuer + "/token", "jwks_uri": issuer + "/keys", "introspection_endpoint": issuer + "/grant"})
	})
	mux.HandleFunc("/keys", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: &key.PublicKey}}})
	})
	var nonce, challenge atomic.Value
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		if r.FormValue("code") != "fixture-code" || r.FormValue("redirect_uri") != origin+"/oidc/callback" || oauth2.S256ChallengeFromVerifier(r.FormValue("code_verifier")) != challenge.Load() {
			w.WriteHeader(400)
			return
		}
		token, err := jwt.Signed(signer).Claims(map[string]any{"iss": issuer, "sub": "42", "aud": "web", "exp": expiry, "nonce": nonce.Load()}).Serialize()
		if err != nil {
			t.Error(err)
			return
		}
		writeJSON(w, 200, map[string]any{"id_token": token, "access_token": "fixture-access", "token_type": "Bearer", "expires_in": 3600})
	})
	var mode atomic.Value
	mode.Store("reader")
	var grants atomic.Int32
	mux.HandleFunc("/grant", func(w http.ResponseWriter, r *http.Request) {
		id, secret, ok := r.BasicAuth()
		if !ok || id != "web" || secret != "fixture-secret" || r.FormValue("token") != "fixture-access" {
			w.WriteHeader(401)
			return
		}
		roles := map[string]map[string]string{"read": {"org": "example.org"}}
		sub := "42"
		current := mode.Load()
		switch current {
		case "down":
			w.WriteHeader(503)
			return
		case "other":
			sub = "43"
		case "no-read":
			delete(roles, "read")
		case "apply":
			roles["apply"] = roles["read"]
		case "editor":
			roles["edit"] = roles["read"]
		case "operator", "revoke":
			if current == "operator" || grants.Add(1) == 1 {
				roles["recheck"] = roles["read"]
			}
		}
		writeJSON(w, 200, map[string]any{"iss": issuer, "sub": sub, "client_id": "web", "exp": expiry, "active": current != "inactive", "urn:zitadel:iam:org:project:roles": roles})
	})
	path := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(path, []byte("fixture-secret\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("KHNUM_CLIENT_SECRET_FILE", path)
	t.Setenv("KHNUM_ISSUER", issuer)
	t.Setenv("KHNUM_CLIENT_ID", "web")
	t.Setenv("KHNUM_SUBJECT", "42")
	t.Setenv("KHNUM_ORG_ID", "org")
	cfg, err := ParsePanelConfig(samplePanelJSON("https://probe.example.org"))
	if err != nil {
		t.Fatal(err)
	}
	store, err := OpenStore(filepath.Join(t.TempDir(), "panel.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	now := time.Now()
	s, err := NewServer(cfg, store, "fixture-local", func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	s.remote, err = configureRemote(t.Context(), origin, provider.Client(), false)
	if err != nil {
		t.Fatal(err)
	}
	var probes atomic.Int32
	s.rechecks.probe = func(context.Context, CheckSpec) Observation {
		probes.Add(1)
		return Observation{Status: 200, Outcome: "ok"}
	}
	request := func(path, body string, c *http.Cookie, from string, want int) *httptest.ResponseRecorder {
		t.Helper()
		method := "GET"
		if body != "" {
			method = "POST"
		}
		r := httptest.NewRequest(method, origin+path, strings.NewReader(body))
		if c != nil {
			r.AddCookie(c)
		}
		if from != "" {
			r.Header.Set("Origin", from)
		}
		if strings.HasPrefix(path, "/oidc/callback") {
			r.Header.Set("Sec-Fetch-Site", "cross-site")
		}
		r.Header.Set("Authorization", "Bearer fixture-local")
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("%s %s: got %d, want %d", method, strings.Split(path, "?")[0], w.Code, want)
		}
		return w
	}
	login := func() *http.Cookie {
		t.Helper()
		start := request("/oidc/login", "", nil, "", 303).Result()
		loc, err := start.Location()
		if err != nil {
			t.Fatal(err)
		}
		q := loc.Query()
		if q.Get("code_challenge_method") != "S256" || q.Get("nonce") == "" {
			t.Fatal("missing PKCE or nonce")
		}
		nonce.Store(q.Get("nonce"))
		challenge.Store(q.Get("code_challenge"))
		flow := start.Cookies()[0]
		request("/oidc/callback?state=wrong&code=fixture-code", "", flow, "", 403)
		result := request("/oidc/callback?state="+q.Get("state")+"&code=fixture-code", "", flow, "", 303).Result()
		for _, c := range result.Cookies() {
			if c.Name == remoteCookie && c.HttpOnly && c.Secure && c.SameSite == http.SameSiteLaxMode {
				return c
			}
		}
		t.Fatal("missing secure session cookie")
		return nil
	}
	const overview = "/api/overview"
	const checks = "/api/rechecks"
	const body = `{"check_id":"web-ok"}`
	request(overview, "", nil, "", 401)
	request("/session", `{"token":"fixture-local"}`, nil, origin, 403)
	cookie := login()
	mode.Store("apply")
	if !strings.Contains(request(overview, "", cookie, "", 200).Body.String(), `"can_apply":true`) {
		t.Fatal("missing apply permission")
	}
	mode.Store("operator")
	if strings.Contains(request(overview, "", cookie, "", 200).Body.String(), `"can_apply":true`) {
		t.Fatal("recheck allowed a change")
	}
	cfg.Declaration = &DeclarationSpec{}
	request("/api/declaration", "{}", cookie, origin, 403)
	mode.Store("editor")
	request("/api/declaration", "{}", cookie, origin, 400) // allowed, but incomplete
	// Even an editor who knows the owner's preview revision cannot commit.
	request("/api/declaration", `{"base":"`+strings.Repeat("a", 40)+`","save_on":"main"}`, cookie, origin, 403)
	mode.Store("reader")
	cfg.Declaration = nil
	if !strings.Contains(request(overview, "", cookie, "", 200).Body.String(), `"can_recheck":false`) {
		t.Fatal("missing reader capabilities")
	}
	request(checks, body, cookie, origin, 403)
	request(checks, `{"url":"https://other.example.org"}`, cookie, origin, 403)
	for _, m := range []string{"down", "inactive", "other", "no-read"} {
		mode.Store(m)
		request(overview, "", cookie, "", 401)
	}
	mode.Store("operator")
	request(checks, body, cookie, "https://other.example.org", 403)
	request(checks, body, cookie, "", 403)
	request(checks, `{"check_id":"web-ok","url":"https://other.example.org"}`, cookie, origin, 400)
	mode.Store("revoke")
	request(checks, body, cookie, origin, 202)
	s.rechecks.Wait()
	if probes.Load() != 0 {
		t.Fatal("probe ran after revocation")
	}
	mode.Store("operator")
	request(checks, body, cookie, origin, 202)
	s.rechecks.Wait()
	if probes.Load() != 1 {
		t.Fatal("authorized probe did not run")
	}
	history := request(checks, "", cookie, "", 200).Body.Bytes()
	var list struct{ Operations []RecheckOperation }
	if json.Unmarshal(history, &list) != nil || len(list.Operations) != 2 {
		t.Fatal("missing history")
	}
	statuses := map[string]bool{}
	for _, op := range list.Operations {
		if op.Initiator != "oidc:42" {
			t.Fatal("wrong initiator")
		}
		statuses[op.Status] = true
	}
	if !statuses["completed"] || !statuses["interrupted"] {
		t.Fatal("unexpected operation status")
	}
	for _, sensitive := range []string{"fixture-", cookie.Value, nonce.Load().(string)} {
		if strings.Contains(string(history), sensitive) {
			t.Fatal("secret in history")
		}
	}
	// An agent needs no Origin, but a browser cannot pass for one.
	agentToken := filepath.Join(t.TempDir(), "agent")
	if err := os.WriteFile(agentToken, []byte("fixture-agent"), 0600); err != nil {
		t.Fatal(err)
	}
	cfg.Agents = []AgentSpec{{ID: "keeper", TokenFile: agentToken, Recheck: true}}
	for from, want := range map[string]int{"": 202, "https://other.example.org": 403} {
		r := httptest.NewRequest("POST", origin+checks, strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer fixture-agent")
		if from != "" {
			r.Header.Set("Origin", from)
		}
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("agent from %q: got %d, want %d", from, w.Code, want)
		}
		s.rechecks.Wait()
	}
	request("/session/logout", "{}", cookie, origin, 200)
	request(overview, "", cookie, "", 401)
	cookie = login()
	now = time.Unix(expiry, 0)
	request(overview, "", cookie, "", 401)
}
