package main

import (
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"path"
	"strings"
	"time"
)

const (
	filesystemReportPath = "/api/filesystems"
	maxFilesystemReport  = 64 << 10
	// A sender's clock may run this much ahead before its time counts as wrong.
	maxClockSkew = 30 * time.Second
)

// Outcomes of measuring one mount. Only "ok" carries numbers.
const (
	mountOK         = "ok"
	mountNotMounted = "not_mounted" // nothing is mounted there, so any number would describe another filesystem
	mountUnmeasured = "unmeasured"
)

// FilesystemsSpec declares the mounts one machine must report about itself.
type FilesystemsSpec struct {
	Host         string   `json:"host"`
	Installation string   `json:"installation"`
	TokenFile    string   `json:"token_file"`
	ValidFor     string   `json:"valid_for"`
	Mounts       []string `json:"mounts"`

	checks []CheckSpec // one per mount
}

// FilesystemUsage holds what df shows. Free includes the space reserved for
// root and Available does not. A filesystem without a fixed number of inodes
// has zero InodesTotal.
type FilesystemUsage struct {
	SharedSpace    string `json:"shared_space,omitempty"`
	TotalBytes     uint64 `json:"total_bytes"`
	FreeBytes      uint64 `json:"free_bytes"`
	AvailableBytes uint64 `json:"available_bytes"`
	InodesTotal    uint64 `json:"inodes_total"`
	InodesFree     uint64 `json:"inodes_free"`
}

func (u *FilesystemUsage) valid() bool {
	return u != nil && len(u.SharedSpace) <= 256 && u.TotalBytes > 0 && u.TotalBytes <= math.MaxInt64 && u.InodesTotal <= math.MaxInt64 &&
		u.FreeBytes <= u.TotalBytes && u.AvailableBytes <= u.TotalBytes && u.InodesFree <= u.InodesTotal
}

type MountReading struct {
	Mount   string           `json:"mount"`
	Outcome string           `json:"outcome"`
	Usage   *FilesystemUsage `json:"usage,omitempty"`
}

// FilesystemReport is what one installation says about its own mounts.
type FilesystemReport struct {
	Resources    *ResourceReading `json:"resources,omitempty"`
	Host         string           `json:"host"`
	Installation string           `json:"installation"`
	MeasuredAt   time.Time        `json:"measured_at"`
	Filesystems  []MountReading   `json:"filesystems"`
}

// FilesystemReceipt says what the panel did with one reading.
type FilesystemReceipt struct {
	Mount        string    `json:"mount"`
	Accepted     bool      `json:"accepted"`
	RejectReason string    `json:"reject_reason,omitempty"`
	ValidUntil   time.Time `json:"valid_until"`
}

func validateMounts(mounts []string) error {
	if len(mounts) == 0 {
		return fmt.Errorf("at least one mount is required")
	}
	seen := make(map[string]bool, len(mounts))
	for _, m := range mounts {
		if !path.IsAbs(m) || path.Clean(m) != m {
			return fmt.Errorf("mount %q must be a clean absolute path", m)
		}
		if seen[m] {
			return fmt.Errorf("mount %q is listed more than once", m)
		}
		seen[m] = true
	}
	return nil
}

// addFilesystems turns every declared mount into a check of its machine, so
// ordering, expiry, scopes and incidents work as for any other check.
func (c *PanelConfig) addFilesystems() error {
	hosts := make(map[string]bool)
	for i := range c.Filesystems {
		f := &c.Filesystems[i]
		if strings.TrimSpace(f.Host) == "" || strings.TrimSpace(f.Installation) == "" || f.TokenFile == "" {
			return fmt.Errorf("filesystems[%d]: host, installation and token_file are required", i)
		}
		if hosts[f.Host] {
			return fmt.Errorf("filesystems[%d]: host %q is listed more than once", i, f.Host)
		}
		hosts[f.Host] = true
		validFor, _ := time.ParseDuration(f.ValidFor)
		if validFor <= 0 {
			return fmt.Errorf("filesystems[%d]: valid_for must be a positive duration", i)
		}
		if err := validateMounts(f.Mounts); err != nil {
			return fmt.Errorf("filesystems[%d]: %w", i, err)
		}
		for _, mount := range f.Mounts {
			spec := CheckSpec{
				ID:          f.Host + "/" + f.Installation + ":" + mount,
				Target:      Target{Host: f.Host, Installation: f.Installation, Check: mount},
				URL:         "filesystem:" + mount,
				ValidFor:    f.ValidFor,
				validForDur: validFor,
				revision:    "filesystem:" + mount,
				external:    true,
				mount:       mount,
			}
			if _, dup := c.checkIndex[spec.ID]; dup {
				return fmt.Errorf("duplicate check id %q", spec.ID)
			}
			f.checks = append(f.checks, spec)
			c.Checks = append(c.Checks, spec)
			c.checkIndex[spec.ID] = spec
		}
	}
	return nil
}

