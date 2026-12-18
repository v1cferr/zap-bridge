package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// Download statuses of a media item.
const (
	MediaPending    = "pending"    // recorded, not downloaded yet
	MediaDownloaded = "downloaded" // the file is on disk
	MediaExpired    = "expired"    // gone from WhatsApp's servers; Path is the thumbnail, if any
	MediaFailed     = "failed"     // download failed for another reason (see Error)
)

// Processing states of a media item (transcripts and video frames).
const (
	ProcNone    = "none"    // nothing to do for this kind (images, documents)
	ProcQueued  = "queued"  // waiting for the processing worker
	ProcRunning = "running" // being processed; re-queued after a restart
	ProcDone    = "done"    // finished; ProcError may hold a partial failure
	ProcSkipped = "skipped" // not possible with this setup (for example no whisper model)
	ProcFailed  = "failed"  // processing failed (see ProcError)
)

// Media is one media item (image, video, audio, document or sticker) of a group. It is
// keyed by (chat, id) like a message, but the table is independent of messages: items
// fetched from history never appear in the messages table.
type Media struct {
	Chat      string    `json:"chat"`
	ID        string    `json:"id"`
	Sender    string    `json:"sender"`
	Timestamp time.Time `json:"timestamp"`
	Kind      string    `json:"kind"`
	Mime      string    `json:"mime"`
	FileName  string    `json:"file_name,omitempty"`
	Caption   string    `json:"caption,omitempty"`
	// Size is the size announced by WhatsApp, in bytes.
	Size int64 `json:"size"`
	// FileSHA256 is the hex SHA-256 of the plaintext file: as the sender announces it
	// until the item is downloaded, then as computed from the file itself. The same
	// sticker or image sent again has the same hash.
	FileSHA256 string `json:"file_sha256,omitempty"`
	// Animated is set for animated stickers, whose Frames are extracted like a video's.
	Animated bool `json:"animated,omitempty"`
	// Path is the local file: the media itself, or the thumbnail when Status is expired.
	Path   string `json:"path,omitempty"`
	Status string `json:"status"`
	Error  string `json:"error,omitempty"`
	// ThumbnailOnly is set when the item expired and Path is the message's small
	// embedded thumbnail, not the media itself.
	ThumbnailOnly bool `json:"thumbnail_only,omitempty"`

	Processing  string    `json:"processing"`
	ProcError   string    `json:"processing_error,omitempty"`
	Transcript  string    `json:"transcript,omitempty"`
	Frames      []string  `json:"frames,omitempty"`
	Description string    `json:"description,omitempty"`
	DescribedAt time.Time `json:"described_at,omitzero"`

	// Raw is the serialized waE2E.Message the item came from. It holds the media key,
	// so it never leaves the database; it lets a pending download resume after a restart.
	Raw []byte `json:"-"`
}

// MediaSummary is the short form of a media item shown on GET /messages.
type MediaSummary struct {
	Kind          string `json:"kind"`
	Mime          string `json:"mime"`
	FileName      string `json:"file_name,omitempty"`
	Path          string `json:"path,omitempty"`
	Status        string `json:"status"`
	ThumbnailOnly bool   `json:"thumbnail_only,omitempty"`
	Animated      bool   `json:"animated,omitempty"`
	// Frames are the extracted frames of a video or an animated sticker.
	Frames      []string `json:"frames,omitempty"`
	Description string   `json:"description,omitempty"`
}

// Summary returns the short form of m.
func (m Media) Summary() *MediaSummary {
	return &MediaSummary{
		Kind: m.Kind, Mime: m.Mime, FileName: m.FileName, Path: m.Path, Status: m.Status,
		ThumbnailOnly: m.ThumbnailOnly, Animated: m.Animated, Frames: m.Frames, Description: m.Description,
	}
}

// ErrMediaNotFound is returned when a media item is not stored.
var ErrMediaNotFound = errors.New("media not found")

