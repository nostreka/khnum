package main

import (
	"context"
	"crypto/tls"
	"fmt"
	"log"
	"mime"
	"net"
	"net/mail"
	"net/smtp"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"
)

// EmailSpec declares where notifications go. The server must offer STARTTLS.
type EmailSpec struct {
	Host         string `json:"host"`
	Port         int    `json:"port"`
	Username     string `json:"username"`
	PasswordFile string `json:"password_file"`
	From         string `json:"from"`
	To           string `json:"to"`
	PanelURL     string `json:"panel_url,omitempty"`
}

func (e *EmailSpec) validate() error {
	if strings.TrimSpace(e.Host) == "" || e.Port < 1 || e.Port > 65535 || e.Username == "" || e.PasswordFile == "" {
		return fmt.Errorf("host, port, username and password_file are required")
	}
	for _, address := range []string{e.From, e.To} {
		if _, err := mail.ParseAddress(address); err != nil {
			return fmt.Errorf("from and to must be email addresses")
		}
	}
	return nil
}

func sendEmail(ctx context.Context, e EmailSpec, subject, body string) error {
	password, err := os.ReadFile(e.PasswordFile)
	if err != nil {
		return fmt.Errorf("read mail password: %w", err)
	}
	from, _ := mail.ParseAddress(e.From)
	to, _ := mail.ParseAddress(e.To)

	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	conn, err := (&net.Dialer{}).DialContext(ctx, "tcp", net.JoinHostPort(e.Host, strconv.Itoa(e.Port)))
	if err != nil {
		return err
	}
	defer conn.Close()
	deadline, _ := ctx.Deadline()
	_ = conn.SetDeadline(deadline)
	client, err := smtp.NewClient(conn, e.Host)
	if err != nil {
		return err
	}
	if err := client.StartTLS(&tls.Config{ServerName: e.Host}); err != nil {
		return err
	}
	if err := client.Auth(smtp.PlainAuth("", e.Username, strings.TrimSpace(string(password)), e.Host)); err != nil {
		return err
	}
	if err := client.Mail(from.Address); err != nil {
		return err
	}
	if err := client.Rcpt(to.Address); err != nil {
		return err
	}
	w, err := client.Data()
	if err != nil {
		return err
	}
	if _, err := fmt.Fprintf(w, "From: %s\r\nTo: %s\r\nSubject: %s\r\nDate: %s\r\nMIME-Version: 1.0\r\nContent-Type: text/plain; charset=utf-8\r\nContent-Transfer-Encoding: 8bit\r\n\r\n%s",
		from, to, mime.QEncoding.Encode("utf-8", subject), time.Now().UTC().Format(time.RFC1123Z),
		strings.ReplaceAll(body, "\n", "\r\n")); err != nil {
		return err
	}
	if err := w.Close(); err != nil {
		return err
	}
	_ = client.Quit() // accepted already
	return nil
}

// BackupWatcher polls the list of required copies and tells somebody once
// about each copy that is late.
type BackupWatcher struct {
	spec   *BackupsSpec
	polish bool
	store  *Store
	logger *log.Logger
	now    func() time.Time
	fetch  func(ctx context.Context, spec BackupsSpec) ([]byte, string)
	send   func(ctx context.Context, e EmailSpec, subject, body string) error
}

func NewBackupWatcher(cfg *PanelConfig, store *Store, logger *log.Logger) *BackupWatcher {
	return &BackupWatcher{spec: cfg.Backups, polish: cfg.Language == "pl", store: store, logger: logger,
		now: func() time.Time { return time.Now().UTC() }, fetch: func(ctx context.Context, spec BackupsSpec) ([]byte, string) { return spec.fetch(ctx) }, send: sendEmail}
}