// filesystemSender finds the one machine a report token belongs to. Token files
// are read each time, so replacing or removing one works at once. A token
// shared by two machines identifies neither.
func (c *PanelConfig) filesystemSender(token string) *FilesystemsSpec {
	var sender *FilesystemsSpec
	for i := range c.Filesystems {
		raw, err := os.ReadFile(c.Filesystems[i].TokenFile)
		if err != nil || !tokenEqual(token, strings.TrimSpace(string(raw))) {
			continue
		}
		if sender != nil {
			return nil
		}
		sender = &c.Filesystems[i]
	}
	return sender
}

// samples checks a report against the declaration of its sender. A declared
// mount the report leaves out counts as not measured.
func (f *FilesystemsSpec) samples(report FilesystemReport, received time.Time) ([]Sample, error) {
	if report.MeasuredAt.IsZero() {
		return nil, fmt.Errorf("measured_at is required")
	}
	measuredAt := report.MeasuredAt.UTC()
	if measuredAt.After(received) && measuredAt.Sub(received) <= maxClockSkew {
		measuredAt = received
	}
	if report.Resources != nil && (!report.Resources.valid() || measuredAt.After(received)) {
		return nil, fmt.Errorf("invalid resource reading or future timestamp")
	}
	transition := ""
	if r := report.Resources; r != nil && (r.State == "sleeping" || r.State == "stopped") {
		if len(report.Filesystems) > 0 {
			return nil, fmt.Errorf("a power transition cannot include disk readings")
		}
		transition = r.State
	}
	readings := make(map[string]MountReading, len(report.Filesystems))
	for _, r := range report.Filesystems {
		if _, dup := readings[r.Mount]; dup {
			return nil, fmt.Errorf("mount %q is reported more than once", r.Mount)
		}
		switch r.Outcome {
		case mountOK:
			if !r.Usage.valid() {
				return nil, fmt.Errorf("mount %q has impossible numbers", r.Mount)
			}
		case mountNotMounted, mountUnmeasured:
			if r.Usage != nil {
				return nil, fmt.Errorf("mount %q has numbers without a measurement", r.Mount)
			}
		default:
			return nil, fmt.Errorf("mount %q has an unknown outcome", r.Mount)
		}
		readings[r.Mount] = r
	}
	out := make([]Sample, 0, len(f.checks))
	for _, spec := range f.checks {
		r, found := readings[spec.mount]
		if !found {
			r.Outcome = mountUnmeasured
			if transition != "" {
				r.Outcome = transition
			}
		}
		delete(readings, spec.mount)
		out = append(out, Sample{CheckID: spec.ID, Target: spec.Target, Source: spec.URL, Revision: spec.revision,
			MeasuredAt: measuredAt, ReceivedAt: received, ValidFor: spec.validForDur, Outcome: r.Outcome, Filesystem: r.Usage})
	}
	for mount := range readings {
		return nil, fmt.Errorf("mount %q is not declared in the panel", mount)
	}
	return out, nil
}

// handleFilesystemReport accepts readings and nothing else. The report token
// opens no other address, and no session can report.
func (s *Server) handleFilesystemReport(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	token, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	sender := s.config().filesystemSender(token)
	if sender == nil {
		writeJSONError(w, http.StatusUnauthorized, "report token required")
		return
	}
	// Unknown fields are ignored, so a newer sender can report to an older panel.
	var report FilesystemReport
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxFilesystemReport))
	if dec.Decode(&report) != nil || dec.Decode(new(any)) != io.EOF {
		writeJSONError(w, http.StatusBadRequest, "expected one JSON filesystem report")
		return
	}
	if report.Host != sender.Host || report.Installation != sender.Installation {
		writeJSONError(w, http.StatusForbidden, "the token belongs to another machine or installation")
		return
	}
	samples, err := sender.samples(report, s.now().UTC())
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	tx, err := s.store.db.BeginTx(r.Context(), nil)
	if err != nil {
		writeJSONError(w, 500, "could not start report")
		return
	}
	defer tx.Rollback()
	accepted := true
	receipts := make([]FilesystemReceipt, 0, len(samples))
	for _, sample := range samples {
		result, err := recordSampleTx(r.Context(), tx, sample)
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, "could not record the report")
			return
		}
		accepted = accepted && result.Accepted
		receipts = append(receipts, FilesystemReceipt{Mount: sample.Target.Check, Accepted: result.Accepted,
			RejectReason: result.RejectReason, ValidUntil: sample.MeasuredAt.Add(sample.ValidFor)})
	}
	if accepted {
		// A legacy disk-only report also establishes contact after sleep.
		var reading ResourceReading
		if report.Resources != nil {
			reading = *report.Resources
		}
		err = recordResources(r.Context(), tx, samples, reading)
	}
	if err != nil || tx.Commit() != nil {
		writeJSONError(w, 500, "could not save report")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"filesystems": receipts})
}
