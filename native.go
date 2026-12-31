package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// validateCheckSpec validates what a check probes and expects, returning its timeout and validity.
func validateCheckSpec(c CheckSpec) (time.Duration, time.Duration, error) {
	if isSignal(c.URL) {
		if c.Expect != "" || c.Statuses != nil || c.ExpectJSON != nil || len(c.ResponseFields) > 0 || c.MaxBodyBytes != 0 || c.Timeout != "" || c.Gate != "" {
			return 0, 0, fmt.Errorf("a signal only needs valid_for")
		}
		_, validFor, err := validateCheckCommon(c.Target, "", "1s", c.ValidFor)
		return 0, validFor, err
	}
	if isTCP(c.URL) {
		if _, err := tcpAddress(c.URL); err != nil {
			return 0, 0, err
		}
		if c.Expect != "" || c.Statuses != nil || c.ExpectJSON != nil || len(c.ResponseFields) > 0 || c.MaxBodyBytes != 0 {
			return 0, 0, fmt.Errorf("a tcp check only opens a connection; expect, statuses, expect_json, response_fields and max_body_bytes do not apply")
		}
		return validateCheckCommon(c.Target, "", c.Timeout, c.ValidFor)
	}
	if c.Statuses == nil && c.ExpectJSON == nil {
		return validateCheckFields(c.Target, c.URL, c.Expect, c.Timeout, c.ValidFor)
	}
	if err := validateHTTPURL(c.URL); err != nil {
		return 0, 0, err
	}
	if c.Statuses != nil && len(c.Statuses) == 0 {
		return 0, 0, fmt.Errorf("statuses must not be empty")
	}
	for _, s := range c.Statuses {
		if _, _, err := parseStatusRange(s); err != nil {
			return 0, 0, err
		}
	}
	if c.ExpectJSON != nil {
		if len(c.ExpectJSON) == 0 || len(c.ExpectJSON) > maxResponseFields {
			return 0, 0, fmt.Errorf("expect_json must list between 1 and %d fields", maxResponseFields)
		}
		if c.Expect != "" {
			return 0, 0, fmt.Errorf("use either expect or expect_json")
		}
		for key, want := range c.ExpectJSON {
			if strings.TrimSpace(key) == "" || strings.TrimSpace(want) != want || len(want) > maxFieldValueLength {
				return 0, 0, fmt.Errorf("expect_json needs non-empty names and trimmed values of at most %d bytes", maxFieldValueLength)
			}
		}
	}
	return validateCheckCommon(c.Target, c.Expect, c.Timeout, c.ValidFor)
}

// isSignal tells a job's own report from a probe. The part after the colon
// names the alert rule that receives it.
func isSignal(rawURL string) bool {
	rule, ok := strings.CutPrefix(rawURL, "signal:")
	return ok && rule != ""
}

func isTCP(rawURL string) bool {
	u, err := url.Parse(rawURL)
	return err == nil && u.Scheme == "tcp"
}

func tcpAddress(rawURL string) (string, error) {
	u, err := url.Parse(rawURL)
	if err == nil && u.Scheme == "tcp" && u.Hostname() != "" && u.User == nil && u.Path == "" && u.RawQuery == "" && u.Fragment == "" {
		if port, err := strconv.ParseUint(u.Port(), 10, 16); err == nil && port > 0 {
			return net.JoinHostPort(u.Hostname(), u.Port()), nil
		}
	}
	return "", fmt.Errorf("expected tcp://host:port")
}

// parseStatusRange reads "204" or "200-399".
func parseStatusRange(s string) (low, high int, err error) {
	first, last, isRange := strings.Cut(s, "-")
	if !isRange {
		last = first
	}
	low, lowErr := strconv.Atoi(first)
	high, highErr := strconv.Atoi(last)
	if len(first) != 3 || len(last) != 3 || lowErr != nil || highErr != nil || low < 100 || high > 599 || low > high {
		return 0, 0, fmt.Errorf("invalid statuses entry %q; use a code such as 204 or a range such as 200-399", s)
	}
	return low, high, nil
}

