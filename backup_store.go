package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"
)

const backupSchemaSQL = `
CREATE TABLE IF NOT EXISTS backup_copies (
	id TEXT PRIMARY KEY,
	copy_json TEXT NOT NULL,
	first_seen_at TEXT NOT NULL,
	notified_at TEXT NOT NULL DEFAULT ''
);

CREATE TABLE IF NOT EXISTS backup_feed (
	id INTEGER PRIMARY KEY CHECK (id = 1),
	first_tried_at TEXT NOT NULL,
	read_at TEXT NOT NULL DEFAULT '',
	observed_at TEXT NOT NULL DEFAULT '',
	error TEXT NOT NULL DEFAULT '',
	notified_at TEXT NOT NULL DEFAULT ''
);
`

// RecordBackupFailure notes that the list could not be read and keeps the last one.
func (s *Store) RecordBackupFailure(ctx context.Context, at time.Time, reason string) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO backup_feed (id, first_tried_at, error) VALUES (1, ?, ?)
		ON CONFLICT(id) DO UPDATE SET error = excluded.error`, formatTime(at), reason)
	return err
}

// RecordBackupList replaces the known list with a newer one. A copy keeps the
// time it was first required and, until its next success, the fact that somebody
// was told about it. A copy no longer required is forgotten.
func (s *Store) RecordBackupList(ctx context.Context, at, observedAt time.Time, copies []BackupCopy) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	known, err := loadBackupCopies(ctx, tx)
	if err != nil {
		return err
	}
	previous := make(map[string]BackupCopy, len(known))
	for _, c := range known {
		previous[c.id()] = c
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM backup_copies`); err != nil {
		return err
	}
	for _, c := range copies {
		c.FirstSeenAt = at
		if old, found := previous[c.id()]; found {
			c.FirstSeenAt = old.FirstSeenAt
			// A newer success ended the reported gap, even if nobody saw it fresh.
			if !c.LastSuccessAt.After(old.LastSuccessAt) {
				c.NotifiedAt = old.NotifiedAt
			}
		}
		raw, err := json.Marshal(c)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO backup_copies (id, copy_json, first_seen_at, notified_at) VALUES (?, ?, ?, ?)`,
			c.id(), string(raw), formatTime(c.FirstSeenAt), formatTime(c.NotifiedAt)); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO backup_feed (id, first_tried_at, read_at, observed_at) VALUES (1, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET read_at = excluded.read_at, observed_at = excluded.observed_at, error = '', notified_at = ''`,
		formatTime(at), formatTime(at), formatTime(observedAt)); err != nil {
		return err
	}
	return tx.Commit()
}

// Backups returns the last known list and how reading it went.
func (s *Store) Backups(ctx context.Context) (BackupFeedState, []BackupCopy, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return BackupFeedState{}, nil, err
	}
	defer tx.Rollback()
	var feed BackupFeedState
	var tried, read, observed, notified string
	err = tx.QueryRowContext(ctx, `SELECT first_tried_at, read_at, observed_at, error, notified_at FROM backup_feed WHERE id = 1`).
		Scan(&tried, &read, &observed, &feed.Error, &notified)
	if errors.Is(err, sql.ErrNoRows) {
		return feed, nil, nil
	}
	if err != nil {
		return feed, nil, err
	}
	for value, into := range map[*string]*time.Time{&tried: &feed.FirstTriedAt, &read: &feed.ReadAt, &observed: &feed.ObservedAt, &notified: &feed.NotifiedAt} {
		if *into, err = parseTime(*value); err != nil {
			return feed, nil, err
		}
	}
	copies, err := loadBackupCopies(ctx, tx)
	return feed, copies, err
}

func loadBackupCopies(ctx context.Context, tx *sql.Tx) ([]BackupCopy, error) {
	rows, err := tx.QueryContext(ctx, `SELECT copy_json, first_seen_at, notified_at FROM backup_copies ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []BackupCopy
	for rows.Next() {
		var c BackupCopy
		var raw, firstSeen, notified string
		if err := rows.Scan(&raw, &firstSeen, &notified); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(raw), &c); err != nil {
			return nil, err
		}
		if c.FirstSeenAt, err = parseTime(firstSeen); err != nil {
			return nil, err
		}
		if c.NotifiedAt, err = parseTime(notified); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// SetBackupsNotified records, or with a zero time clears, that a notification
// about these copies went out.
func (s *Store) SetBackupsNotified(ctx context.Context, copies []BackupCopy, at time.Time) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, c := range copies {
		if _, err := tx.ExecContext(ctx, `UPDATE backup_copies SET notified_at = ? WHERE id = ?`, formatTime(at), c.id()); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *Store) SetBackupFeedNotified(ctx context.Context, at time.Time) error {
	_, err := s.db.ExecContext(ctx, `UPDATE backup_feed SET notified_at = ? WHERE id = 1`, formatTime(at))
	return err
}
