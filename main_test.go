package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestCheck(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ok":
			fmt.Fprintln(w, "ok")
		case "/bad":
			fmt.Fprintln(w, "degraded")
		case "/gateway":
			w.WriteHeader(502)
		case "/redirect":
			http.Redirect(w, r, "/ok", 302)
		case "/large":
			fmt.Fprint(w, "ok"+strings.Repeat(" ", maxBody))
		case "/slow":
			<-r.Context().Done()
		case "/stall":
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		}
	}))
	defer server.Close()
	for _, tc := range []struct {
		path    string
		status  int
		outcome string
	}{
		{"/ok", 200, "ok"}, {"/bad", 200, "unexpected_body"}, {"/gateway", 502, "unexpected_status"},
		{"/redirect", 302, "unexpected_status"}, {"/large", 200, "body_too_large"},
		{"/slow", 0, "timeout"}, {"/stall", 200, "timeout"},
	} {
		t.Run(tc.path, func(t *testing.T) {
			c := Config{Target: Target{"demo", "demo-01", "web", "readiness"}, URL: server.URL + tc.path, Expect: "ok", Timeout: "1s", ValidFor: "30s"}
			data, err := json.Marshal(c)
			if err != nil {
				t.Fatal(err)
			}
			o, err := check(data)
			if err != nil {
				t.Fatal(err)
			}
			if o.Target != c.Target || o.Source != c.URL || o.Status != tc.status || o.Outcome != tc.outcome || o.Started.IsZero() || o.Received.Before(o.Started) || o.ValidUntil.Sub(o.Received) != 30*time.Second || len(o.Revision) != 64 {
				t.Fatal(o)
			}
		})
	}
}

func TestInvalidConfig(t *testing.T) {
	c := Config{Target: Target{"demo", "demo-01", "web", "readiness"}, URL: "https://example.org/", Expect: "ok", Timeout: "1s", ValidFor: "30s"}
	for _, change := range []func(*Config){
		func(c *Config) { c.Installation = " " },
		func(c *Config) { c.URL = "https://user@example.org/" },
		func(c *Config) { c.Timeout = "0s" },
		func(c *Config) { c.ValidFor = "-1s" },
		func(c *Config) { c.Expect = "" },
	} {
		invalid := c
		change(&invalid)
		data, _ := json.Marshal(invalid)
		if _, err := check(data); err == nil {
			t.Fatal("accepted invalid configuration")
		}
	}
}
