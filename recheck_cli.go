package main

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"
)

func runRecheck(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("recheck", flag.ContinueOnError)
	fs.SetOutput(stderr)
	serverURL := fs.String("server", "http://127.0.0.1:8090", "loopback http or remote https URL of a running khnum serve instance")
	tokenFile := fs.String("token-file", "", "path to session token file (defaults to KHNUM_TOKEN env var)")
	asJSON := fs.Bool("json", false, "print output as JSON")
	wait := fs.Bool("wait", true, "wait for the triggered recheck operation to complete")
	timeout := fs.Duration("timeout", 30*time.Second, "maximum time to wait for the operation")
	opID := fs.String("id", "", "fetch an existing recheck operation by ID")
	list := fs.Bool("list", false, "list recent recheck operations")
	checkFilter := fs.String("check", "", "optional check ID filter for -list")
	limit := fs.Int("limit", 20, "maximum number of operations to list")
	if err := fs.Parse(args); err != nil {
		return 2
	}

	if *timeout <= 0 {
		fmt.Fprintln(stderr, "timeout must be positive")
		return 2
	}

	baseURL, err := validateServerURL(*serverURL)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 2
	}
	token, err := loadCLIToken(*tokenFile)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 2
	}

	client := &http.Client{
		Timeout:       10 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}

	switch {
	case *list:
		if *opID != "" || fs.NArg() != 0 {
			fmt.Fprintln(stderr, "Usage: khnum recheck [-server URL] [-token-file PATH] [-json] -list [-check CHECK_ID] [-limit 20]")
			return 2
		}
		ops, err := cliListRechecks(context.Background(), client, baseURL, token, *checkFilter, *limit)
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 2
		}
		if *asJSON {
			if err := json.NewEncoder(stdout).Encode(map[string]any{"operations": ops}); err != nil {
				fmt.Fprintln(stderr, err)
				return 2
			}
			return 0
		}
		if len(ops) == 0 {
			fmt.Fprintln(stdout, "no recheck operations")
			return 0
		}
		for _, op := range ops {
			fmt.Fprintln(stdout, formatRecheckOperation(op))
		}
		return 0

	case *opID != "":
		if fs.NArg() != 0 {
			fmt.Fprintln(stderr, "Usage: khnum recheck [-server URL] [-token-file PATH] [-json] -id OPERATION_ID")
			return 2
		}
		op, err := cliGetRecheck(context.Background(), client, baseURL, token, strings.TrimSpace(*opID))
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 2
		}
		return writeSingleRecheckResult(stdout, stderr, op, false, *asJSON)

	default:
		if fs.NArg() != 1 {
			fmt.Fprintln(stderr, "Usage: khnum recheck [-server URL] [-token-file PATH] [-json] [-wait=true] CHECK_ID")
			return 2
		}
		checkID := strings.TrimSpace(fs.Arg(0))
		if checkID == "" {
			fmt.Fprintln(stderr, "check ID is required")
			return 2
		}
		ctx, cancel := context.WithTimeout(context.Background(), *timeout)
		defer cancel()

		op, dedup, err := cliTriggerRecheck(ctx, client, baseURL, token, checkID)
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 2
		}
		if *wait && op.Status == "running" {
			op, err = cliWaitRecheck(ctx, client, baseURL, token, op.ID)
			if err != nil {
				fmt.Fprintln(stderr, err)
				return 2
			}
		}
		return writeSingleRecheckResult(stdout, stderr, op, dedup, *asJSON)
	}
}

func writeSingleRecheckResult(stdout, stderr io.Writer, op RecheckOperation, dedup, asJSON bool) int {
	if asJSON {
		out := struct {
			Operation    RecheckOperation `json:"operation"`
			Deduplicated bool             `json:"deduplicated,omitempty"`
		}{Operation: op, Deduplicated: dedup}
		if err := json.NewEncoder(stdout).Encode(out); err != nil {
			fmt.Fprintln(stderr, err)
			return 2
		}
	} else {
		line := formatRecheckOperation(op)
		if dedup {
			line += " deduplicated=true"
		}
		if _, err := fmt.Fprintln(stdout, line); err != nil {
			fmt.Fprintln(stderr, err)
			return 2
		}
	}
	if op.Status == "running" {
		return 0
	}
	if op.Status == "completed" && op.Outcome == "ok" {
		return 0
	}
	return 1
}

