package bridge

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"mime"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"google.golang.org/protobuf/proto"

	"github.com/v1cferr/zap-bridge/internal/store"
)

// ErrMediaExpired is what a MediaDownloader returns (wrapped) when the media is gone
// from WhatsApp's servers: the CDN answered 404 or 410 and asking the phone to upload
// it again did not work.
var ErrMediaExpired = errors.New("media expired")

// ErrNoStoredMessage means an item cannot be downloaded again because its message was
// not kept; POST /media/fetch with the message fixes that.
var ErrNoStoredMessage = errors.New("the item's message is not stored; post it to /media/fetch")

// DefaultDownloadInterval is the minimum time between two media downloads, so the
// account stays low-volume even when the Orca bot fetches a whole history.
const DefaultDownloadInterval = 2 * time.Second

// MediaRef identifies the message a media item belongs to. A media retry (asking the
// phone to upload expired media again) needs all of it.
type MediaRef struct {
	Chat   types.JID
	Sender types.JID
	ID     types.MessageID
	FromMe bool
}

// MediaDownloader downloads and decrypts the media of a message.
type MediaDownloader interface {
	DownloadMedia(ctx context.Context, ref MediaRef, msg *waE2E.Message) ([]byte, error)
}

// Media downloads media items of served groups into Dir and records them in the store.
// Downloads are serialized and spaced by Interval.
type Media struct {
	Store *store.Store
	DL    MediaDownloader
	// Dir is state_dir/media. Files go to Dir/<chat>/<id>.<ext>.
	Dir string
	// MaxBytes is the largest file downloaded.
	MaxBytes int64
	// Stickers also records and downloads stickers.
	Stickers bool
	// Interval is the minimum time between two downloads.
	Interval time.Duration
	Log      *slog.Logger
	// ImportRoot is the only directory Import copies from. Empty disables imports.
	ImportRoot string
	// OnQueued is called when an item is queued for processing (wakes the worker).
	OnQueued func()

	gate sync.Mutex
	last time.Time
}

// part is the media of a message as WhatsApp announces it.
type part struct {
	kind, mime, fileName, caption string
	size                          int64
	thumbnail                     []byte
	sha256                        []byte
	// animated and lottie describe stickers.
	animated, lottie bool
	// audio is the sound of an audio sticker, a second file inside the sticker.
	audio *waE2E.AudioMessage
}

// mediaPart returns the media of msg, or false when it has none.
func mediaPart(msg *waE2E.Message) (part, bool) {
	msg = unwrap(msg)
	switch {
	case msg.GetImageMessage() != nil:
		m := msg.GetImageMessage()
		return part{kind: KindImage, mime: m.GetMimetype(), caption: m.GetCaption(), size: fileSize(m.GetFileLength()),
			thumbnail: m.GetJPEGThumbnail(), sha256: m.GetFileSHA256()}, true
	case videoOf(msg) != nil:
		m := videoOf(msg)
		return part{kind: KindVideo, mime: m.GetMimetype(), caption: m.GetCaption(), size: fileSize(m.GetFileLength()),
			thumbnail: m.GetJPEGThumbnail(), sha256: m.GetFileSHA256()}, true
	case msg.GetAudioMessage() != nil:
		m := msg.GetAudioMessage()
		return part{kind: KindAudio, mime: m.GetMimetype(), size: fileSize(m.GetFileLength()), sha256: m.GetFileSHA256()}, true
	case msg.GetDocumentMessage() != nil:
		m := msg.GetDocumentMessage()
		return part{kind: KindDocument, mime: m.GetMimetype(), fileName: m.GetFileName(), caption: m.GetCaption(),
			size: fileSize(m.GetFileLength()), thumbnail: m.GetJPEGThumbnail(), sha256: m.GetFileSHA256()}, true
	case msg.GetDocumentWithCaptionMessage().GetMessage().GetDocumentMessage() != nil:
		return mediaPart(msg.GetDocumentWithCaptionMessage().GetMessage())
	case msg.GetStickerMessage() != nil:
		m := msg.GetStickerMessage()
		return part{kind: KindSticker, mime: m.GetMimetype(), size: fileSize(m.GetFileLength()), sha256: m.GetFileSHA256(),
			animated: m.GetIsAnimated(), lottie: m.GetIsLottie() || isLottieMime(m.GetMimetype()),
			audio: m.GetAudioMessage()}, true
	}
	return part{}, false
}