// Run polls until ctx is canceled.
func (w *BackupWatcher) Run(ctx context.Context) {
	ticker := time.NewTicker(w.spec.intervalDur)
	defer ticker.Stop()
	for {
		if err := w.once(ctx); err != nil && ctx.Err() == nil {
			w.logger.Printf("backups: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (w *BackupWatcher) once(ctx context.Context) error {
	data, failure := w.fetch(ctx, *w.spec)
	if ctx.Err() != nil {
		return nil
	}
	now := w.now()
	var observedAt time.Time
	var copies []BackupCopy
	if failure == "" {
		var err error
		if observedAt, copies, err = ReadBackupList(data); err != nil {
			w.logger.Printf("backups: %v", err)
			failure = "invalid_list"
		} else if now.Sub(observedAt) > w.spec.unknownAfter() {
			failure = "old_list" // the source repeats something it no longer checks
		}
	}
	var err error
	if failure != "" {
		err = w.store.RecordBackupFailure(ctx, now, failure)
	} else {
		err = w.store.RecordBackupList(ctx, now, observedAt, copies)
	}
	if err != nil {
		return err
	}
	return w.notify(ctx, now)
}

// notify marks a copy only after the message was accepted, so a mail outage
// delays the message instead of losing it.
func (w *BackupWatcher) notify(ctx context.Context, now time.Time) error {
	if w.spec.Email == nil {
		return nil
	}
	feed, copies, err := w.store.Backups(ctx)
	if err != nil {
		return err
	}
	if feed.Error != "" {
		since := feed.ReadAt
		if since.IsZero() {
			since = feed.FirstTriedAt
		}
		if !feed.NotifiedAt.IsZero() || now.Sub(since) <= w.spec.overdueDur {
			return nil
		}
		subject, body := w.unknownMessage(since)
		if err := w.send(ctx, *w.spec.Email, subject, body); err != nil {
			return fmt.Errorf("send notification: %w", err)
		}
		return w.store.SetBackupFeedNotified(ctx, now)
	}

	var late, recovered []BackupCopy
	for _, c := range copies {
		attention := copyNeedsAttention(w.spec.copyState(c, feed.ObservedAt))
		if attention && c.NotifiedAt.IsZero() {
			late = append(late, c)
		}
		if !attention && !c.NotifiedAt.IsZero() {
			recovered = append(recovered, c)
		}
	}
	if err := w.store.SetBackupsNotified(ctx, recovered, time.Time{}); err != nil {
		return err
	}
	if len(late) == 0 {
		return nil
	}
	subject, body := w.lateMessage(late, copies, feed.ObservedAt)
	if err := w.send(ctx, *w.spec.Email, subject, body); err != nil {
		return fmt.Errorf("send notification: %w", err)
	}
	return w.store.SetBackupsNotified(ctx, late, now)
}

func (w *BackupWatcher) t(en, pl string) string {
	if w.polish {
		return pl
	}
	return en
}

func (w *BackupWatcher) footer() string {
	text := w.t("This is the only message about this. The panel shows the current state",
		"To jedyna wiadomość o tym braku. Aktualny stan pokazuje panel")
	if w.spec.Email.PanelURL != "" {
		return text + ": " + w.spec.Email.PanelURL + "\n"
	}
	return text + ".\n"
}

func (w *BackupWatcher) unknownMessage(since time.Time) (string, string) {
	return w.t("Khnum does not know the state of the backups", "Khnum nie wie, jaki jest stan kopii"),
		fmt.Sprintf(w.t("Khnum has not been able to read the list of backups since %s. The copies may be fine, but nobody would hear if one were missing.\n\n",
			"Od %s Khnum nie może odczytać listy kopii. Same kopie mogą być w porządku, ale o braku nikt by się nie dowiedział.\n\n"),
			mailTime(since)) + w.footer()
}

func (w *BackupWatcher) lateMessage(late, all []BackupCopy, asOf time.Time) (string, string) {
	var body strings.Builder
	body.WriteString(w.t("This data has had no successful copy in a required place for more than a day:\n\n",
		"Te dane od ponad doby nie mają udanej kopii w wymaganym miejscu:\n\n"))
	names := map[string]bool{}
	for _, c := range late {
		name := w.spec.serviceName(c)
		names[name] = true
		data := c.Source
		if c.Backup != "" {
			data = w.spec.name(c.Deployment+"/"+c.Backup, c.Backup)
		}
		fmt.Fprintf(&body, "- %s (%s), %s → %s\n  ", name, w.spec.name(c.Target), data, w.spec.name(c.Destination))
		if c.LastSuccessAt.IsZero() {
			body.WriteString(w.t("It was never copied there.", "Nigdy nie było tam kopii."))
		} else {
			fmt.Fprintf(&body, w.t("Last successful copy: %s.", "Ostatnia udana kopia: %s."), mailTime(c.LastSuccessAt))
		}
		if elsewhere := w.freshElsewhere(c, all, asOf); elsewhere != "" {
			fmt.Fprintf(&body, w.t(" A fresh copy exists in: %s.", " Świeża kopia jest w: %s."), elsewhere)
		} else {
			body.WriteString(w.t(" There is no fresh copy anywhere else.", " Nigdzie indziej też nie ma świeżej kopii."))
		}
		body.WriteString("\n")
	}
	body.WriteString("\n" + w.footer())

	list := make([]string, 0, len(names))
	for name := range names {
		list = append(list, name)
	}
	sort.Strings(list)
	if len(list) > 3 {
		list = append(list[:3], fmt.Sprintf(w.t("%d more", "jeszcze %d"), len(list)-3))
	}
	return w.t("No fresh copy: ", "Brak świeżej kopii: ") + strings.Join(list, ", "), body.String()
}

func (w *BackupWatcher) freshElsewhere(c BackupCopy, all []BackupCopy, asOf time.Time) string {
	var places []string
	for _, other := range all {
		same := other
		same.Destination = c.Destination
		if same.id() != c.id() || other.Destination == c.Destination {
			continue
		}
		if state := w.spec.copyState(other, asOf); state == copyOK || state == copyFailed {
			places = append(places, w.spec.name(other.Destination))
		}
	}
	return strings.Join(places, ", ")
}

func mailTime(t time.Time) string { return t.UTC().Format("2006-01-02 15:04 UTC") }
