package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"
)

const (
	loginCookie  = "__Host-khnum_login"
	remoteCookie = "__Host-khnum_session"
)

type remoteAuth struct {
	origin, issuer, subject, org, introspect string
	client                                   *http.Client
	oauth                                    oauth2.Config
	verifier                                 *oidc.IDTokenVerifier
}

func httpsOrigin(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && u.Scheme == "https" && u.Hostname() != "" && raw == "https://"+u.Host
}

func configureRemote(ctx context.Context, origin string, client *http.Client, editing bool) (*remoteAuth, error) {
	a := &remoteAuth{
		origin: origin, client: client,
		issuer:  os.Getenv("KHNUM_ISSUER"),
		subject: os.Getenv("KHNUM_SUBJECT"),
		org:     os.Getenv("KHNUM_ORG_ID"),
	}
	id := os.Getenv("KHNUM_CLIENT_ID")
	secret, err := os.ReadFile(os.Getenv("KHNUM_CLIENT_SECRET_FILE"))
	if !httpsOrigin(origin) || !httpsOrigin(a.issuer) || id == "" || a.subject == "" || a.org == "" || err != nil || len(strings.TrimSpace(string(secret))) == 0 {
		return nil, errors.New("invalid remote origin or missing OIDC configuration")
	}
	provider, err := oidc.NewProvider(oidc.ClientContext(ctx, client), a.issuer)
	if err != nil {
		return nil, errors.New("OIDC discovery failed")
	}
	var metadata struct {
		Introspection string `json:"introspection_endpoint"`
		Keys          string `json:"jwks_uri"`
	}
	if provider.Claims(&metadata) != nil {
		return nil, errors.New("invalid OIDC metadata")
	}
	endpoint := provider.Endpoint()
	for _, raw := range []string{endpoint.AuthURL, endpoint.TokenURL, metadata.Introspection, metadata.Keys} {
		if !strings.HasPrefix(raw, a.issuer+"/") {
			return nil, errors.New("expected OIDC endpoints on the issuer origin")
		}
	}
	a.introspect = metadata.Introspection
	endpoint.AuthStyle = oauth2.AuthStyleInHeader
	a.oauth = oauth2.Config{
		ClientID: id, ClientSecret: strings.TrimSpace(string(secret)),
		Endpoint: endpoint, RedirectURL: origin + "/oidc/callback",
		Scopes: []string{
			oidc.ScopeOpenID,
			"urn:zitadel:iam:org:project:role:read",
			"urn:zitadel:iam:org:project:role:recheck",
		},
	}
	if editing {
		a.oauth.Scopes = append(a.oauth.Scopes, "urn:zitadel:iam:org:project:role:edit")
	}
	a.verifier = provider.Verifier(&oidc.Config{ClientID: id})
	return a, nil
}

// Browsers name the origin of every POST. A program with an agent token has none.
func (a *remoteAuth) allowed(r *http.Request, agent bool) bool {
	if "https://"+r.Host != a.origin {
		return false
	}
	if r.Method == http.MethodGet && r.URL.Path == "/oidc/callback" {
		return true
	}
	origin := r.Header.Get("Origin")
	site := r.Header.Get("Sec-Fetch-Site")
	if r.Method == http.MethodPost && origin != a.origin && !(agent && origin == "") {
		return false
	}
	return (origin == "" || origin == a.origin) && (site == "" || site == "none" || site == "same-origin" || r.Method == http.MethodGet && r.URL.Path == "/")
}

func setRemoteCookie(w http.ResponseWriter, name, value string, seconds int) {
	http.SetCookie(w, &http.Cookie{Name: name, Value: value, Path: "/", MaxAge: seconds, HttpOnly: true, Secure: true, SameSite: http.SameSiteLaxMode})
}

func (a *remoteAuth) login(w http.ResponseWriter, r *http.Request) {
	state := oauth2.GenerateVerifier()
	verifier := oauth2.GenerateVerifier()
	setRemoteCookie(w, loginCookie, state+"."+verifier, 300)
	http.Redirect(w, r, a.oauth.AuthCodeURL(state, oauth2.S256ChallengeOption(verifier), oidc.Nonce(state)), http.StatusSeeOther)
}

