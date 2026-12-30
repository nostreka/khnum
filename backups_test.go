package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

var backupStart = time.Date(2030, 1, 10, 12, 0, 0, 0, time.UTC)

type sentMail struct{ subject, body string }

// backupBench drives the watcher with a fake clock, source and mail server.
type backupBench struct {
	t       *testing.T
	path    string
	store   *Store
	watcher *BackupWatcher
	now     time.Time
	copies  []BackupCopy
	failure string
	mailErr error
	mails   []sentMail
}

func newBackupBench(t *testing.T) *backupBench {
	t.Helper()
	b := &backupBench{t: t, path: filepath.Join(t.TempDir(), "khnum.db"), now: backupStart}
	b.open()
	return b
}

func (b *backupBench) open() {
	b.t.Helper()
	cfg, err := ParsePanelConfig([]byte(`{
		"language": "pl",
		"scopes": [{"id": "main", "name": "Main", "checks": ["web"]}],
		"checks": [{"id": "web", "host": "h", "installation": "i", "service": "web", "check": "http", "url": "http://127.0.0.1:1/", "expect": "ok", "timeout": "1s", "interval": "1m", "valid_for": "3m"}],
		"backups": {"url": "https://backups.example.org/list", "timeout": "5s", "interval": "5m",
			"names": {"mail": "Poczta", "mail/inbox": "Wiadomości", "far": "Drugie miejsce", "near": "Pierwsze miejsce"},
			"email": {"host": "smtp.example.org", "port": 587, "username": "u", "password_file": "/nope", "from": "Khnum <a@example.org>", "to": "b@example.org", "panel_url": "https://panel.example.org"}}
	}`))
	if err != nil {
		b.t.Fatal(err)
	}
	if b.store, err = OpenStore(b.path); err != nil {
		b.t.Fatal(err)
	}
	b.t.Cleanup(func() { b.store.Close() })
	b.watcher = NewBackupWatcher(cfg, b.store, log.New(io.Discard, "", 0))
	b.watcher.now = func() time.Time { return b.now }
	b.watcher.fetch = func(context.Context, BackupsSpec) ([]byte, string) {
		if b.failure != "" {
			return nil, b.failure
		}
		raw, err := json.Marshal(map[string]any{"observed_at": b.now, "backup_coverage": b.copies})
		if err != nil {
			b.t.Fatal(err)
		}
		return raw, ""
	}
	b.watcher.send = func(_ context.Context, _ EmailSpec, subject, body string) error {
		if b.mailErr != nil {
			return b.mailErr
		}
		b.mails = append(b.mails, sentMail{subject, body})
		return nil
	}
}

func (b *backupBench) poll(at time.Duration) {
	b.t.Helper()
	b.now = backupStart.Add(at)
	if err := b.watcher.once(context.Background()); err != nil && b.mailErr == nil {
		b.t.Fatal(err)
	}
}

func (b *backupBench) view() *BackupsView {
	b.t.Helper()
	feed, copies, err := b.store.Backups(context.Background())
	if err != nil {
		b.t.Fatal(err)
	}
	return b.watcher.spec.EvaluateBackups(feed, copies, b.now)
}

func (b *backupBench) wantMails(n int) {
	b.t.Helper()
	if len(b.mails) != n {
		b.t.Fatalf("mails: got %d, want %d: %+v", len(b.mails), n, b.mails)
	}
}

func mailCopy(backup, destination string, lastSuccess time.Time) BackupCopy {
	c := BackupCopy{Target: "app-01", Deployment: "mail", Unit: "main", Backup: backup, Destination: destination,
		LastSuccessAt: lastSuccess, CompletedAt: lastSuccess}
	if !lastSuccess.IsZero() {
		c.Outcome = "succeeded"
	}
	return c
}

// Catches: a late copy that nobody hears about, or that is reported again on
// every poll or after a restart, and a second loss hidden behind the first.
func TestLateCopyIsReportedOnce(t *testing.T) {
	b := newBackupBench(t)
	b.copies = []BackupCopy{mailCopy("inbox", "near", backupStart), mailCopy("inbox", "far", backupStart)}
	b.poll(0)
	fresh := func(at time.Duration) { b.copies[0] = mailCopy("inbox", "near", backupStart.Add(at)) }

	fresh(25 * time.Hour)
	b.poll(25*time.Hour + 45*time.Minute) // a day plus the usual spread of start times
	b.wantMails(0)

	b.mailErr = errors.New("mail server is down")
	b.poll(26*time.Hour + time.Minute)
	b.mailErr = nil
	b.poll(26*time.Hour + 6*time.Minute)
	b.wantMails(1)
	mail := b.mails[0]
	if mail.subject != "Brak świeżej kopii: Poczta" {
		t.Fatalf("subject: %q", mail.subject)
	}
	for _, want := range []string{"Wiadomości → Drugie miejsce", "Ostatnia udana kopia: 2030-01-10 12:00 UTC", "Świeża kopia jest w: Pierwsze miejsce", "https://panel.example.org"} {
		if !strings.Contains(mail.body, want) {
			t.Fatalf("missing %q in:\n%s", want, mail.body)
		}
	}

	b.poll(26*time.Hour + 11*time.Minute)
	b.store.Close()
	b.open()
	fresh(50 * time.Hour)
	b.poll(50 * time.Hour)
	b.wantMails(1)

	b.poll(77 * time.Hour) // the other place is late now as well
	b.poll(78 * time.Hour)
	b.wantMails(2)
	if body := b.mails[1].body; !strings.Contains(body, "Pierwsze miejsce") || strings.Contains(body, "→ Drugie miejsce") || !strings.Contains(body, "Nigdzie indziej też nie ma świeżej kopii") {
		t.Fatalf("second loss:\n%s", body)
	}

	b.copies = []BackupCopy{mailCopy("inbox", "near", backupStart.Add(79*time.Hour)), mailCopy("inbox", "far", backupStart.Add(79*time.Hour))}
	b.poll(79 * time.Hour)
	b.wantMails(2)
	b.poll(106 * time.Hour) // a new loss after a recovery is news again
	b.poll(107 * time.Hour)
	b.wantMails(3)
}

