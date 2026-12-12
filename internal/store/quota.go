package store

import (
	"context"
	"database/sql"
	"errors"
)

// quotaSchema counts calls to the bot per sender and month. month is "YYYY-MM" in the
// bridge's quota time zone; warned records that the over-quota reply was sent.
const quotaSchema = `
CREATE TABLE IF NOT EXISTS quota_usage (
	sender TEXT    NOT NULL,
	month  TEXT    NOT NULL,
	name   TEXT    NOT NULL DEFAULT '',
	count  INTEGER NOT NULL DEFAULT 0,
	warned INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY (sender, month)
);
`

// QuotaUsage is one sender's usage in one month.
type QuotaUsage struct {
	Sender string `json:"sender"`
	Name   string `json:"name"`
	Month  string `json:"month"`
	Count  int    `json:"count"`
	Warned bool   `json:"warned"`
}

// ConsumeQuota counts one call by sender in month when the sender has used fewer than
// limit calls. It returns the count after the call and whether the call was counted;
// when it was not, count is the usage that was already there. name, when not empty,
// refreshes the stored display name.
func (s *Store) ConsumeQuota(ctx context.Context, sender, month, name string, limit int) (count int, ok bool, err error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, false, err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO quota_usage (sender, month, name) VALUES (?, ?, ?)
		ON CONFLICT (sender, month) DO UPDATE SET name = excluded.name WHERE excluded.name != ''`,
		sender, month, name); err != nil {
		return 0, false, err
	}
	res, err := tx.ExecContext(ctx, `
		UPDATE quota_usage SET count = count + 1
		WHERE sender = ? AND month = ? AND count < ?`, sender, month, limit)
	if err != nil {
		return 0, false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, false, err
	}
	if err := tx.QueryRowContext(ctx, `
		SELECT count FROM quota_usage WHERE sender = ? AND month = ?`, sender, month).Scan(&count); err != nil {
		return 0, false, err
	}
	return count, n == 1, tx.Commit()
}

// MarkQuotaWarned records that sender got the over-quota reply in month. It reports
// whether this is the first time, so the reply is sent once a month.
func (s *Store) MarkQuotaWarned(ctx context.Context, sender, month string) (first bool, err error) {
	res, err := s.db.ExecContext(ctx, `
		INSERT INTO quota_usage (sender, month, warned) VALUES (?, ?, 1)
		ON CONFLICT (sender, month) DO UPDATE SET warned = 1 WHERE warned = 0`, sender, month)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// ListQuota returns every sender's usage in month, most calls first.
func (s *Store) ListQuota(ctx context.Context, month string) ([]QuotaUsage, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT sender, name, month, count, warned FROM quota_usage
		WHERE month = ? ORDER BY count DESC, sender`, month)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []QuotaUsage{}
	for rows.Next() {
		var u QuotaUsage
		if err := rows.Scan(&u.Sender, &u.Name, &u.Month, &u.Count, &u.Warned); err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

// GetQuota returns sender's usage in month; a sender with no calls has a zero count.
func (s *Store) GetQuota(ctx context.Context, sender, month string) (QuotaUsage, error) {
	u := QuotaUsage{Sender: sender, Month: month}
	err := s.db.QueryRowContext(ctx, `
		SELECT name, count, warned FROM quota_usage WHERE sender = ? AND month = ?`,
		sender, month).Scan(&u.Name, &u.Count, &u.Warned)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return u, err
}

// ResetQuota forgets sender's usage in month, so they get the full quota back and
// will be warned again. It reports whether there was anything to forget.
func (s *Store) ResetQuota(ctx context.Context, sender, month string) (bool, error) {
	res, err := s.db.ExecContext(ctx, `DELETE FROM quota_usage WHERE sender = ? AND month = ?`, sender, month)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}