// videoOf returns the video of msg: a regular video (GIFs included, they are videos
// with GifPlayback set) or a video note (PTV), or nil.
func videoOf(msg *waE2E.Message) *waE2E.VideoMessage {
	if v := msg.GetVideoMessage(); v != nil {
		return v
	}
	return msg.GetPtvMessage()
}

// fileSize converts a protobuf file length to int64, clamping at
// math.MaxInt64 so the conversion cannot overflow (gosec G115).
func fileSize(v uint64) int64 {
	if v > math.MaxInt64 {
		return math.MaxInt64
	}
	return int64(v)
}

// ErrLottieSticker is the error recorded for Lottie (vector animation) stickers,
// which zap-bridge cannot render.
const ErrLottieSticker = "unsupported lottie sticker"

// isLottieMime reports a Lottie sticker MIME type. WhatsApp sends them as
// application/was (a zipped Lottie JSON); application/json+lottie is the other name.
func isLottieMime(m string) bool {
	base, _, _ := mime.ParseMediaType(m)
	return base == "application/was" || strings.Contains(base, "lottie")
}

// needsProcessing is the processing state a freshly downloaded item starts in: audio
// and video are queued for transcripts and frames, animated stickers for frames and
// audio stickers for the transcript of their sound.
func needsProcessing(item store.Media) string {
	if item.Kind == KindAudio || item.Kind == KindVideo ||
		item.Kind == KindSticker && (item.Animated || fileExists(stickerAudioPath(item.Path))) {
		return store.ProcQueued
	}
	return store.ProcNone
}

// animatedWebP reports whether data starts like an animated WebP: a VP8X chunk with
// the animation flag.
func animatedWebP(head []byte) bool {
	return len(head) >= 21 && string(head[0:4]) == "RIFF" && string(head[8:12]) == "WEBP" &&
		string(head[12:16]) == "VP8X" && head[20]&0x02 != 0
}

// fileAnimated reads the head of a downloaded sticker to tell whether it is animated;
// the message's IsAnimated flag is not always set.
func fileAnimated(path string) (bool, error) {
	f, err := os.Open(path) //nolint:gosec // a file this process wrote under the media dir
	if err != nil {
		return false, err
	}
	defer func() { _ = f.Close() }()
	head := make([]byte, 21)
	n, err := io.ReadFull(f, head)
	if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, io.EOF) {
		return false, err
	}
	return animatedWebP(head[:n]), nil
}

// Record stores a media item for msg if it carries media worth keeping. It returns the
// stored item (the existing one when it was already recorded) and false when msg has no
// media, or only a sticker and stickers are off.
func (m *Media) Record(ctx context.Context, ref MediaRef, ts time.Time, msg *waE2E.Message) (store.Media, bool, error) {
	p, ok := mediaPart(msg)
	if !ok || (p.kind == KindSticker && !m.Stickers) {
		return store.Media{}, false, nil
	}
	raw, err := proto.Marshal(msg)
	if err != nil {
		return store.Media{}, false, err
	}
	item := store.Media{
		Chat: normalize(ref.Chat).String(), ID: ref.ID, Sender: ref.Sender.ToNonAD().String(),
		Timestamp: ts.UTC(), Kind: p.kind, Mime: p.mime, FileName: p.fileName, Caption: p.caption,
		Size: p.size, Status: store.MediaPending, Raw: raw, Animated: p.animated,
	}
	if len(p.sha256) > 0 {
		item.FileSHA256 = hex.EncodeToString(p.sha256)
	}
	if _, err := m.Store.AddMedia(ctx, item); err != nil {
		return store.Media{}, false, err
	}
	item, err = m.Store.GetMedia(ctx, item.Chat, item.ID)
	return item, err == nil, err
}

