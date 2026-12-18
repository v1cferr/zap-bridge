package bridge

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/v1cferr/zap-bridge/internal/store"
)

// processRetryDelay is how long the worker waits after a database error.
const processRetryDelay = 30 * time.Second

// Exec runs an external program and returns its combined output. The processor runs
// ffmpeg, ffprobe and whisper-cli only through it, so tests can fake them.
type Exec interface {
	Run(ctx context.Context, name string, args ...string) ([]byte, error)
}

// OSExec runs programs found on PATH.
type OSExec struct{}

// Run implements Exec.
func (OSExec) Run(ctx context.Context, name string, args ...string) ([]byte, error) {
	return exec.CommandContext(ctx, name, args...).CombinedOutput() //nolint:gosec // name and args come from operator config
}

// Processor pre-processes downloaded media in the background, one item at a time:
// audio gets a whisper.cpp transcript, video gets evenly spaced frames plus a
// transcript of its audio, an animated sticker gets StickerFrames PNG frames. The media table is the queue (processing = queued), so
// the work survives restarts.
type Processor struct {
	Store *store.Store
	Exec  Exec
	// WhisperModel is the ggml model path. Empty skips transcripts.
	WhisperModel string
	// Language is the whisper language code.
	Language string
	// Frames is how many frames are extracted from a video.
	Frames int
	Log    *slog.Logger

	// Program names; empty means ffmpeg, ffprobe and whisper-cli.
	FFmpeg, FFprobe, Whisper string

	// extractSticker replaces extractStickerFrames in tests.
	extractSticker func(ctx context.Context, path string, n int) ([]string, error)

	kick chan struct{}
}

// Kick wakes the worker after an item was queued. It never blocks.
func (p *Processor) Kick() {
	select {
	case p.kickChan() <- struct{}{}:
	default:
	}
}

func (p *Processor) kickChan() chan struct{} {
	if p.kick == nil {
		p.kick = make(chan struct{}, 1)
	}
	return p.kick
}

// Init creates the wake-up channel; call it before Kick and Run are used concurrently.
func (p *Processor) Init() { p.kickChan() }

// Run processes queued items until ctx ends. Items left running by a restart are
// queued again first.
func (p *Processor) Run(ctx context.Context) {
	if err := p.Store.RequeueInterrupted(ctx); err != nil {
		p.Log.Error("requeue media processing", "err", err)
	}
	for {
		did, err := p.ProcessNext(ctx)
		if err != nil && ctx.Err() == nil {
			p.Log.Error("media processing", "err", err)
		}
		if did && err == nil {
			continue
		}
		// After an error, try again a little later rather than only on the next kick.
		var retry <-chan time.Time
		if err != nil {
			retry = time.After(processRetryDelay)
		}
		select {
		case <-ctx.Done():
			return
		case <-p.kickChan():
		case <-retry:
		}
	}
}

// ProcessNext processes the oldest queued item. It reports false when none is queued.
func (p *Processor) ProcessNext(ctx context.Context) (bool, error) {
	item, err := p.Store.NextQueued(ctx)
	if errors.Is(err, store.ErrMediaNotFound) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	if err := p.Store.SetProcessing(ctx, item.Chat, item.ID, store.ProcRunning, ""); err != nil {
		return true, err
	}
	r := p.process(ctx, item)
	if ctx.Err() != nil {
		// Shutting down: leave it running, so the next start queues it again.
		return true, ctx.Err()
	}
	if r.state == store.ProcFailed {
		p.Log.Warn("media processing failed", "chat", item.Chat, "id", item.ID, "err", r.err)
	} else {
		p.Log.Info("media processed", "chat", item.Chat, "id", item.ID, "state", r.state, "frames", len(r.frames))
	}
	return true, p.Store.FinishProcessing(ctx, item.Chat, item.ID, r.state, r.err, r.transcript, r.frames)
}

type result struct {
	state, err, transcript string
	frames                 []string
}

func (p *Processor) process(ctx context.Context, item store.Media) result {
	switch item.Kind {
	case KindAudio:
		if why := p.noWhisper(); why != "" {
			return result{state: store.ProcSkipped, err: why}
		}
		text, err := p.transcribe(ctx, item.Path)
		if err != nil {
			return result{state: store.ProcFailed, err: err.Error()}
		}
		return result{state: store.ProcDone, transcript: text}
	case KindVideo:
		frames, err := p.extractFrames(ctx, item.Path)
		if err != nil {
			return result{state: store.ProcFailed, err: err.Error()}
		}
		r := result{state: store.ProcDone, frames: frames}
		if why := p.noWhisper(); why != "" {
			r.err = "transcript skipped: " + why
		} else if text, err := p.transcribe(ctx, item.Path); err != nil {
			// Many videos have no audio track; the frames still stand.
			r.err = "transcript failed: " + err.Error()
		} else {
			r.transcript = text
		}
		return r
	case KindSticker:
		return p.processSticker(ctx, item)
	}
	return result{state: store.ProcNone}
}

