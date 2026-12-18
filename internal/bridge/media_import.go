package bridge

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"mime"
	"os"
	"path/filepath"
	"strings"

	"github.com/v1cferr/zap-bridge/internal/store"
)

// Import errors. The HTTP handler maps them to status codes.
var (
	ErrImportDisabled   = errors.New("import is disabled (import_root is empty)")
	ErrImportOutside    = errors.New("path is outside import_root")
	ErrImportNotFile    = errors.New("path is not a regular file")
	ErrImportTooLarge   = errors.New("file is larger than media_max_mb")
	ErrImportBadRequest = errors.New("bad import request")
)

// Import copies a media file the owner already has (for example from another
// client's cache) into the media store as downloaded, so it is processed and can be
// described like any other item. src must resolve, symlinks included, to a regular
// file under ImportRoot. An item that is already downloaded is left alone.
func (m *Media) Import(ctx context.Context, item store.Media, src string) (store.Media, error) {
	if m.ImportRoot == "" {
		return store.Media{}, ErrImportDisabled
	}
	resolved, err := m.checkImportPath(src)
	if err != nil {
		return store.Media{}, err
	}
	f, err := os.Open(resolved) //nolint:gosec // checkImportPath confined it to ImportRoot
	if err != nil {
		return store.Media{}, err
	}
	defer func() { _ = f.Close() }()
	fi, err := f.Stat()
	if err != nil {
		return store.Media{}, err
	}
	if !fi.Mode().IsRegular() {
		return store.Media{}, ErrImportNotFile
	}
	if m.MaxBytes > 0 && fi.Size() > m.MaxBytes {
		return store.Media{}, fmt.Errorf("%w: %d MB", ErrImportTooLarge, fi.Size()>>20)
	}

	ext := extension(item.Mime, item.FileName)
	if ext == "bin" {
		ext = extension("", resolved)
	}
	if item.Mime == "" {
		item.Mime, _, _ = mime.ParseMediaType(mime.TypeByExtension("." + ext))
	}
	item.Size = fi.Size()
	item.Status = store.MediaPending

	m.gate.Lock()
	defer m.gate.Unlock()
	if _, err := m.Store.AddMedia(ctx, item); err != nil {
		return store.Media{}, err
	}
	stored, err := m.Store.GetMedia(ctx, item.Chat, item.ID)
	if err != nil || stored.Status == store.MediaDownloaded {
		return stored, err
	}
	h := sha256.New()
	path, err := m.writeFrom(item.Chat, item.ID, ext, io.TeeReader(f, h))
	if err != nil {
		return store.Media{}, err
	}
	stored.FileSHA256 = hex.EncodeToString(h.Sum(nil))
	m.Log.Info("media imported", "chat", item.Chat, "id", item.ID, "kind", stored.Kind, "bytes", fi.Size())
	return m.finish(ctx, stored, store.MediaDownloaded, "", path, stored.Raw)
}

// checkImportPath makes sure src lies under ImportRoot, both as written and after
// resolving symlinks, and returns the resolved path.
func (m *Media) checkImportPath(src string) (string, error) {
	if !filepath.IsAbs(src) {
		return "", fmt.Errorf("%w: path must be absolute", ErrImportBadRequest)
	}
	root, err := filepath.Abs(m.ImportRoot)
	if err != nil {
		return "", err
	}
	realRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return "", fmt.Errorf("import_root: %w", err)
	}
	src = filepath.Clean(src)
	if !within(root, src) && !within(realRoot, src) {
		return "", ErrImportOutside
	}
	resolved, err := filepath.EvalSymlinks(src)
	if err != nil {
		return "", err
	}
	if !within(realRoot, resolved) {
		return "", ErrImportOutside
	}
	return resolved, nil
}

func within(root, path string) bool {
	rel, err := filepath.Rel(root, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}

// writeFrom is write for a stream.
func (m *Media) writeFrom(chat, id, ext string, r io.Reader) (string, error) {
	dir, err := m.chatDir(chat)
	if err != nil {
		return "", err
	}
	path := filepath.Join(dir, safeName(id)+"."+ext)
	tmp, err := os.CreateTemp(dir, ".import-*")
	if err != nil {
		return "", err
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return "", err
	}
	if _, err := io.Copy(tmp, r); err != nil {
		_ = tmp.Close()
		return "", err
	}
	if err := tmp.Close(); err != nil {
		return "", err
	}
	return path, os.Rename(tmp.Name(), path)
}