// Download fetches a recorded item unless it is already downloaded, and returns the
// item as stored afterwards. Failed and expired items are tried again. msg replaces the stored message when given
// (a fresh copy from the caller may carry a newer download path).
func (m *Media) Download(ctx context.Context, ref MediaRef, msg *waE2E.Message) (store.Media, error) {
	chat, id := normalize(ref.Chat).String(), ref.ID
	if p, _ := mediaPart(msg); p.kind == KindSticker && p.lottie {
		// Nothing here can render a Lottie animation: record it without waiting for
		// the download gate, and never download it.
		item, err := m.Store.GetMedia(ctx, chat, id)
		if err != nil || item.Status == store.MediaDownloaded {
			return item, err
		}
		return m.finish(ctx, item, store.MediaFailed, ErrLottieSticker, "", nil)
	}
	if err := m.wait(ctx); err != nil {
		return store.Media{}, err
	}
	defer m.done()

	// Re-read under the gate: another caller may have finished this item meanwhile.
	item, err := m.Store.GetMedia(ctx, chat, id)
	if err != nil {
		return store.Media{}, err
	}
	if item.Status == store.MediaDownloaded {
		return item, nil
	}
	storedRaw := item.Raw
	if msg == nil {
		if len(item.Raw) == 0 {
			return item, ErrNoStoredMessage
		}
		msg = &waE2E.Message{}
		if err := proto.Unmarshal(item.Raw, msg); err != nil {
			return m.finish(ctx, item, store.MediaFailed, "stored message unreadable: "+err.Error(), "", nil)
		}
	} else if raw, err := proto.Marshal(msg); err == nil {
		item.Raw = raw
	}
	announced, _ := mediaPart(msg)
	if announced.kind == KindSticker && announced.lottie {
		// A stored Lottie message (a restart between recording and finishing it).
		return m.finish(ctx, item, store.MediaFailed, ErrLottieSticker, "", nil)
	}
	if m.MaxBytes > 0 && item.Size > m.MaxBytes {
		return m.finish(ctx, item, store.MediaFailed,
			fmt.Sprintf("too large: %d MB, media_max_mb is %d", item.Size>>20, m.MaxBytes>>20), "", item.Raw)
	}

	data, err := m.DL.DownloadMedia(ctx, ref, msg)
	m.last = time.Now()
	switch {
	case errors.Is(err, ErrMediaExpired):
		path := m.saveThumbnail(chat, id, msg, storedRaw, item)
		m.Log.Info("media expired", "chat", chat, "id", id, "thumbnail", path != "")
		// Keep the message: POST /media/retry can try again later.
		return m.finish(ctx, item, store.MediaExpired, "expired on WhatsApp's servers: "+err.Error(), path, item.Raw)
	case err != nil:
		if ctx.Err() != nil {
			return item, ctx.Err()
		}
		m.Log.Warn("media download failed", "chat", chat, "id", id, "err", err)
		return m.finish(ctx, item, store.MediaFailed, err.Error(), "", item.Raw)
	case m.MaxBytes > 0 && int64(len(data)) > m.MaxBytes:
		return m.finish(ctx, item, store.MediaFailed,
			fmt.Sprintf("too large: %d MB, media_max_mb is %d", len(data)>>20, m.MaxBytes>>20), "", item.Raw)
	}
	sum := sha256.Sum256(data)
	if len(announced.sha256) > 0 && !bytes.Equal(announced.sha256, sum[:]) {
		return m.finish(ctx, item, store.MediaFailed, "file hash does not match the announced fileSHA256", "", item.Raw)
	}
	item.FileSHA256 = hex.EncodeToString(sum[:])
	path, err := m.write(chat, id, extension(item.Mime, item.FileName), data)
	if err != nil {
		return m.finish(ctx, item, store.MediaFailed, "save file: "+err.Error(), "", item.Raw)
	}
	m.Log.Info("media downloaded", "chat", chat, "id", id, "kind", item.Kind, "bytes", len(data))
	if announced.audio != nil {
		m.saveStickerAudio(ctx, ref, chat, id, announced.audio)
	}
	return m.finish(ctx, item, store.MediaDownloaded, "", path, nil)
}