// processSticker extracts the frames of an animated sticker and transcribes the sound
// of an audio sticker. A failed frame extraction fails the item; a missing or failed
// transcript is only noted.
func (p *Processor) processSticker(ctx context.Context, item store.Media) result {
	audio := stickerAudioPath(item.Path)
	hasAudio := fileExists(audio)
	if !item.Animated && !hasAudio {
		return result{state: store.ProcNone}
	}
	r := result{state: store.ProcDone}
	var notes []string
	if item.Animated {
		frames, err := p.stickerFrames(ctx, item.Path)
		if err != nil {
			r.state = store.ProcFailed
			notes = append(notes, err.Error())
		} else {
			r.frames = frames
		}
	}
	if hasAudio {
		if why := p.noWhisper(); why != "" {
			notes = append(notes, "transcript skipped: "+why)
		} else if text, err := p.transcribe(ctx, audio); err != nil {
			notes = append(notes, "transcript failed: "+err.Error())
		} else {
			r.transcript = text
		}
	}
	r.err = strings.Join(notes, "; ")
	return r
}

// stickerFrames extracts the frames of an animated sticker within stickerTimeout. A
// panic in the decoder becomes an error: the item is then marked failed instead of
// crashing the bridge, which would leave it running and requeue it at every restart.
func (p *Processor) stickerFrames(ctx context.Context, path string) (frames []string, err error) {
	extract := p.extractSticker
	if extract == nil {
		extract = extractStickerFrames
	}
	ctx, cancel := context.WithTimeout(ctx, stickerTimeout)
	defer cancel()
	defer func() {
		if r := recover(); r != nil {
			frames, err = nil, fmt.Errorf("sticker decoder panic: %v", r)
		}
	}()
	return extract(ctx, path, StickerFrames)
}

func (p *Processor) noWhisper() string {
	if p.WhisperModel == "" {
		return "no whisper_model configured"
	}
	if _, err := os.Stat(p.WhisperModel); err != nil {
		return "whisper_model not readable: " + err.Error()
	}
	return ""
}

// transcribe converts the audio of path to 16 kHz mono WAV with ffmpeg and runs
// whisper-cli on it.
func (p *Processor) transcribe(ctx context.Context, path string) (string, error) {
	tmp, err := os.MkdirTemp("", "zap-bridge-whisper-*")
	if err != nil {
		return "", err
	}
	defer func() { _ = os.RemoveAll(tmp) }()
	wav := filepath.Join(tmp, "audio.wav")
	if out, err := p.Exec.Run(ctx, or(p.FFmpeg, "ffmpeg"), "-nostdin", "-hide_banner", "-loglevel", "error", "-y",
		"-i", path, "-vn", "-ar", "16000", "-ac", "1", "-c:a", "pcm_s16le", wav); err != nil {
		return "", toolError("ffmpeg", err, out)
	}
	base := filepath.Join(tmp, "transcript")
	if out, err := p.Exec.Run(ctx, or(p.Whisper, "whisper-cli"), "-m", p.WhisperModel, "-l", or(p.Language, "pt"),
		"-np", "-nt", "-otxt", "-of", base, "-f", wav); err != nil {
		return "", toolError("whisper-cli", err, out)
	}
	text, err := os.ReadFile(base + ".txt") //nolint:gosec // base is inside our own temp dir
	if err != nil {
		return "", fmt.Errorf("whisper-cli wrote no transcript: %w", err)
	}
	return strings.TrimSpace(string(text)), nil
}

// extractFrames saves Frames evenly spaced JPEG frames of the video at path into
// <path without extension>.frames/, mode 0600 in a 0700 directory.
func (p *Processor) extractFrames(ctx context.Context, path string) ([]string, error) {
	out, err := p.Exec.Run(ctx, or(p.FFprobe, "ffprobe"), "-v", "error", "-show_entries", "format=duration",
		"-of", "default=noprint_wrappers=1:nokey=1", path)
	if err != nil {
		return nil, toolError("ffprobe", err, out)
	}
	duration, err := strconv.ParseFloat(strings.TrimSpace(string(out)), 64)
	if err != nil || duration <= 0 {
		return nil, fmt.Errorf("ffprobe: no duration in %q", strings.TrimSpace(string(out)))
	}
	dir := strings.TrimSuffix(path, filepath.Ext(path)) + ".frames"
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	if err := os.Chmod(dir, 0o700); err != nil { //nolint:gosec // 0700: directories need the execute bit
		return nil, err
	}
	n := max(p.Frames, 1)
	var frames []string
	for i := range n {
		at := duration * (float64(i) + 0.5) / float64(n)
		frame := filepath.Join(dir, fmt.Sprintf("%d.jpg", i))
		if out, err := p.Exec.Run(ctx, or(p.FFmpeg, "ffmpeg"), "-nostdin", "-hide_banner", "-loglevel", "error", "-y",
			"-ss", strconv.FormatFloat(at, 'f', 3, 64), "-i", path, "-frames:v", "1", "-q:v", "3", frame); err != nil {
			return nil, toolError("ffmpeg", err, out)
		}
		if err := os.Chmod(frame, 0o600); err != nil {
			return nil, err
		}
		frames = append(frames, frame)
	}
	return frames, nil
}

func toolError(name string, err error, out []byte) error {
	msg := strings.TrimSpace(string(out))
	if len(msg) > 400 {
		msg = msg[len(msg)-400:]
	}
	if msg == "" {
		return fmt.Errorf("%s: %w", name, err)
	}
	return fmt.Errorf("%s: %w: %s", name, err, msg)
}

func or(s, def string) string {
	if s == "" {
		return def
	}
	return s
}