func formatRecheckOperation(op RecheckOperation) string {
	status := "unavailable"
	if op.HTTPStatus != 0 {
		status = strconv.Itoa(op.HTTPStatus)
	}
	outcome := op.Outcome
	if outcome == "" {
		outcome = op.Status
	}
	parts := []string{
		outcome,
		fmt.Sprintf("id=%s", op.ID),
		fmt.Sprintf("status=%s", op.Status),
		fmt.Sprintf("check_id=%q", op.CheckID),
		fmt.Sprintf("host=%q", op.Target.Host),
		fmt.Sprintf("installation=%q", op.Target.Installation),
		fmt.Sprintf("service=%q", op.Target.Service),
		fmt.Sprintf("check=%q", op.Target.Check),
		fmt.Sprintf("source=%q", op.Source),
		fmt.Sprintf("initiator=%q", op.Initiator),
		fmt.Sprintf("http_status=%s", status),
		fmt.Sprintf("requested_at=%s", op.RequestedAt.UTC().Format(time.RFC3339Nano)),
	}
	if op.MeasuredAt != nil {
		parts = append(parts, fmt.Sprintf("measured_at=%s", op.MeasuredAt.UTC().Format(time.RFC3339Nano)))
	}
	if op.ValidUntil != nil {
		parts = append(parts, fmt.Sprintf("valid_until=%s", op.ValidUntil.UTC().Format(time.RFC3339Nano)))
	}
	if len(op.Fields) > 0 {
		keys := make([]string, 0, len(op.Fields))
		for k := range op.Fields {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			parts = append(parts, fmt.Sprintf("field.%s=%q", k, op.Fields[k]))
		}
	}
	return strings.Join(parts, " ")
}

func validateServerURL(raw string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Scheme != "http" && u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return "", fmt.Errorf("server must be an https:// or loopback http:// URL without credentials, query or fragment")
	}
	if u.Scheme == "http" && !isLoopbackHost(u.Hostname()) {
		return "", fmt.Errorf("refusing unencrypted http to non-loopback server %q", raw)
	}
	u.Path = strings.TrimRight(u.Path, "/")
	return u.String(), nil
}

func loadCLIToken(tokenFile string) (string, error) {
	if tokenFile != "" {
		data, err := os.ReadFile(tokenFile)
		if err != nil {
			return "", fmt.Errorf("read token file: %w", err)
		}
		tok := strings.TrimSpace(string(data))
		if tok == "" {
			return "", fmt.Errorf("token file %q is empty", tokenFile)
		}
		return tok, nil
	}
	tok := strings.TrimSpace(os.Getenv("KHNUM_TOKEN"))
	if tok == "" {
		return "", fmt.Errorf("session token required: pass -token-file PATH or set KHNUM_TOKEN")
	}
	return tok, nil
}

func decodeAPIError(resp *http.Response) error {
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	var payload struct {
		Error string `json:"error"`
	}
	if json.Unmarshal(body, &payload) == nil && payload.Error != "" {
		return fmt.Errorf("server returned HTTP %d: %s", resp.StatusCode, payload.Error)
	}
	return fmt.Errorf("server returned HTTP %d", resp.StatusCode)
}

func cliTriggerRecheck(ctx context.Context, client *http.Client, baseURL, token, checkID string) (RecheckOperation, bool, error) {
	reqBody, _ := json.Marshal(map[string]string{"check_id": checkID})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+"/api/rechecks", bytes.NewReader(reqBody))
	if err != nil {
		return RecheckOperation{}, false, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")

	resp, err := client.Do(req)
	if err != nil {
		return RecheckOperation{}, false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusAccepted && resp.StatusCode != http.StatusOK {
		return RecheckOperation{}, false, decodeAPIError(resp)
	}
	var payload struct {
		Operation    RecheckOperation `json:"operation"`
		Deduplicated bool             `json:"deduplicated"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxBody)).Decode(&payload); err != nil {
		return RecheckOperation{}, false, fmt.Errorf("decode response: %w", err)
	}
	return payload.Operation, payload.Deduplicated, nil
}

func cliGetRecheck(ctx context.Context, client *http.Client, baseURL, token, id string) (RecheckOperation, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/api/rechecks/"+url.PathEscape(id), nil)
	if err != nil {
		return RecheckOperation{}, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")

	resp, err := client.Do(req)
	if err != nil {
		return RecheckOperation{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return RecheckOperation{}, decodeAPIError(resp)
	}
	var payload struct {
		Operation RecheckOperation `json:"operation"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxBody)).Decode(&payload); err != nil {
		return RecheckOperation{}, fmt.Errorf("decode response: %w", err)
	}
	return payload.Operation, nil
}

func cliListRechecks(ctx context.Context, client *http.Client, baseURL, token, checkID string, limit int) ([]RecheckOperation, error) {
	q := url.Values{}
	if checkID != "" {
		q.Set("check_id", checkID)
	}
	if limit > 0 {
		q.Set("limit", strconv.Itoa(limit))
	}
	target := baseURL + "/api/rechecks"
	if encoded := q.Encode(); encoded != "" {
		target += "?" + encoded
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")

	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, decodeAPIError(resp)
	}
	var payload struct {
		Operations []RecheckOperation `json:"operations"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxBody)).Decode(&payload); err != nil {
		return nil, fmt.Errorf("decode response: %w", err)
	}
	return payload.Operations, nil
}

func cliWaitRecheck(ctx context.Context, client *http.Client, baseURL, token, id string) (RecheckOperation, error) {
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		op, err := cliGetRecheck(ctx, client, baseURL, token, id)
		if err != nil {
			return RecheckOperation{}, err
		}
		if op.Status != "running" {
			return op, nil
		}
		select {
		case <-ctx.Done():
			return RecheckOperation{}, fmt.Errorf("timed out waiting for recheck %s", id)
		case <-ticker.C:
		}
	}
}