// stickerAudioPath is where the sound of the audio sticker whose file is path is
// saved: <path without extension>.audio. ffmpeg probes its format.
func stickerAudioPath(path string) string {
	return strings.TrimSuffix(path, filepath.Ext(path)) + ".audio"
}

// saveStickerAudio downloads the sound of an audio sticker next to the sticker, for
// the processor to transcribe. It runs under the download gate and is paced like any
// download. A failure is logged and leaves the sticker as it is, without a transcript.
func (m *Media) saveStickerAudio(ctx context.Context, ref MediaRef, chat, id string, audio *waE2E.AudioMessage) {
	if m.MaxBytes > 0 && fileSize(audio.GetFileLength()) > m.MaxBytes {
		m.Log.Info("sticker audio skipped: too large", "chat", chat, "id", id)
		return
	}
	if d := time.Until(m.last.Add(m.Interval)); d > 0 {
		select {
		case <-time.After(d):
		case <-ctx.Done():
			return
		}
	}
	data, err := m.DL.DownloadMedia(ctx, ref, &waE2E.Message{AudioMessage: audio})
	m.last = time.Now()
	switch {
	case err != nil:
		m.Log.Warn("sticker audio download failed", "chat", chat, "id", id, "err", err)
		return
	case m.MaxBytes > 0 && int64(len(data)) > m.MaxBytes:
		m.Log.Info("sticker audio skipped: too large", "chat", chat, "id", id)
		return
	}
	if want := audio.GetFileSHA256(); len(want) > 0 {
		if sum := sha256.Sum256(data); !bytes.Equal(want, sum[:]) {
			m.Log.Warn("sticker audio skipped: hash mismatch", "chat", chat, "id", id)
			return
		}
	}
	if _, err := m.write(chat, id, "audio", data); err != nil {
		m.Log.Warn("save sticker audio", "chat", chat, "id", id, "err", err)
		return
	}
	m.Log.Info("sticker audio downloaded", "chat", chat, "id", id, "bytes", len(data))
}

// fileExists reports whether path is an existing regular file.
func fileExists(path string) bool {
	fi, err := os.Stat(path) //nolint:gosec // paths this process builds under the media dir
	return err == nil && fi.Mode().IsRegular()
}

// finish records the outcome. raw is kept only for failures worth retrying. For a
// download, item.FileSHA256 must be the hash computed from the file.
func (m *Media) finish(ctx context.Context, item store.Media, status, errMsg, path string, raw []byte) (store.Media, error) {
	proc, procErr := store.ProcNone, ""
	if status == store.MediaDownloaded {
		if item.Kind == KindSticker {
			m.checkAnimated(ctx, &item, path)
		}
		item.Path = path
		proc = needsProcessing(item)
		if item.Kind == KindSticker && item.Animated {
			// Refuse oversized animations here, so they are never queued or decoded.
			if _, err := checkStickerFile(path); err != nil {
				proc, procErr = store.ProcFailed, err.Error()
				m.Log.Warn("animated sticker refused", "chat", item.Chat, "id", item.ID, "err", err)
			}
		}
	}
	if err := m.Store.SetMediaDownload(ctx, item.Chat, item.ID, status, errMsg, path, proc, raw); err != nil {
		return item, err
	}
	if procErr != "" {
		if err := m.Store.SetProcessing(ctx, item.Chat, item.ID, proc, procErr); err != nil {
			return item, err
		}
	}
	if status == store.MediaDownloaded {
		inherited, err := m.Store.SetVerifiedHash(ctx, item.Chat, item.ID, item.FileSHA256)
		if err != nil {
			return item, err
		}
		if inherited {
			m.Log.Info("description inherited by file hash", "chat", item.Chat, "id", item.ID)
		}
	}
	if proc == store.ProcQueued && m.OnQueued != nil {
		m.OnQueued()
	}
	return m.Store.GetMedia(ctx, item.Chat, item.ID)
}

