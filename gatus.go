package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"time"
)

// GatusBinding maps an exact endpoint key from one status feed to a local check.
type GatusBinding struct {
	Key      string
	CheckID  string
	Target   Target
	ValidFor time.Duration
}

type GatusReading struct {
	Binding GatusBinding
	Sample  *Sample // nil for a gap, including an endpoint loaded without results
	Gap     string
}

type gatusResult struct {
	Timestamp time.Time `json:"timestamp"`
	Success   *bool     `json:"success"`
	Status    int       `json:"status"`
}

// ReadGatus maps a snapshot of /api/v1/endpoints/statuses in binding order.
// A malformed feed or ambiguous configuration cannot yield any measurements.
func ReadGatus(data []byte, source string, received time.Time, bindings []GatusBinding) ([]GatusReading, error) {
	if strings.TrimSpace(source) == "" || received.IsZero() {
		return nil, fmt.Errorf("Gatus source and receipt time are required")
	}
	var endpoints []struct {
		Key     string          `json:"key"`
		Results json.RawMessage `json:"results"`
	}
	if json.Unmarshal(data, &endpoints) != nil || endpoints == nil {
		return nil, fmt.Errorf("invalid Gatus status list")
	}
	byKey := make(map[string]json.RawMessage)
	for _, ep := range endpoints {
		if _, dup := byKey[ep.Key]; dup || ep.Key == "" {
			return nil, fmt.Errorf("missing or duplicate Gatus endpoint key")
		}
		byKey[ep.Key] = ep.Results
	}
	keys, ids := map[string]bool{}, map[string]bool{}
	targets := map[Target]bool{}
	readings := make([]GatusReading, 0, len(bindings))
	for _, b := range bindings {
		t := b.Target
		for _, field := range []string{b.Key, b.CheckID, t.Host, t.Installation, t.Service, t.Check} {
			if strings.TrimSpace(field) == "" {
				return nil, fmt.Errorf("incomplete Gatus binding")
			}
		}
		if b.ValidFor <= 0 || keys[b.Key] || ids[b.CheckID] || targets[t] {
			return nil, fmt.Errorf("invalid or ambiguous Gatus binding for %q", b.CheckID)
		}
		keys[b.Key], ids[b.CheckID], targets[t] = true, true, true
		reading := GatusReading{Binding: b}
		if raw, ok := byKey[b.Key]; !ok {
			reading.Gap = "missing_endpoint"
		} else {
			reading.Sample, reading.Gap = latestGatus(raw, b, source, received)
		}
		readings = append(readings, reading)
	}
	return readings, nil
}

func latestGatus(raw json.RawMessage, b GatusBinding, source string, received time.Time) (*Sample, string) {
	var results []gatusResult
	if len(raw) > 0 && json.Unmarshal(raw, &results) != nil {
		return nil, "invalid_result"
	}
	if len(results) == 0 {
		return nil, "no_results"
	}
	latest := results[0]
	for _, r := range results {
		if r.Timestamp.IsZero() {
			return nil, "invalid_result"
		}
		if r.Timestamp.After(latest.Timestamp) {
			latest = r
		}
	}
	if latest.Success == nil {
		return nil, "invalid_result"
	}
	for _, r := range results {
		if r.Timestamp.Equal(latest.Timestamp) && (r.Success == nil || *r.Success != *latest.Success || r.Status != latest.Status) {
			return nil, "ambiguous_result"
		}
	}
	outcome := "gatus_failed"
	if *latest.Success {
		outcome = "ok"
	}
	return &Sample{
		CheckID: b.CheckID, Target: b.Target, Source: source, Revision: "gatus:" + b.Key,
		MeasuredAt: latest.Timestamp.UTC(), ReceivedAt: received.UTC(), ValidFor: b.ValidFor,
		Status: latest.Status, Outcome: outcome,
	}, ""
}

func fetchGatusFeed(ctx context.Context, feed GatusFeedSpec) ([]byte, string) {
	maxBytes := feed.maxBodyBytes
	if maxBytes <= 0 || maxBytes > maxGatusBody {
		maxBytes = defaultGatusMaxBody
	}
	return fetchFeed(ctx, feed.URL, "", feed.timeoutDur, feed.allowedNets, maxBytes)
}

// feedClient reaches one trusted source and follows no redirects.
func feedClient(timeout time.Duration, allowed []netip.Prefix) *http.Client {
	return &http.Client{
		Timeout:       timeout,
		Transport:     newSafeTransport(ProbePolicy{Timeout: timeout, AllowedCIDRs: allowed}),
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// feedFailure names why a source gave no answer, without its address.
func feedFailure(err error) string {
	var netErr net.Error
	switch {
	case errors.Is(err, errDisallowedAddress):
		return "disallowed_address"
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &netErr) && netErr.Timeout():
		return "timeout"
	}
	return "read_error"
}

// fetchFeed reads one trusted JSON source without following redirects.
func fetchFeed(ctx context.Context, source, bearer string, timeout time.Duration, allowed []netip.Prefix, maxBytes int) ([]byte, string) {
	client := feedClient(timeout, allowed)
	defer client.CloseIdleConnections()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, source, nil)
	if err != nil {
		return nil, "read_error"
	}
	req.Header.Set("Accept", "application/json")
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, feedFailure(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, "read_error"
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, int64(maxBytes)+1))
	if err != nil {
		return nil, feedFailure(err)
	}
	if len(body) > maxBytes {
		return nil, "read_error"
	}
	return body, ""
}