// Catches: a gap that opened while the source was unreachable, hidden by the
// notification about the gap before it.
func TestNewGapAfterAnOutageIsReported(t *testing.T) {
	b := newBackupBench(t)
	b.copies = []BackupCopy{mailCopy("inbox", "far", backupStart)}
	b.poll(27 * time.Hour)
	b.wantMails(1)
	b.failure = "timeout"
	b.poll(28 * time.Hour)
	b.failure = ""
	b.copies = []BackupCopy{mailCopy("inbox", "far", backupStart.Add(30*time.Hour))} // succeeded unseen, late again
	b.poll(75 * time.Hour)
	b.poll(75*time.Hour + 5*time.Minute)
	b.wantMails(2)
	if !strings.Contains(b.mails[1].body, "2030-01-11 18:00 UTC") {
		t.Fatalf("second gap:\n%s", b.mails[1].body)
	}
}

// Catches: a first restore test that failed shown as never tested.
func TestFirstRestoreTestThatFailed(t *testing.T) {
	b := newBackupBench(t)
	c := mailCopy("inbox", "far", backupStart)
	c.LastReadbackAt, c.LastReadbackOutcome = backupStart, "failed"
	b.copies = []BackupCopy{c}
	b.poll(0)
	view := b.view()
	row := view.Services[0].Sources[0].Copies[0]
	if row.ProvenAt != nil || row.RestoreFailedAt == nil || view.Counts.Unproven != 1 {
		t.Fatalf("failed restore test: %+v %+v", row, view.Counts)
	}
}

// Catches: a missing copy, a partial success, a failed run beside a fresh copy
// and a missing restore proof shown as the same thing.
func TestBackupStatesStayApart(t *testing.T) {
	b := newBackupBench(t)
	at := 48 * time.Hour
	now := backupStart.Add(at)
	named := func(deployment string, c BackupCopy) BackupCopy { c.Deployment = deployment; return c }
	proven := mailCopy("data", "near", now)
	proven.LastVerifiedAt = backupStart
	failedRun := mailCopy("data", "near", now.Add(-2*time.Hour))
	failedRun.Outcome, failedRun.CompletedAt = "failed", now
	failedRestore := mailCopy("data", "near", now)
	failedRestore.LastVerifiedAt, failedRestore.LastReadbackAt, failedRestore.LastReadbackOutcome = backupStart, now, "failed"
	slowReport := proven
	slowReport.CompletedAt = now.Add(time.Second) // times may differ although the run succeeded
	late := mailCopy("data", "far", backupStart)
	never := mailCopy("data", "near", time.Time{})

	b.copies = []BackupCopy{named("never", never)}
	b.poll(0)
	if got := b.view().Services[0].State; got != "waiting" {
		t.Fatalf("a newly required copy is %q", got)
	}
	b.copies = []BackupCopy{
		named("never", never),
		named("partial", mailCopy("data", "near", now)), named("partial", late),
		named("failed-run", failedRun),
		named("failed-restore", failedRestore),
		named("unproven", mailCopy("data", "near", now)),
		named("proven", proven), named("slow-report", slowReport),
		{Target: "app-01", Source: "platform-db", Destination: "near", Outcome: "succeeded", CompletedAt: now, LastSuccessAt: now, LastVerifiedAt: now},
	}
	b.poll(at)
	view := b.view()
	services := map[string]BackupServiceView{}
	for _, s := range view.Services {
		services[s.Name] = s
	}
	for name, want := range map[string]string{"never": "none", "partial": "partial", "failed-run": "failed", "failed-restore": "ok", "unproven": "ok", "proven": "ok", "platform-db": "ok"} {
		if services[name].State != want {
			t.Errorf("%s: got %q, want %q", name, services[name].State, want)
		}
	}
	if view.Services[0].Name != "never" || view.Services[1].Name != "partial" {
		t.Errorf("what needs attention must come first: %+v", view.Services)
	}
	if services["failed-run"].Sources[0].Copies[0].LastFailedAt == nil || services["slow-report"].Sources[0].Copies[0].LastFailedAt != nil {
		t.Error("only a failed run may be shown as failed")
	}
	first := func(name string) BackupCopyView { return services[name].Sources[0].Copies[0] }
	if first("never").State != copyMissing || first("unproven").ProvenAt != nil || first("proven").ProvenAt == nil ||
		first("failed-restore").RestoreFailedAt == nil || first("proven").RestoreFailedAt != nil {
		t.Errorf("copies: %+v", services)
	}
	if view.Unknown || view.Counts != (BackupCounts{Copies: 9, Fresh: 7, Attention: 2, Unproven: 5}) {
		t.Errorf("counts: %+v", view.Counts)
	}
}