// checkAnimated corrects item.Animated from the sticker file at path.
func (m *Media) checkAnimated(ctx context.Context, item *store.Media, path string) {
	animated, err := fileAnimated(path)
	if err != nil {
		m.Log.Warn("read sticker header", "chat", item.Chat, "id", item.ID, "err", err)
		return
	}
	if animated == item.Animated {
		return
	}
	if err := m.Store.SetAnimated(ctx, item.Chat, item.ID, animated); err != nil {
		m.Log.Warn("set sticker animated", "chat", item.Chat, "id", item.ID, "err", err)
		return
	}
	item.Animated = animated
}

// wait takes the download gate and sleeps until Interval has passed since the last download.
func (m *Media) wait(ctx context.Context) error {
	m.gate.Lock()
	if d := time.Until(m.last.Add(m.Interval)); d > 0 {
		select {
		case <-time.After(d):
		case <-ctx.Done():
			m.gate.Unlock()
			return ctx.Err()
		}
	}
	return nil
}

func (m *Media) done() { m.gate.Unlock() }

// ResumePending downloads the items left pending by a restart, oldest first.
func (m *Media) ResumePending(ctx context.Context) {
	items, err := m.Store.PendingMedia(ctx)
	if err != nil {
		m.Log.Error("list pending media", "err", err)
		return
	}
	if len(items) > 0 {
		m.Log.Info("resuming pending media downloads", "count", len(items))
	}
	for _, it := range items {
		ref, err := refOf(it)
		if err != nil {
			continue
		}
		if _, err := m.Download(ctx, ref, nil); err != nil && ctx.Err() != nil {
			return
		}
	}
}

func refOf(it store.Media) (MediaRef, error) {
	chat, err := types.ParseJID(it.Chat)
	if err != nil {
		return MediaRef{}, err
	}
	sender, _ := types.ParseJID(it.Sender)
	return MediaRef{Chat: chat, Sender: sender, ID: it.ID}, nil
}

// write saves data as Dir/<chat>/<id>.<ext> with mode 0600, in directories with mode 0700.
func (m *Media) write(chat, id, ext string, data []byte) (string, error) {
	dir, err := m.chatDir(chat)
	if err != nil {
		return "", err
	}
	path := filepath.Join(dir, safeName(id)+"."+ext)
	tmp, err := os.CreateTemp(dir, ".download-*")
	if err != nil {
		return "", err
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return "", err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return "", err
	}
	if err := tmp.Close(); err != nil {
		return "", err
	}
	return path, os.Rename(tmp.Name(), path)
}

// chatDir creates (mode 0700) and returns Dir/<chat>.
func (m *Media) chatDir(chat string) (string, error) {
	dir := filepath.Join(m.Dir, safeName(chat))
	for _, d := range []string{m.Dir, dir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return "", err
		}
		if err := os.Chmod(d, 0o700); err != nil { //nolint:gosec // 0700: directories need the execute bit
			return "", err
		}
	}
	return dir, nil
}

var unsafeChars = regexp.MustCompile(`[^A-Za-z0-9@._-]`)

// safeName turns a JID or message ID into a single path element.
func safeName(s string) string {
	s = unsafeChars.ReplaceAllString(s, "_")
	if s == "" || strings.Trim(s, ".") == "" {
		return "_"
	}
	return strings.TrimLeft(s, ".")
}

var knownExt = map[string]string{
	"image/jpeg": "jpg", "image/png": "png", "image/webp": "webp", "image/gif": "gif",
	"video/mp4": "mp4", "video/3gpp": "3gp", "video/quicktime": "mov",
	"audio/ogg": "ogg", "audio/mpeg": "mp3", "audio/mp4": "m4a", "audio/aac": "aac", "audio/amr": "amr",
	"application/pdf": "pdf",
}

var extPattern = regexp.MustCompile(`^[a-z0-9]{1,8}$`)

