package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

const maxBody = 64 << 10

type Observation struct {
	Target     Target    `json:"target"`
	Revision   string    `json:"revision"`
	Source     string    `json:"source"`
	Started    time.Time `json:"started_at"`
	Received   time.Time `json:"finished_at"`
	ValidUntil time.Time `json:"valid_until"`
	Status     int       `json:"http_status,omitempty"`
	Outcome    string    `json:"outcome"`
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
	client := http.Client{Timeout: timeout, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	o := Observation{Target: c.Target, Source: c.URL, Started: time.Now().UTC()}
	o.Status, o.Outcome = readHTTPContext(ctx, &client, c.URL, c.Expect)
	o.Received = time.Now().UTC()
	o.ValidUntil = o.Received.Add(validFor)
	return o
}

func readHTTP(client *http.Client, source, expect string) (int, string) {
	return readHTTPContext(context.Background(), client, source, expect)
}

func readHTTPContext(ctx context.Context, client *http.Client, source, expect string) (int, string) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, source, nil)
	if err != nil {
		return 0, "read_error"
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, failure(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return resp.StatusCode, "unexpected_status"
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil {
		return resp.StatusCode, failure(err)
	}
	if len(body) > maxBody {
		return resp.StatusCode, "body_too_large"
	}
	if strings.TrimSpace(string(body)) != expect {
		return resp.StatusCode, "unexpected_body"
	}
	return resp.StatusCode, "ok"
}

func failure(err error) string {
	if errors.Is(err, context.DeadlineExceeded) {
		return "timeout"
	}
	return "read_error"
}
