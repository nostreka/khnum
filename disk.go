package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

const (
	mountTimeout    = 5 * time.Second
	resourceTimeout = 5 * time.Second
	sendTimeout     = 15 * time.Second
)

// DiskConfig is the file of `khnum disk` on the measured machine.
type DiskConfig struct {
	Host         string   `json:"host"`
	Installation string   `json:"installation"`
	Mounts       []string `json:"mounts"`
	Server       string   `json:"server,omitempty"`     // origin of the panel, for -send
	TokenFile    string   `json:"token_file,omitempty"` // report token of this machine, for -send
}

func parseDiskConfig(data []byte) (DiskConfig, error) {
	var c DiskConfig
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if d.Decode(&c) != nil || d.Decode(new(any)) != io.EOF {
		return c, fmt.Errorf("expected one JSON disk config with known fields")
	}
	if strings.TrimSpace(c.Host) == "" || strings.TrimSpace(c.Installation) == "" {
		return c, fmt.Errorf("host and installation are required")
	}
	if c.Server != "" {
		u, err := url.Parse(c.Server)
		local := err == nil && u.Scheme == "http" && isLoopbackHost(u.Hostname()) && c.Server == "http://"+u.Host
		if !local && !httpsOrigin(c.Server) {
			return c, fmt.Errorf("server must be an HTTPS or loopback HTTP origin without a path")
		}
	}
	return c, validateMounts(c.Mounts)
}

// measureMounts reads every mount at once. One that hangs, such as a lost
// network disk, counts as not measured and does not hold up the others.
func measureMounts(mounts []string, measure func(string) MountReading, timeout time.Duration) []MountReading {
	type result struct {
		index   int
		reading MountReading
	}
	results := make(chan result, len(mounts))
	out := make([]MountReading, len(mounts))
	for i, mount := range mounts {
		out[i] = MountReading{Mount: mount, Outcome: mountUnmeasured}
		go func() { results <- result{i, measure(mount)} }()
	}
	deadline := time.After(timeout)
	for range mounts {
		select {
		case r := <-results:
			out[r.index] = r.reading
		case <-deadline:
			return out
		}
	}
	return out
}

func runDisk(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("disk", flag.ContinueOnError)
	fs.SetOutput(stderr)
	asJSON := fs.Bool("json", false, "print the report as JSON")
	send := fs.Bool("send", false, "send the report to the panel named in the file")
	state := fs.String("state", "", "report a transition: sleeping or stopped")
	resources := fs.Bool("resources", false, "also measure CPU, memory, network and uptime")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	fail := func(err error) int {
		fmt.Fprintln(stderr, err)
		return 2
	}
	if fs.NArg() != 1 || *state != "" && (*resources || *state != "sleeping" && *state != "stopped") {
		return fail(fmt.Errorf("Usage: khnum disk [-json] [-send] [-resources | -state sleeping|stopped] FILE"))
	}
	if !canMeasureMounts {
		return fail(fmt.Errorf("khnum disk works on Linux and macOS only"))
	}
	data, err := os.ReadFile(fs.Arg(0))
	if err != nil {
		return fail(err)
	}
	cfg, err := parseDiskConfig(data)
	if err != nil {
		return fail(err)
	}
	if *send && (cfg.Server == "" || cfg.TokenFile == "") {
		return fail(fmt.Errorf("-send needs server and token_file in the file"))
	}

	report := FilesystemReport{Host: cfg.Host, Installation: cfg.Installation, MeasuredAt: time.Now().UTC()}
	if *state != "" {
		report.Resources = &ResourceReading{State: *state}
	} else {
		report.Filesystems = measureMounts(cfg.Mounts, measureMount, mountTimeout)
		if *resources {
			report.Resources = measureResources(resourceTimeout)
		}
	}
	if *asJSON {
		err = json.NewEncoder(stdout).Encode(report)
	} else {
		err = printFilesystems(stdout, report)
	}
	if err != nil {
		return fail(err)
	}
	if *send {
		if err := sendFilesystems(cfg, report); err != nil {
			return fail(err)
		}
	}
	for _, r := range report.Filesystems {
		if r.Outcome != mountOK {
			return 1
		}
	}
	return 0
}

