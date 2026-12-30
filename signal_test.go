package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestSignalHandlerRejectsInvalidRequests(t *testing.T) {
	const path = "/api/signals/v1/alpha"
	const valid = `{"measured_at":"2026-03-01T10:00:00Z","success":false}`
	now := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
	h := signalHandler(map[string]string{"alpha": "first", "beta": "second", "disabled": ""}, func() time.Time { return now }, func(context.Context, string, time.Time, bool) error {
		t.Fatal("unexpected record call")
		return nil
	})

	for _, tc := range []struct {
		name, method, url string
		auth              []string
		want              int
	}{
		{"missing", "POST", path, nil, 401},
		{"raw", "POST", path, []string{"first"}, 401},
		{"wrong source", "POST", path, []string{"Bearer second"}, 401},
		{"unknown", "POST", "/api/signals/v1/unknown", []string{"Bearer first"}, 401},
		{"empty token", "POST", "/api/signals/v1/disabled", []string{"Bearer "}, 401},
		{"multiple", "POST", path, []string{"Bearer first", "Bearer second"}, 401},
		{"method", "GET", path, []string{"Bearer first"}, 405},
		{"extra segment", "POST", path + "/extra", []string{"Bearer first"}, 404},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(tc.method, tc.url, strings.NewReader(valid))
			for _, a := range tc.auth {
				r.Header.Add("Authorization", a)
			}
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			if w.Code != tc.want {
				t.Fatalf("got %d, want %d", w.Code, tc.want)
			}
		})
	}

	for name, body := range map[string]string{
		"empty":           "",
		"array":           "[" + valid + "]",
		"missing time":    `{"success":true}`,
		"missing success": `{"measured_at":"2026-03-01T10:00:00Z"}`,
		"null":            strings.Replace(valid, "false", "null", 1),
		"string":          strings.Replace(valid, "false", `"false"`, 1),
		"invalid time":    strings.Replace(valid, "10:00:00Z", "10:00:00", 1),
		"zero":            strings.Replace(valid, "2026-03-01T10", "0001-01-01T00", 1),
		"future":          strings.Replace(valid, "00Z", "01Z", 1),
		"wrong case":      strings.Replace(valid, "success", "Success", 1),
		"unknown field":   strings.Replace(valid, "{", `{"extra":1,`, 1),
		"duplicate":       strings.Replace(valid, "{", `{"success":true,`, 1),
		"truncated":       strings.TrimSuffix(valid, "}"),
		"trailing":        valid + " null",
		"oversized":       valid + strings.Repeat(" ", 4096),
	} {
		t.Run(name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
			r.Header.Set("Authorization", "Bearer first")
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			if w.Code != http.StatusBadRequest {
				t.Fatalf("got %d, want 400", w.Code)
			}
		})
	}
}

func TestSignalHandlerRecord(t *testing.T) {
	now := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name    string
		success bool
		err     error
		want    int
	}{
		{"failure measurement", false, nil, 204},
		{"success measurement", true, nil, 204},
		{"replay", true, fmt.Errorf("record: %w", errSignalReplay), 409},
		{"storage", true, errors.New("internal detail"), 500},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := fmt.Sprintf(`{"success":%t,"measured_at":"2026-03-01T11:00:00+01:00"}`, tc.success)
			r := httptest.NewRequest(http.MethodPost, "/api/signals/v1/beta", strings.NewReader(body))
			r.Header.Set("Authorization", "Bearer second")
			calls := 0
			h := signalHandler(map[string]string{"alpha": "first", "beta": "second"}, func() time.Time { return now }, func(ctx context.Context, id string, at time.Time, success bool) error {
				calls++
				if ctx != r.Context() || id != "beta" || at != now || success != tc.success {
					t.Errorf("unexpected record arguments for %q at %v with success=%t", id, at, success)
				}
				return tc.err
			})
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			if w.Code != tc.want || calls != 1 || strings.Contains(w.Body.String(), "internal detail") {
				t.Fatalf("got %d with %d calls and body %q", w.Code, calls, w.Body.String())
			}
		})
	}
}