func statusAccepted(statuses []string, code int) bool {
	if len(statuses) == 0 {
		return code == http.StatusOK
	}
	for _, s := range statuses {
		if low, high, err := parseStatusRange(s); err == nil && low <= code && code <= high {
			return true
		}
	}
	return false
}

// observeCheck measures one panel check. Redirects are reported, not followed.
func observeCheck(ctx context.Context, spec CheckSpec, policy ProbePolicy) Observation {
	o := Observation{Target: spec.Target, Source: spec.URL, Started: time.Now().UTC()}
	if isTCP(spec.URL) {
		o.Outcome = probeTCP(ctx, spec.URL, policy)
	} else {
		o.Status, o.Outcome, o.Fields = probeHTTP(ctx, spec, policy)
	}
	o.Received = time.Now().UTC()
	o.ValidUntil = o.Received.Add(spec.validForDur)
	return o
}

func probeTCP(ctx context.Context, rawURL string, policy ProbePolicy) string {
	addr, err := tcpAddress(rawURL)
	if err != nil {
		return "read_error"
	}
	if policy.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, policy.Timeout)
		defer cancel()
	}
	conn, err := newSafeTransport(policy).DialContext(ctx, "tcp", addr)
	if err != nil {
		return failure(err)
	}
	conn.Close()
	return "ok"
}

func probeHTTP(ctx context.Context, spec CheckSpec, policy ProbePolicy) (int, string, map[string]string) {
	client := newProbeClient(policy)
	defer client.CloseIdleConnections()
	return readCheckHTTP(ctx, client, spec, policy)
}

func readCheckHTTP(ctx context.Context, client *http.Client, spec CheckSpec, policy ProbePolicy) (int, string, map[string]string) {
	resp, outcome := getHTTP(ctx, client, spec.URL, policy.bearerFile)
	if resp == nil {
		return 0, outcome, nil
	}
	defer resp.Body.Close()
	if !statusAccepted(spec.Statuses, resp.StatusCode) {
		return resp.StatusCode, "unexpected_status", nil
	}
	statusOnly := len(spec.Statuses) > 0 && spec.Expect == "" && len(spec.ExpectJSON) == 0
	if policy.document == nil && statusOnly && len(policy.ResponseFields) == 0 {
		return resp.StatusCode, "ok", nil
	}
	body, outcome := readBody(resp, policy.MaxBodyBytes)
	if policy.document != nil && outcome == "" {
		if err := json.Unmarshal(body, policy.document); err != nil {
			*policy.document = nil
		}
	}
	if !statusOnly && len(spec.ExpectJSON) == 0 {
		if outcome != "" {
			return resp.StatusCode, outcome, nil
		}
		outcome, fields := matchBody(body, spec.Expect, policy.ResponseFields)
		return resp.StatusCode, outcome, fields
	}

	// Here response fields only describe the result, so a missing or unusable one never fails the check.
	var fields map[string]string
	if len(policy.ResponseFields) > 0 {
		fields, _ = extractAllowedResponseFields(body, policy.ResponseFields)
	}
	if statusOnly {
		return resp.StatusCode, "ok", fields
	}
	if outcome != "" {
		return resp.StatusCode, outcome, nil
	}
	if !matchJSON(body, spec.ExpectJSON) {
		return resp.StatusCode, "unexpected_body", fields
	}
	return resp.StatusCode, "ok", fields
}

func matchJSON(body []byte, want map[string]string) bool {
	keys := make([]string, 0, len(want))
	for key := range want {
		keys = append(keys, key)
	}
	got, ok := extractAllowedResponseFields(body, keys)
	if !ok {
		return false
	}
	for key, value := range want {
		if actual, present := got[key]; !present || actual != value {
			return false
		}
	}
	return true
}
