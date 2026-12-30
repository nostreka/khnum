package main

import (
	"context"
	"crypto/sha256"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"reflect"
	"strings"
	"testing"
	"time"
)

// parseNativeCheck loads one check through the real config parser.
func parseNativeCheck(t *testing.T, fields map[string]any) (CheckSpec, ProbePolicy, error) {
	t.Helper()
	check := map[string]any{
		"id": "app", "host": "app-01", "installation": "main", "service": "api", "check": "ready",
		"timeout": "2s", "interval": "10s", "valid_for": "30s",
	}
	for k, v := range fields {
		check[k] = v
	}
	data, err := json.Marshal(map[string]any{
		"scopes": []any{map[string]any{"id": "main", "name": "Main", "checks": []string{"app"}}},
		"checks": []any{check},
	})
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := ParsePanelConfig(data)
	if err != nil {
		return CheckSpec{}, ProbePolicy{}, err
	}
	spec, _ := cfg.Check("app")
	return spec, cfg.ProbePolicyFor(spec), nil
}

func observeNative(t *testing.T, fields map[string]any) Observation {
	t.Helper()
	spec, policy, err := parseNativeCheck(t, fields)
	if err != nil {
		t.Fatal(err)
	}
	return observeCheck(context.Background(), spec, policy)
}

func TestNativeHTTPChecks(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/204":
			w.WriteHeader(204)
		case "/302":
			http.Redirect(w, r, "/502", http.StatusFound)
		case "/401":
			w.WriteHeader(401)
		case "/502":
			w.WriteHeader(502)
		case "/json":
			fmt.Fprint(w, `{"status":"ready","ok":true,"count":3,"empty":null,"parts":{"db":"ready"},"version":"1.2.3"}`)
		case "/large":
			fmt.Fprint(w, strings.Repeat("x", maxBody+1))
		default:
			fmt.Fprint(w, "ready\n")
		}
	}))
	defer srv.Close()

	for _, tc := range []struct {
		name    string
		path    string
		fields  map[string]any
		status  int
		outcome string
		want    map[string]string
	}{
		{"legacy", "/", map[string]any{"expect": "ready"}, 200, "ok", nil},
		{"legacy rejects 204", "/204", map[string]any{"expect": "ready"}, 204, "unexpected_status", nil},
		{"204", "/204", map[string]any{"statuses": []string{"204"}}, 204, "ok", nil},
		{"401", "/401", map[string]any{"statuses": []string{"200", "401"}}, 401, "ok", nil},
		{"range includes redirect", "/302", map[string]any{"statuses": []string{"200-399"}}, 302, "ok", nil},
		{"range excludes 401", "/401", map[string]any{"statuses": []string{"200-399"}}, 401, "unexpected_status", nil},
		{"502", "/502", map[string]any{"statuses": []string{"200-399"}}, 502, "unexpected_status", nil},
		{"status only ignores body", "/large", map[string]any{"statuses": []string{"200"}}, 200, "ok", nil},
		{"status and body", "/", map[string]any{"statuses": []string{"200-299"}, "expect": "other"}, 200, "unexpected_body", nil},
		{"status with fields", "/json", map[string]any{"statuses": []string{"200"}, "response_fields": []string{"version"}}, 200, "ok", map[string]string{"version": "1.2.3"}},
		{"204 with fields", "/204", map[string]any{"statuses": []string{"204"}, "response_fields": []string{"version"}}, 204, "ok", nil},
		{"json", "/json", map[string]any{"expect_json": map[string]string{"status": "ready", "ok": "true", "count": "3"}, "response_fields": []string{"version"}}, 200, "ok", map[string]string{"version": "1.2.3"}},
		{"json one mismatch", "/json", map[string]any{"expect_json": map[string]string{"status": "ready", "ok": "false"}, "response_fields": []string{"version"}}, 200, "unexpected_body", map[string]string{"version": "1.2.3"}},
		{"json missing", "/json", map[string]any{"expect_json": map[string]string{"absent": ""}}, 200, "unexpected_body", nil},
		{"json null", "/json", map[string]any{"expect_json": map[string]string{"empty": ""}}, 200, "unexpected_body", nil},
		{"json object", "/json", map[string]any{"expect_json": map[string]string{"parts": "ready"}}, 200, "unexpected_body", nil},
		{"json invalid", "/", map[string]any{"expect_json": map[string]string{"status": "ready"}}, 200, "unexpected_body", nil},
		{"json too large", "/large", map[string]any{"expect_json": map[string]string{"status": "ready"}}, 200, "body_too_large", nil},
		{"json default status", "/502", map[string]any{"expect_json": map[string]string{"status": "ready"}}, 502, "unexpected_status", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.fields["url"] = srv.URL + tc.path
			o := observeNative(t, tc.fields)
			if o.Status != tc.status || o.Outcome != tc.outcome || !reflect.DeepEqual(o.Fields, tc.want) {
				t.Fatalf("got %d %s %v", o.Status, o.Outcome, o.Fields)
			}
			if o.Source != srv.URL+tc.path || o.Target.Host != "app-01" || !o.ValidUntil.Equal(o.Received.Add(30*time.Second)) {
				t.Fatalf("metadata: %+v", o)
			}
		})
	}
}