// extension picks the file extension: the document's own one when it looks sane,
// otherwise one for the MIME type, otherwise "bin".
func extension(mimeType, fileName string) string {
	if e := strings.ToLower(strings.TrimPrefix(filepath.Ext(fileName), ".")); extPattern.MatchString(e) {
		return e
	}
	base, _, _ := mime.ParseMediaType(mimeType)
	if e, ok := knownExt[base]; ok {
		return e
	}
	if exts, _ := mime.ExtensionsByType(base); len(exts) > 0 {
		if e := strings.TrimPrefix(exts[0], "."); extPattern.MatchString(e) {
			return e
		}
	}
	return "bin"
}

// thumbnailOf returns the JPEG thumbnail embedded in a message (images, videos and
// documents may carry one), or nil.
func thumbnailOf(msg *waE2E.Message) []byte {
	if msg == nil {
		return nil
	}
	p, _ := mediaPart(msg)
	return p.thumbnail
}

// saveThumbnail writes the thumbnail of msg, or failing that of the previously stored
// message, as Dir/<chat>/<id>.thumb.jpg and returns its path. Without either it keeps
// a thumbnail file saved earlier. It returns "" when there is none.
func (m *Media) saveThumbnail(chat, id string, msg *waE2E.Message, storedRaw []byte, item store.Media) string {
	thumb := thumbnailOf(msg)
	if len(thumb) == 0 && len(storedRaw) > 0 {
		old := &waE2E.Message{}
		if proto.Unmarshal(storedRaw, old) == nil {
			thumb = thumbnailOf(old)
		}
	}
	if len(thumb) == 0 {
		if item.Status == store.MediaExpired && item.Path != "" {
			if _, err := os.Stat(item.Path); err == nil {
				return item.Path
			}
		}
		return ""
	}
	path, err := m.write(chat, id, "thumb.jpg", thumb)
	if err != nil {
		m.Log.Warn("save thumbnail", "chat", chat, "id", id, "err", err)
		return ""
	}
	return path
}

// RepairThumbnails gives expired items without a file the thumbnail of their stored
// message, when it has one. It runs at startup and needs no connection.
func (m *Media) RepairThumbnails(ctx context.Context) {
	items, err := m.Store.ExpiredWithoutFile(ctx)
	if err != nil {
		m.Log.Error("list expired media", "err", err)
		return
	}
	fixed := 0
	for _, it := range items {
		msg := &waE2E.Message{}
		if proto.Unmarshal(it.Raw, msg) != nil || len(thumbnailOf(msg)) == 0 {
			continue
		}
		m.gate.Lock()
		path := m.saveThumbnail(it.Chat, it.ID, msg, nil, it)
		if path != "" {
			if err := m.Store.SetMediaPath(ctx, it.Chat, it.ID, path); err != nil {
				m.Log.Warn("set thumbnail path", "chat", it.Chat, "id", it.ID, "err", err)
			} else {
				fixed++
			}
		}
		m.gate.Unlock()
	}
	if len(items) > 0 {
		m.Log.Info("thumbnail repair", "expired_without_file", len(items), "fixed", fixed)
	}
}

// Refresh replaces the stored message of an item that is not downloaded and, when
// the item is expired, saves the new message's thumbnail, all without contacting
// WhatsApp. POST /media/fetch uses it with skip_download.
func (m *Media) Refresh(ctx context.Context, item store.Media, msg *waE2E.Message) (store.Media, error) {
	m.gate.Lock()
	defer m.gate.Unlock()
	cur, err := m.Store.GetMedia(ctx, item.Chat, item.ID)
	if err != nil || cur.Status == store.MediaDownloaded {
		return cur, err
	}
	raw, err := proto.Marshal(msg)
	if err != nil {
		return cur, err
	}
	if err := m.Store.SetMediaRaw(ctx, cur.Chat, cur.ID, raw); err != nil {
		return cur, err
	}
	if cur.Status == store.MediaExpired {
		if path := m.saveThumbnail(cur.Chat, cur.ID, msg, cur.Raw, cur); path != "" && path != cur.Path {
			if err := m.Store.SetMediaPath(ctx, cur.Chat, cur.ID, path); err != nil {
				return cur, err
			}
		}
	}
	return m.Store.GetMedia(ctx, cur.Chat, cur.ID)
}