const mediaSchema = `
CREATE TABLE IF NOT EXISTS media (
	chat         TEXT    NOT NULL,
	id           TEXT    NOT NULL,
	sender       TEXT    NOT NULL DEFAULT '',
	timestamp    INTEGER NOT NULL,
	kind         TEXT    NOT NULL,
	mime         TEXT    NOT NULL DEFAULT '',
	file_name    TEXT    NOT NULL DEFAULT '',
	caption      TEXT    NOT NULL DEFAULT '',
	size         INTEGER NOT NULL DEFAULT 0,
	path         TEXT    NOT NULL DEFAULT '',
	status       TEXT    NOT NULL,
	error        TEXT    NOT NULL DEFAULT '',
	processing   TEXT    NOT NULL DEFAULT 'none',
	proc_error   TEXT    NOT NULL DEFAULT '',
	transcript   TEXT    NOT NULL DEFAULT '',
	frames       TEXT    NOT NULL DEFAULT '[]',
	description  TEXT    NOT NULL DEFAULT '',
	described_at INTEGER NOT NULL DEFAULT 0,
	raw          BLOB,
	PRIMARY KEY (chat, id)
);
CREATE INDEX IF NOT EXISTS media_chat_ts ON media (chat, timestamp);
CREATE INDEX IF NOT EXISTS media_processing ON media (processing);
`

// mediaAddedColumns are the media columns added after the table first shipped.
// migrateMedia adds the ones an older database lacks.
var mediaAddedColumns = []struct{ name, def string }{
	{"file_sha256", "TEXT NOT NULL DEFAULT ''"},
	{"animated", "INTEGER NOT NULL DEFAULT 0"},
}

// migrateMedia brings an existing media table up to the current columns.
func migrateMedia(db *sql.DB) error {
	rows, err := db.Query(`SELECT name FROM pragma_table_info('media')`)
	if err != nil {
		return err
	}
	have := map[string]bool{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			_ = rows.Close()
			return err
		}
		have[name] = true
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	for _, c := range mediaAddedColumns {
		if have[c.name] {
			continue
		}
		if _, err := db.Exec(`ALTER TABLE media ADD COLUMN ` + c.name + ` ` + c.def); err != nil {
			return fmt.Errorf("add media.%s: %w", c.name, err)
		}
	}
	// The description cache looks items up by chat and hash. (An earlier, partial
	// index on the hash alone was never picked by the planner.)
	_, err = db.Exec(`DROP INDEX IF EXISTS media_file_sha256;
		CREATE INDEX IF NOT EXISTS media_chat_sha256 ON media (chat, file_sha256)`)
	return err
}

// sharedKinds are the kinds whose description is shared by file hash within a chat:
// a description saved for one downloaded item also describes the other downloaded
// items of these kinds with the same verified FileSHA256 in the same chat. A sticker
// or an image is fully described by its pixels, and stickers in particular are sent
// again and again. The cache never crosses chats: a description written where only
// the owner is served must not reach a group served to its members. Other kinds keep
// their own descriptions.
const sharedKinds = `('image', 'sticker')`

const mediaColumns = `chat, id, sender, timestamp, kind, mime, file_name, caption, size, path,
	status, error, processing, proc_error, transcript, frames, description, described_at, raw,
	file_sha256, animated`

