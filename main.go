package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"strings"
	"time"
)

type Target struct {
	Host         string `json:"host"`
	Installation string `json:"installation"`
	Service      string `json:"service"`
	Check        string `json:"check"`
}

type Config struct {
	Target
	URL      string `json:"url"`
	Expect   string `json:"expect"`
	Timeout  string `json:"timeout"`
	ValidFor string `json:"valid_for"`
}

func main() {
	asJSON := flag.Bool("json", false, "print the observation as JSON")
	flag.Usage = func() { fmt.Fprintln(os.Stderr, "Usage: khnum [-json] FILE") }
	flag.Parse()
	if flag.NArg() != 1 {
		flag.Usage()
		os.Exit(2)
	}
	data, err := os.ReadFile(flag.Arg(0))
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	result, err := check(data)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	if *asJSON {
		err = json.NewEncoder(os.Stdout).Encode(result)
	} else {
		_, err = fmt.Fprintln(os.Stdout, result)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	if result.Outcome != "ok" {
		os.Exit(1)
	}
}

func check(data []byte) (Observation, error) {
	var c Config
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if d.Decode(&c) != nil || d.Decode(new(any)) != io.EOF {
		return Observation{}, fmt.Errorf("expected one JSON check with known fields")
	}
	for _, v := range []string{c.Host, c.Installation, c.Service, c.Check, c.Expect} {
		if strings.TrimSpace(v) == "" {
			return Observation{}, fmt.Errorf("host, installation, service, check and expect are required")
		}
	}
	u, err := url.Parse(c.URL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return Observation{}, fmt.Errorf("expected an HTTP(S) URL without credentials, query or fragment")
	}
	timeout, _ := time.ParseDuration(c.Timeout)
	validFor, _ := time.ParseDuration(c.ValidFor)
	if timeout <= 0 || validFor <= 0 {
		return Observation{}, fmt.Errorf("timeout and valid_for must be positive durations")
	}
	if len(c.Expect) > maxBody || strings.TrimSpace(c.Expect) != c.Expect {
		return Observation{}, fmt.Errorf("expect must be trimmed and at most %d bytes", maxBody)
	}
	result := observe(c, timeout, validFor)
	result.Revision = fmt.Sprintf("%x", sha256.Sum256(data))
	return result, nil
}
