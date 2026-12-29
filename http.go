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
	"strconv"
	"strings"
	"time"
)

const (
	maxBody             = 64 << 10
	maxFieldValueLength = 256
)

var errDisallowedAddress = errors.New("resolved target address is not allowed")

// ProbePolicy configures DNS/IP verification, size caps and allowed response fields for HTTP checks.
type ProbePolicy struct {
	Timeout        time.Duration
	MaxBodyBytes   int
	ResponseFields []string
	AllowedCIDRs   []netip.Prefix
	LookupIPAddr   func(ctx context.Context, host string) ([]net.IPAddr, error)
}

type Observation struct {
	Target     Target            `json:"target"`
	Revision   string            `json:"revision"`
	Source     string            `json:"source"`
	Started    time.Time         `json:"started_at"`
	Received   time.Time         `json:"finished_at"`
	ValidUntil time.Time         `json:"valid_until"`
	Status     int               `json:"http_status,omitempty"`
	Outcome    string            `json:"outcome"`
	Fields     map[string]string `json:"fields,omitempty"`
}

func (o Observation) String() string {
	t := o.Target
	status := "unavailable"
	if o.Status != 0 {
		status = fmt.Sprint(o.Status)
	}
	return fmt.Sprintf("%s host=%q installation=%q service=%q check=%q source=%q http_status=%s started_at=%s finished_at=%s valid_until=%s revision=%s",
		o.Outcome, t.Host, t.Installation, t.Service, t.Check, o.Source, status, o.Started.Format(time.RFC3339Nano), o.Received.Format(time.RFC3339Nano), o.ValidUntil.Format(time.RFC3339Nano), o.Revision)
}

func observe(c Config, timeout, validFor time.Duration) Observation {
	return observeWithContext(context.Background(), c, timeout, validFor)
}

func observeWithContext(ctx context.Context, c Config, timeout, validFor time.Duration) Observation {
	return observeWithPolicy(ctx, c, validFor, ProbePolicy{
		Timeout:      timeout,
		MaxBodyBytes: maxBody,
	})
}

func observeWithPolicy(ctx context.Context, c Config, validFor time.Duration, policy ProbePolicy) Observation {
	if policy.MaxBodyBytes <= 0 || policy.MaxBodyBytes > maxBody {
		policy.MaxBodyBytes = maxBody
	}
	transport := newSafeTransport(policy)
	defer transport.CloseIdleConnections()

	client := http.Client{
		Timeout:       policy.Timeout,
		Transport:     transport,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	o := Observation{Target: c.Target, Source: c.URL, Started: time.Now().UTC()}
	o.Status, o.Outcome, o.Fields = readHTTPPolicy(ctx, &client, c.URL, c.Expect, policy)
	o.Received = time.Now().UTC()
	o.ValidUntil = o.Received.Add(validFor)
	return o
}

func newSafeTransport(policy ProbePolicy) *http.Transport {
	dialer := &net.Dialer{
		Timeout:   policy.Timeout,
		KeepAlive: -1,
	}
	lookup := policy.LookupIPAddr
	if lookup == nil {
		lookup = net.DefaultResolver.LookupIPAddr
	}
	return &http.Transport{
		DisableKeepAlives: true,
		Proxy:             nil,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, err
			}
			if ip, parseErr := netip.ParseAddr(host); parseErr == nil {
				if err := validateResolvedIP(ip, policy.AllowedCIDRs); err != nil {
					return nil, err
				}
				return dialer.DialContext(ctx, network, net.JoinHostPort(ip.Unmap().String(), port))
			}

			ips, err := lookup(ctx, host)
			if err != nil {
				return nil, err
			}
			if len(ips) == 0 {
				return nil, errDisallowedAddress
			}

			validated := make([]netip.Addr, 0, len(ips))
			for _, ipAddr := range ips {
				parsed, ok := netip.AddrFromSlice(ipAddr.IP)
				if !ok {
					return nil, errDisallowedAddress
				}
				parsed = parsed.Unmap()
				if err := validateResolvedIP(parsed, policy.AllowedCIDRs); err != nil {
					return nil, err
				}
				validated = append(validated, parsed)
			}

			var lastErr error
			for _, ip := range validated {
				conn, dialErr := dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
				if dialErr == nil {
					return conn, nil
				}
				lastErr = dialErr
			}
			if lastErr != nil {
				return nil, lastErr
			}
			return nil, errDisallowedAddress
		},
	}
}