func (s *Server) callback(w http.ResponseWriter, r *http.Request) {
	a := s.remote
	c, err := r.Cookie(loginCookie)
	setRemoteCookie(w, loginCookie, "", -1)
	deny := func() { http.Error(w, "Sign-in failed. Return to the panel to try again.", http.StatusForbidden) }
	if err != nil {
		deny()
		return
	}
	state, verifier, ok := strings.Cut(c.Value, ".")
	q := r.URL.Query()
	if !ok || !tokenEqual(q.Get("state"), state) || q.Get("code") == "" || q.Get("error") != "" {
		deny()
		return
	}
	ctx := oidc.ClientContext(r.Context(), a.client)
	tok, err := a.oauth.Exchange(ctx, q.Get("code"), oauth2.VerifierOption(verifier))
	if err != nil {
		deny()
		return
	}
	raw, _ := tok.Extra("id_token").(string)
	id, err := a.verifier.Verify(ctx, raw)
	if err != nil || id.Subject != a.subject || !tokenEqual(id.Nonce, state) {
		deny()
		return
	}
	if id.AccessTokenHash != "" && id.VerifyAccessToken(tok.AccessToken) != nil {
		deny()
		return
	}
	rec := sessionRecord{access: tok.AccessToken, expires: id.Expiry}
	if !tok.Expiry.IsZero() && tok.Expiry.Before(rec.expires) {
		rec.expires = tok.Expiry
	}
	if _, ok := a.authorize(ctx, rec, s.now); !ok {
		deny()
		return
	}
	sid := oauth2.GenerateVerifier()
	s.mu.Lock()
	for key, old := range s.sessions {
		if !s.now().Before(old.expires) {
			delete(s.sessions, key)
		}
	}
	s.sessions[sid] = rec
	s.mu.Unlock()
	setRemoteCookie(w, remoteCookie, sid, 0)
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

// Ask the issuer for current grants, never reuse the roles from sign-in.
func (a *remoteAuth) authorize(ctx context.Context, rec sessionRecord, now func() time.Time) (Principal, bool) {
	if !now().Before(rec.expires) {
		return Principal{}, false
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.introspect, strings.NewReader(url.Values{"token": {rec.access}}.Encode()))
	if err != nil {
		return Principal{}, false
	}
	req.SetBasicAuth(url.QueryEscape(a.oauth.ClientID), url.QueryEscape(a.oauth.ClientSecret))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := a.client.Do(req)
	if err != nil {
		return Principal{}, false
	}
	defer resp.Body.Close()
	var grant struct {
		Active   bool
		Iss, Sub string
		ClientID string `json:"client_id"`
		Exp      int64
		Roles    map[string]map[string]string `json:"urn:zitadel:iam:org:project:roles"`
	}
	if resp.StatusCode != http.StatusOK || json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&grant) != nil {
		return Principal{}, false
	}
	if !grant.Active || grant.Iss != a.issuer || grant.Sub != a.subject || grant.ClientID != a.oauth.ClientID {
		return Principal{}, false
	}
	at := now()
	if grant.Exp <= at.Unix() || !at.Before(rec.expires) || grant.Roles["read"][a.org] == "" {
		return Principal{}, false
	}
	return Principal{
		Actor:      "oidc:" + grant.Sub,
		CanApply:   grant.Roles["apply"][a.org] != "",
		CanRecheck: grant.Roles["recheck"][a.org] != "",
		CanEdit:    grant.Roles["edit"][a.org] != "",
		CanCommit:  grant.Roles["commit"][a.org] != "",
	}, true
}

func (s *Server) remotePrincipal(ctx context.Context, sid string) (Principal, bool) {
	s.mu.RLock()
	rec, ok := s.sessions[sid]
	s.mu.RUnlock()
	if !ok {
		return Principal{}, false
	}
	p, valid := s.remote.authorize(ctx, rec, s.now)
	s.mu.RLock()
	_, present := s.sessions[sid]
	s.mu.RUnlock()
	return p, valid && present
}