// AddMedia records m when (chat, id) is not stored yet and reports whether it did. An
// existing item is left alone, so a redelivered message or a repeated fetch is harmless.
func (s *Store) AddMedia(ctx context.Context, m Media) (bool, error) {
	if m.Status == "" {
		m.Status = MediaPending
	}
	if m.Processing == "" {
		m.Processing = ProcNone
	}
	frames, _ := json.Marshal(nonNil(m.Frames))
	res, err := s.db.ExecContext(ctx, `
		INSERT INTO media (`+mediaColumns+`)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (chat, id) DO NOTHING`,
		m.Chat, m.ID, m.Sender, m.Timestamp.Unix(), m.Kind, m.Mime, m.FileName, m.Caption, m.Size, m.Path,
		m.Status, m.Error, m.Processing, m.ProcError, m.Transcript, string(frames), m.Description,
		unixOrZero(m.DescribedAt), m.Raw, m.FileSHA256, m.Animated)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// SetVerifiedHash records the SHA-256 computed from a downloaded item's file and, when
// the item has no description yet, gives it the latest description of a downloaded
// item of the same file in the same chat (sharedKinds only). It reports whether it
// inherited one. Call it only after the download succeeded: the sender's announced hash
// is never trusted for the cache.
func (s *Store) SetVerifiedHash(ctx context.Context, chat, id, hash string) (bool, error) {
	if err := s.exec(ctx, `UPDATE media SET file_sha256 = ? WHERE chat = ? AND id = ?`, hash, chat, id); err != nil {
		return false, err
	}
	if hash == "" {
		return false, nil
	}
	res, err := s.db.ExecContext(ctx, `
		UPDATE media SET (description, described_at) = (
			SELECT description, described_at FROM media
			WHERE chat = ?1 AND file_sha256 = ?3 AND file_sha256 <> '' AND status = ?4
				AND kind IN `+sharedKinds+` AND description <> ''
			ORDER BY described_at DESC, rowid DESC LIMIT 1)
		WHERE chat = ?1 AND id = ?2 AND status = ?4 AND kind IN `+sharedKinds+` AND description = '' AND EXISTS (
			SELECT 1 FROM media
			WHERE chat = ?1 AND file_sha256 = ?3 AND file_sha256 <> '' AND status = ?4
				AND kind IN `+sharedKinds+` AND description <> '')`,
		chat, id, hash, MediaDownloaded)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// GetMedia returns one media item.
func (s *Store) GetMedia(ctx context.Context, chat, id string) (Media, error) {
	row := s.db.QueryRowContext(ctx, `SELECT `+mediaColumns+` FROM media WHERE chat = ? AND id = ?`, chat, id)
	m, err := scanMedia(row)
	if errors.Is(err, sql.ErrNoRows) {
		return Media{}, ErrMediaNotFound
	}
	return m, err
}

// SetMediaDownload records the outcome of a download and the processing it needs.
// raw is kept only while the item may still be downloaded again.
func (s *Store) SetMediaDownload(ctx context.Context, chat, id, status, errMsg, path, processing string, raw []byte) error {
	return s.exec(ctx, `UPDATE media SET status = ?, error = ?, path = ?, processing = ?, proc_error = '', raw = ?
		WHERE chat = ? AND id = ?`, status, errMsg, path, processing, raw, chat, id)
}

// SetMediaRaw replaces the stored message of an item that will be downloaded again.
func (s *Store) SetMediaRaw(ctx context.Context, chat, id string, raw []byte) error {
	return s.exec(ctx, `UPDATE media SET raw = ? WHERE chat = ? AND id = ?`, raw, chat, id)
}

// SetMediaPath sets the local file of an item.
func (s *Store) SetMediaPath(ctx context.Context, chat, id, path string) error {
	return s.exec(ctx, `UPDATE media SET path = ? WHERE chat = ? AND id = ?`, path, chat, id)
}

// ExpiredWithoutFile returns the expired items that have no local file but still have
// their message, whose thumbnail may fill in.
func (s *Store) ExpiredWithoutFile(ctx context.Context) ([]Media, error) {
	return s.queryMedia(ctx, `SELECT `+mediaColumns+` FROM media
		WHERE status = ? AND path = '' AND raw IS NOT NULL ORDER BY timestamp, rowid`, MediaExpired)
}

// SetProcessing moves an item to a processing state.
func (s *Store) SetProcessing(ctx context.Context, chat, id, state, errMsg string) error {
	return s.exec(ctx, `UPDATE media SET processing = ?, proc_error = ? WHERE chat = ? AND id = ?`,
		state, errMsg, chat, id)
}

// FinishProcessing stores the processing results and its final state.
func (s *Store) FinishProcessing(ctx context.Context, chat, id, state, errMsg, transcript string, frames []string) error {
	f, _ := json.Marshal(nonNil(frames))
	return s.exec(ctx, `UPDATE media SET processing = ?, proc_error = ?, transcript = ?, frames = ?
		WHERE chat = ? AND id = ?`, state, errMsg, transcript, string(f), chat, id)
}

// SetDescription stores the bot's description of an item. When the item is a
// downloaded item of a sharedKinds kind, the description also fills the downloaded
// items of those kinds in the same chat with the same verified hash that have none
// yet; shared is how many.
func (s *Store) SetDescription(ctx context.Context, chat, id, description string, at time.Time) (shared int64, err error) {
	if err := s.exec(ctx, `UPDATE media SET description = ?, described_at = ? WHERE chat = ? AND id = ?`,
		description, at.Unix(), chat, id); err != nil {
		return 0, err
	}
	res, err := s.db.ExecContext(ctx, `
		UPDATE media SET description = ?1, described_at = ?2
		WHERE chat = ?3 AND description = '' AND status = ?5 AND kind IN `+sharedKinds+`
			AND file_sha256 <> '' AND file_sha256 = (
				SELECT file_sha256 FROM media
				WHERE chat = ?3 AND id = ?4 AND file_sha256 <> '' AND status = ?5 AND kind IN `+sharedKinds+`)`,
		description, at.Unix(), chat, id, MediaDownloaded)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// SetAnimated records whether an item is animated, once its file shows it.
func (s *Store) SetAnimated(ctx context.Context, chat, id string, animated bool) error {
	return s.exec(ctx, `UPDATE media SET animated = ? WHERE chat = ? AND id = ?`, animated, chat, id)
}

// RequeueInterrupted moves items left running by a crash or restart back to queued.
func (s *Store) RequeueInterrupted(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, `UPDATE media SET processing = ? WHERE processing = ?`, ProcQueued, ProcRunning)
	return err
}

// NextQueued returns the oldest item waiting for processing, or ErrMediaNotFound.
func (s *Store) NextQueued(ctx context.Context) (Media, error) {
	row := s.db.QueryRowContext(ctx, `SELECT `+mediaColumns+` FROM media WHERE processing = ?
		ORDER BY timestamp, rowid LIMIT 1`, ProcQueued)
	m, err := scanMedia(row)
	if errors.Is(err, sql.ErrNoRows) {
		return Media{}, ErrMediaNotFound
	}
	return m, err
}

// PendingMedia returns the items still waiting for their download.
func (s *Store) PendingMedia(ctx context.Context) ([]Media, error) {
	return s.queryMedia(ctx, `SELECT `+mediaColumns+` FROM media WHERE status = ? ORDER BY timestamp, rowid`, MediaPending)
}

// MediaQuery filters ListMedia. Zero values mean "no filter".
type MediaQuery struct {
	Chat        string
	Since       time.Time
	Status      string
	Undescribed bool
	Limit       int
}

// ListMedia returns the latest Limit items newer than Since, oldest first.
func (s *Store) ListMedia(ctx context.Context, q MediaQuery) ([]Media, error) {
	query := `SELECT ` + mediaColumns + ` FROM media WHERE timestamp > ?`
	args := []any{q.Since.Unix()}
	if q.Since.IsZero() {
		args[0] = int64(-1 << 62)
	}
	if q.Chat != "" {
		query += ` AND chat = ?`
		args = append(args, q.Chat)
	}
	if q.Status != "" {
		query += ` AND status = ?`
		args = append(args, q.Status)
	}
	if q.Undescribed {
		query += ` AND description = ''`
	}
	query += ` ORDER BY timestamp DESC, rowid DESC LIMIT ?`
	args = append(args, q.Limit)
	out, err := s.queryMedia(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return out, nil
}

func (s *Store) queryMedia(ctx context.Context, query string, args ...any) ([]Media, error) {
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []Media{}
	for rows.Next() {
		m, err := scanMedia(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

func (s *Store) exec(ctx context.Context, query string, args ...any) error {
	res, err := s.db.ExecContext(ctx, query, args...)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n == 0 {
		return ErrMediaNotFound
	}
	return nil
}

func scanMedia(r scanner) (Media, error) {
	var m Media
	var ts, described int64
	var frames string
	err := r.Scan(&m.Chat, &m.ID, &m.Sender, &ts, &m.Kind, &m.Mime, &m.FileName, &m.Caption, &m.Size, &m.Path,
		&m.Status, &m.Error, &m.Processing, &m.ProcError, &m.Transcript, &frames, &m.Description, &described, &m.Raw,
		&m.FileSHA256, &m.Animated)
	if err != nil {
		return Media{}, err
	}
	m.Timestamp = time.Unix(ts, 0).UTC()
	if described != 0 {
		m.DescribedAt = time.Unix(described, 0).UTC()
	}
	_ = json.Unmarshal([]byte(frames), &m.Frames)
	m.ThumbnailOnly = m.Status == MediaExpired && m.Path != ""
	return m, nil
}

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

func unixOrZero(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.Unix()
}