var (
	thisNetworkV4 = netip.MustParsePrefix("0.0.0.0/8")
	broadcastV4   = netip.MustParseAddr("255.255.255.255")
)

func isBlockedIP(addr netip.Addr) bool {
	addr = addr.Unmap()
	if !addr.IsValid() {
		return true
	}
	if addr.IsUnspecified() || addr.IsMulticast() || addr.IsLinkLocalUnicast() || addr.IsLinkLocalMulticast() {
		return true
	}
	if addr.Is4() && (thisNetworkV4.Contains(addr) || addr == broadcastV4) {
		return true
	}
	return false
}

func validateResolvedIP(addr netip.Addr, allowed []netip.Prefix) error {
	addr = addr.Unmap()
	if isBlockedIP(addr) {
		return errDisallowedAddress
	}
	if len(allowed) == 0 {
		return nil
	}
	for _, prefix := range allowed {
		if prefix.Contains(addr) {
			return nil
		}
	}
	return errDisallowedAddress
}

func readHTTP(client *http.Client, source, expect string) (int, string) {
	status, outcome, _ := readHTTPPolicy(context.Background(), client, source, expect, ProbePolicy{MaxBodyBytes: maxBody})
	return status, outcome
}

func readHTTPContext(ctx context.Context, client *http.Client, source, expect string) (int, string) {
	status, outcome, _ := readHTTPPolicy(ctx, client, source, expect, ProbePolicy{MaxBodyBytes: maxBody})
	return status, outcome
}

func readHTTPPolicy(ctx context.Context, client *http.Client, source, expect string, policy ProbePolicy) (int, string, map[string]string) {
	limit := policy.MaxBodyBytes
	if limit <= 0 || limit > maxBody {
		limit = maxBody
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, source, nil)
	if err != nil {
		return 0, "read_error", nil
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, failure(err), nil
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return resp.StatusCode, "unexpected_status", nil
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, int64(limit)+1))
	if err != nil {
		return resp.StatusCode, failure(err), nil
	}
	if len(body) > limit {
		return resp.StatusCode, "body_too_large", nil
	}
	if len(policy.ResponseFields) == 0 {
		if strings.TrimSpace(string(body)) != expect {
			return resp.StatusCode, "unexpected_body", nil
		}
		return resp.StatusCode, "ok", nil
	}

	fields, ok := extractAllowedResponseFields(body, policy.ResponseFields)
	if !ok {
		return resp.StatusCode, "unexpected_body", nil
	}
	expectKey := policy.ResponseFields[0]
	for _, k := range policy.ResponseFields {
		if k == "status" {
			expectKey = "status"
			break
		}
	}
	if val, present := fields[expectKey]; !present || val != expect {
		return resp.StatusCode, "unexpected_body", fields
	}
	return resp.StatusCode, "ok", fields
}

func extractAllowedResponseFields(body []byte, allowed []string) (map[string]string, bool) {
	var raw map[string]any
	dec := json.NewDecoder(strings.NewReader(string(body)))
	dec.UseNumber()
	if err := dec.Decode(&raw); err != nil || raw == nil {
		return nil, false
	}
	if err := dec.Decode(new(any)); err != io.EOF {
		return nil, false
	}
	out := make(map[string]string, len(allowed))
	for _, key := range allowed {
		val, exists := raw[key]
		if !exists {
			continue
		}
		str, ok := scalarFieldString(val)
		if !ok || len(str) > maxFieldValueLength {
			return nil, false
		}
		out[key] = str
	}
	return out, true
}

func scalarFieldString(v any) (string, bool) {
	switch x := v.(type) {
	case string:
		return strings.TrimSpace(x), true
	case json.Number:
		return x.String(), true
	case bool:
		return strconv.FormatBool(x), true
	default:
		return "", false
	}
}

func failure(err error) string {
	if errors.Is(err, errDisallowedAddress) {
		return "disallowed_address"
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "timeout"
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return "timeout"
	}
	return "read_error"
}