func TestNativeTimeout(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() }))
	defer srv.Close()
	o := observeNative(t, map[string]any{"url": srv.URL, "statuses": []string{"200"}, "timeout": "50ms"})
	if o.Outcome != "timeout" || o.Status != 0 {
		t.Fatalf("http: %+v", o)
	}

	// The timeout also bounds name resolution of a TCP check.
	spec, policy, err := parseNativeCheck(t, map[string]any{"url": "tcp://app.example:9000", "timeout": "50ms"})
	if err != nil {
		t.Fatal(err)
	}
	policy.LookupIPAddr = func(ctx context.Context, _ string) ([]net.IPAddr, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	if o := observeCheck(context.Background(), spec, policy); o.Outcome != "timeout" {
		t.Fatalf("tcp: %+v", o)
	}
}

func TestNativeTCP(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	source := "tcp://" + ln.Addr().String()
	if o := observeNative(t, map[string]any{"url": source}); o.Outcome != "ok" || o.Status != 0 || o.Source != source {
		t.Fatalf("open: %+v", o)
	}
	if o := observeNative(t, map[string]any{"url": source, "allowed_cidrs": []string{"192.0.2.0/24"}}); o.Outcome != "disallowed_address" {
		t.Fatalf("disallowed: %+v", o)
	}

	spec, policy, err := parseNativeCheck(t, map[string]any{"url": "tcp://app.example:9000"})
	if err != nil {
		t.Fatal(err)
	}
	policy.AllowedCIDRs = []netip.Prefix{netip.MustParsePrefix("127.0.0.0/8")}
	policy.LookupIPAddr = func(context.Context, string) ([]net.IPAddr, error) {
		return []net.IPAddr{{IP: net.ParseIP("127.0.0.1")}, {IP: net.ParseIP("192.0.2.1")}}, nil
	}
	if o := observeCheck(context.Background(), spec, policy); o.Outcome != "disallowed_address" {
		t.Fatalf("mixed resolution: %+v", o)
	}

	ln.Close()
	if o := observeNative(t, map[string]any{"url": source}); o.Outcome != "read_error" {
		t.Fatalf("refused: %+v", o)
	}
}

func TestNativeTLSRoots(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(204) }))
	defer srv.Close()
	spec, policy, err := parseNativeCheck(t, map[string]any{"url": srv.URL, "statuses": []string{"204"}})
	if err != nil {
		t.Fatal(err)
	}
	if o := observeCheck(context.Background(), spec, policy); o.Outcome != "certificate_error" || o.Status != 0 {
		t.Fatalf("untrusted certificate: %+v", o)
	}
	policy.RootCAs = x509.NewCertPool()
	policy.RootCAs.AddCert(srv.Certificate())
	if o := observeCheck(context.Background(), spec, policy); o.Outcome != "ok" || o.Status != 204 {
		t.Fatalf("trusted certificate: %+v", o)
	}
}

func TestNativeCheckValidation(t *testing.T) {
	const web = "http://app.example/health"
	for name, fields := range map[string]map[string]any{
		"no expectation":     {"url": web},
		"empty statuses":     {"url": web, "statuses": []string{}},
		"bad status":         {"url": web, "statuses": []string{"2xx"}},
		"reversed range":     {"url": web, "statuses": []string{"399-200"}},
		"status too high":    {"url": web, "statuses": []string{"200-600"}},
		"empty expect_json":  {"url": web, "expect_json": map[string]string{}},
		"both expectations":  {"url": web, "expect": "ok", "expect_json": map[string]string{"status": "ok"}},
		"tcp without port":   {"url": "tcp://app.example"},
		"tcp port zero":      {"url": "tcp://app.example:0"},
		"tcp with path":      {"url": "tcp://app.example:9000/health"},
		"tcp with user":      {"url": "tcp://user@app.example:9000"},
		"tcp with expect":    {"url": "tcp://app.example:9000", "expect": "ok"},
		"tcp with statuses":  {"url": "tcp://app.example:9000", "statuses": []string{"200"}},
		"unsupported scheme": {"url": "udp://app.example:9000", "statuses": []string{"200"}},
		"missing host":       {"url": web, "statuses": []string{"200"}, "host": ""},
	} {
		if _, _, err := parseNativeCheck(t, fields); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestNativeRevision(t *testing.T) {
	const web = "http://app.example/health"
	revision := func(fields map[string]any) string {
		t.Helper()
		spec, _, err := parseNativeCheck(t, fields)
		if err != nil {
			t.Fatal(err)
		}
		return spec.revision
	}
	// Stored samples are matched by revision, so an existing check must keep these exact bytes.
	legacy := `{"target":{"host":"app-01","installation":"main","service":"api","check":"ready"},"url":"http://app.example/health","expect":"ok"}`
	if got := revision(map[string]any{"url": web, "expect": "ok"}); got != fmt.Sprintf("%x", sha256.Sum256([]byte(legacy))) {
		t.Fatalf("legacy revision changed: %s", got)
	}
	seen := map[string]bool{}
	for _, fields := range []map[string]any{
		{"url": web, "expect": "ok"},
		{"url": web, "expect": "ok", "statuses": []string{"200"}},
		{"url": web, "statuses": []string{"200"}},
		{"url": web, "statuses": []string{"204"}},
		{"url": web, "expect_json": map[string]string{"status": "ok"}},
		{"url": web, "expect_json": map[string]string{"status": "ready"}},
	} {
		seen[revision(fields)] = true
	}
	if len(seen) != 6 {
		t.Fatalf("expectations share a revision: %d unique", len(seen))
	}
}
