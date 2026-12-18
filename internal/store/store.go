// Package store keeps the messages of allowed groups in a local SQLite database.
package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	_ "modernc.org/sqlite" // pure-Go SQLite driver, registered as "sqlite"
)

// Message is one stored WhatsApp message.
type Message struct {
	Chat       string    `json:"chat"`
	ID         string    `json:"id"`
	Sender     string    `json:"sender"`
	SenderName string    `json:"sender_name"`
	Timestamp  time.Time `json:"timestamp"`
	Text       string    `json:"text"`
	QuotedID   string    `json:"quoted_id,omitempty"`
	Kind       string    `json:"kind"`
	// Media summarizes the message's media item, when one is stored. GET /messages
	// fills it in; it is not a column of the messages table.
	Media *MediaSummary `json:"media,omitempty"`
}

// ErrNotFound is returned by Get when the message is not stored.
var ErrNotFound = errors.New("message not found")

// Store wraps the messages database.
type Store struct {
	db *sql.DB
}

const schema = `
CREATE TABLE IF NOT EXISTS messages (
	chat        TEXT    NOT NULL,
	id          TEXT    NOT NULL,
	sender      TEXT    NOT NULL,
	sender_name TEXT    NOT NULL DEFAULT '',
	timestamp   INTEGER NOT NULL,
	text        TEXT    NOT NULL DEFAULT '',
	quoted_id   TEXT    NOT NULL DEFAULT '',
	kind        TEXT    NOT NULL,
	PRIMARY KEY (chat, id)
);
CREATE INDEX IF NOT EXISTS messages_chat_ts ON messages (chat, timestamp);
`

// DSN builds a modernc SQLite connection string with the pragmas both databases need.
func DSN(path string) string {
	return "file:" + path + "?_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)"
}

// Open opens (and creates if needed) the messages database at path.
func Open(path string) (*Store, error) {
	db, err := sql.Open("sqlite", DSN(path))
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	if _, err := db.Exec(schema + mediaSchema + quotaSchema); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("migrate %s: %w", path, err)
	}
	if err := migrateMedia(db); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("migrate %s: %w", path, err)
	}
	return &Store{db: db}, nil
}

// Close closes the database.
func (s *Store) Close() error { return s.db.Close() }

// Save stores m. Saving the same (chat, id) twice keeps the first copy, which makes
// redelivered messages harmless.
func (s *Store) Save(ctx context.Context, m Message) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO messages (chat, id, sender, sender_name, timestamp, text, quoted_id, kind)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (chat, id) DO NOTHING`,
		m.Chat, m.ID, m.Sender, m.SenderName, m.Timestamp.Unix(), m.Text, m.QuotedID, m.Kind)
	return err
}

// Get returns one message.
func (s *Store) Get(ctx context.Context, chat, id string) (Message, error) {
	row := s.db.QueryRowContext(ctx, `
		SELECT chat, id, sender, sender_name, timestamp, text, quoted_id, kind
		FROM messages WHERE chat = ? AND id = ?`, chat, id)
	m, err := scan(row)
	if errors.Is(err, sql.ErrNoRows) {
		return Message{}, ErrNotFound
	}
	return m, err
}

// ListQuery filters List. Zero values mean "no filter".
type ListQuery struct {
	Chat  string
	Since time.Time
	Limit int
}

// List returns the latest Limit messages newer than Since, oldest first.
func (s *Store) List(ctx context.Context, q ListQuery) ([]Message, error) {
	query := `SELECT chat, id, sender, sender_name, timestamp, text, quoted_id, kind
		FROM messages WHERE timestamp > ?`
	args := []any{q.Since.Unix()}
	if q.Since.IsZero() {
		args[0] = int64(-1 << 62)
	}
	if q.Chat != "" {
		query += ` AND chat = ?`
		args = append(args, q.Chat)
	}
	query += ` ORDER BY timestamp DESC, rowid DESC LIMIT ?`
	args = append(args, q.Limit)

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []Message{}
	for rows.Next() {
		m, err := scan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// Reverse so callers read the conversation in order.
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return out, nil
}

type scanner interface{ Scan(dest ...any) error }

func scan(r scanner) (Message, error) {
	var m Message
	var ts int64
	err := r.Scan(&m.Chat, &m.ID, &m.Sender, &m.SenderName, &ts, &m.Text, &m.QuotedID, &m.Kind)
	m.Timestamp = time.Unix(ts, 0).UTC()
	return m, err
}