func printFilesystems(w io.Writer, report FilesystemReport) error {
	for _, r := range report.Filesystems {
		line := fmt.Sprintf("%s host=%q installation=%q mount=%q", r.Outcome, report.Host, report.Installation, r.Mount)
		if u := r.Usage; u != nil {
			line += fmt.Sprintf(" available_bytes=%d free_bytes=%d total_bytes=%d inodes_free=%d inodes_total=%d",
				u.AvailableBytes, u.FreeBytes, u.TotalBytes, u.InodesFree, u.InodesTotal)
			if u.SharedSpace != "" {
				line += fmt.Sprintf(" shared_space=%q", u.SharedSpace)
			}
		}
		if _, err := fmt.Fprintf(w, "%s measured_at=%s\n", line, report.MeasuredAt.Format(time.RFC3339Nano)); err != nil {
			return err
		}
	}
	if r := report.Resources; r != nil {
		line := fmt.Sprintf("resources host=%q installation=%q", report.Host, report.Installation)
		if r.State != "" {
			line += " state=" + r.State
		}
		if r.CPU != nil {
			line += fmt.Sprintf(" cpu=%.2f", *r.CPU)
		}
		if r.RAMUsed != nil {
			line += fmt.Sprintf(" ram_used=%d", *r.RAMUsed)
		}
		if r.RAMTotal != nil {
			line += fmt.Sprintf(" ram_total=%d", *r.RAMTotal)
		}
		if r.Received != nil {
			line += fmt.Sprintf(" received=%d", *r.Received)
		}
		if r.Sent != nil {
			line += fmt.Sprintf(" sent=%d", *r.Sent)
		}
		if r.Uptime != nil {
			line += fmt.Sprintf(" uptime=%d", *r.Uptime)
		}
		if r.Boot != "" {
			line += fmt.Sprintf(" boot=%q", r.Boot)
		}
		if _, err := fmt.Fprintf(w, "%s measured_at=%s\n", line, report.MeasuredAt.Format(time.RFC3339Nano)); err != nil {
			return err
		}
	}
	return nil
}

// zfsSharedSpace returns the ZFS pool label (e.g. "ZFS tank") for a Linux ZFS
// mount source, or "" for other filesystems.
func zfsSharedSpace(fsType, source string) string {
	if fsType != "zfs" {
		return ""
	}
	pool, _, _ := strings.Cut(source, "/")
	pool = strings.TrimSpace(pool)
	if pool == "" || len("ZFS "+pool) > 256 {
		return ""
	}
	return "ZFS " + pool
}

// apfsSharedSpace returns the APFS container label (e.g. "APFS disk3") for a
// macOS APFS mount source such as "/dev/disk3s5" or "snapshot@/dev/disk3s1s1".
func apfsSharedSpace(fsType, mntFrom string) string {
	if fsType != "apfs" {
		return ""
	}
	dev := mntFrom
	if _, after, ok := strings.Cut(dev, "@"); ok {
		dev = after
	}
	dev, ok := strings.CutPrefix(dev, "/dev/")
	if !ok || !strings.HasPrefix(dev, "disk") {
		return ""
	}
	rest := dev[len("disk"):]
	digits := 0
	for digits < len(rest) && rest[digits] >= '0' && rest[digits] <= '9' {
		digits++
	}
	if digits == 0 || (digits < len(rest) && rest[digits] != 's') {
		return ""
	}
	label := "APFS " + dev[:len("disk")+digits]
	if len(label) > 256 {
		return ""
	}
	return label
}

func sendFilesystems(cfg DiskConfig, report FilesystemReport) error {
	token, err := loadCLIToken(cfg.TokenFile)
	if err != nil {
		return err
	}
	body, err := json.Marshal(report)
	if err != nil {
		return err
	}
	req, err := http.NewRequest(http.MethodPost, cfg.Server+filesystemReportPath, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	client := &http.Client{Timeout: sendTimeout, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return decodeAPIError(resp)
	}
	var answer struct {
		Filesystems []FilesystemReceipt `json:"filesystems"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxFilesystemReport)).Decode(&answer); err != nil {
		return fmt.Errorf("decode response: %w", err)
	}
	for _, r := range answer.Filesystems {
		if !r.Accepted {
			return fmt.Errorf("the panel kept a newer reading of %q: %s", r.Mount, r.RejectReason)
		}
	}
	return nil
}