// Catches: a lost or broken source that turns copies overdue, wipes them, looks
// healthy or goes unnoticed for good.
func TestLostBackupSourceIsUnknown(t *testing.T) {
	b := newBackupBench(t)
	b.copies = []BackupCopy{mailCopy("inbox", "near", backupStart)}
	b.poll(0)
	overview := ScopeOverview{Verdict: "healthy", Healthy: true}
	overview.addBackups(b.view())
	if !overview.Healthy {
		t.Fatalf("fresh copies spoil the verdict: %+v", overview.Backups)
	}

	b.copies = nil // an empty list is no proof that nothing is required
	b.poll(5 * time.Minute)
	if view := b.view(); !view.Unknown || view.Error != "invalid_list" || view.Counts.Fresh != 1 {
		t.Fatalf("the first bad reading after a good one: %+v", view)
	}
	b.copies = []BackupCopy{mailCopy("inbox", "near", backupStart)}
	b.poll(6 * time.Minute)
	b.now = b.now.Add(16 * time.Minute) // no poll finished since
	if !b.view().Unknown {
		t.Fatal("an old list still counts as current")
	}
	b.failure = "timeout"
	b.poll(25 * time.Hour)
	view := b.view()
	if !view.Unknown || view.Error != "timeout" || view.Counts.Copies != 1 || view.Counts.Attention != 0 {
		t.Fatalf("lost source: %+v", view)
	}
	overview.addBackups(view)
	if overview.Healthy || overview.Verdict != "incomplete" {
		t.Fatalf("verdict: %+v", overview)
	}
	b.wantMails(0)
	b.poll(27 * time.Hour)
	b.poll(28 * time.Hour)
	b.wantMails(1)
	if b.mails[0].subject != "Khnum nie wie, jaki jest stan kopii" {
		t.Fatalf("subject: %q", b.mails[0].subject)
	}

	b.failure = ""
	b.copies = []BackupCopy{mailCopy("inbox", "near", backupStart.Add(29*time.Hour))}
	b.poll(29 * time.Hour)
	if view := b.view(); view.Unknown || view.Error != "" || view.Counts.Fresh != 1 {
		t.Fatalf("recovered source: %+v", view)
	}
	b.wantMails(1)
}

func TestReadBackupListRejectsIncompleteLists(t *testing.T) {
	good := `{"target":"a","deployment":"d","unit":"u","backup":"b","source":"","destination":"x","last_success_at":null}`
	for name, copies := range map[string]string{
		"no copies": ``, "duplicate": good + "," + good,
		"no destination": `{"target":"a","source":"s"}`,
		"no source":      `{"target":"a","destination":"x"}`,
	} {
		if _, _, err := ReadBackupList([]byte(`{"observed_at":"2030-01-01T00:00:00Z","backup_coverage":[` + copies + `]}`)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if _, _, err := ReadBackupList([]byte(`{"observed_at":"2030-01-01T00:00:00Z","backups":[]}`)); err == nil {
		t.Error("a source without the list was accepted")
	}
	if _, copies, err := ReadBackupList([]byte(`{"view":"fleet","observed_at":"2030-01-01T00:00:00Z","backup_coverage":[` + good + `]}`)); err != nil || len(copies) != 1 || !copies[0].LastSuccessAt.IsZero() {
		t.Errorf("good list: %v %+v", err, copies)
	}
}

func TestBackupListSendsItsToken(t *testing.T) {
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer reader" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_, _ = io.WriteString(w, "{}")
	}))
	defer source.Close()
	spec := BackupsSpec{URL: source.URL, TokenFile: filepath.Join(t.TempDir(), "token"), timeoutDur: 5 * time.Second}
	if _, failure := fetchBackupList(context.Background(), spec); failure != "no_token" {
		t.Fatalf("without a token: %q", failure)
	}
	if err := os.WriteFile(spec.TokenFile, []byte("reader\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if body, failure := fetchBackupList(context.Background(), spec); failure != "" || string(body) != "{}" {
		t.Fatalf("with a token: %q %q", failure, body)
	}
	spec.URL, spec.Timeout, spec.Interval = "http://backups.example.org/", "5s", "5m"
	if spec.validate() == nil {
		t.Fatal("a token may not travel over plain HTTP")
	}
}
