package bridge

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/v1cferr/zap-bridge/internal/store"
)

// fakeExec plays ffmpeg, ffprobe and whisper-cli: it writes the files they would.
type fakeExec struct {
	mu    sync.Mutex
	calls []string
	fail  map[string]bool // program name -> fail
}

func (f *fakeExec) Run(_ context.Context, name string, args ...string) ([]byte, error) {
	f.mu.Lock()
	f.calls = append(f.calls, name)
	fail := f.fail[name]
	f.mu.Unlock()
	if fail {
		return []byte(name + " exploded"), errors.New("exit status 1")
	}
	switch name {
	case "ffprobe":
		return []byte("12.5\n"), nil
	case "ffmpeg":
		return nil, os.WriteFile(args[len(args)-1], []byte("out"), 0o600)
	case "whisper-cli":
		i := slices.Index(args, "-of")
		return nil, os.WriteFile(args[i+1]+".txt", []byte("  bom dia a todos \n"), 0o600)
	}
	return nil, errors.New("unexpected program " + name)
}

func newProcessor(t *testing.T, model bool) (*Processor, *store.Store, *fakeExec, string) {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "messages.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	ex := &fakeExec{fail: map[string]bool{}}
	p := &Processor{Store: st, Exec: ex, Language: "pt", Frames: 4, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	if model {
		p.WhisperModel = filepath.Join(dir, "ggml-small.bin")
		if err := os.WriteFile(p.WhisperModel, []byte("model"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return p, st, ex, dir
}

func queue(t *testing.T, st *store.Store, dir, id, kind, ext string) string {
	t.Helper()
	path := filepath.Join(dir, id+"."+ext)
	if err := os.WriteFile(path, []byte("media"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := st.AddMedia(context.Background(), store.Media{Chat: "g@g.us", ID: id, Timestamp: time.Unix(1_700_000_000, 0), Kind: kind}); err != nil {
		t.Fatal(err)
	}
	if err := st.SetMediaDownload(context.Background(), "g@g.us", id, store.MediaDownloaded, "", path, store.ProcQueued, nil); err != nil {
		t.Fatal(err)
	}
	return path
}

func processAll(t *testing.T, p *Processor) {
	t.Helper()
	for {
		did, err := p.ProcessNext(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if !did {
			return
		}
	}
}

func get(t *testing.T, st *store.Store, id string) store.Media {
	t.Helper()
	m, err := st.GetMedia(context.Background(), "g@g.us", id)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func TestProcessAudio(t *testing.T) {
	p, st, ex, dir := newProcessor(t, true)
	queue(t, st, dir, "A1", KindAudio, "ogg")
	processAll(t, p)
	m := get(t, st, "A1")
	if m.Processing != store.ProcDone || m.Transcript != "bom dia a todos" || m.ProcError != "" {
		t.Fatalf("audio: %+v", m)
	}
	if !slices.Equal(ex.calls, []string{"ffmpeg", "whisper-cli"}) {
		t.Fatalf("calls %v", ex.calls)
	}
}

func TestProcessAudioWithoutModelIsSkipped(t *testing.T) {
	p, st, ex, dir := newProcessor(t, false)
	queue(t, st, dir, "A1", KindAudio, "ogg")
	processAll(t, p)
	if m := get(t, st, "A1"); m.Processing != store.ProcSkipped || !strings.Contains(m.ProcError, "whisper_model") {
		t.Fatalf("no model: %+v", m)
	}
	if len(ex.calls) != 0 {
		t.Fatalf("nothing must run without a model, ran %v", ex.calls)
	}
	// A configured model that is missing is skipped too.
	p.WhisperModel = filepath.Join(dir, "missing.bin")
	queue(t, st, dir, "A2", KindAudio, "ogg")
	processAll(t, p)
	if m := get(t, st, "A2"); m.Processing != store.ProcSkipped {
		t.Fatalf("missing model: %+v", m)
	}
}

func TestProcessAudioFailure(t *testing.T) {
	p, st, _, dir := newProcessor(t, true)
	p.Exec.(*fakeExec).fail["whisper-cli"] = true
	queue(t, st, dir, "A1", KindAudio, "ogg")
	processAll(t, p)
	if m := get(t, st, "A1"); m.Processing != store.ProcFailed || !strings.Contains(m.ProcError, "whisper-cli exploded") {
		t.Fatalf("failure: %+v", m)
	}
}

func TestProcessVideo(t *testing.T) {
	p, st, _, dir := newProcessor(t, true)
	path := queue(t, st, dir, "V1", KindVideo, "mp4")
	processAll(t, p)
	m := get(t, st, "V1")
	if m.Processing != store.ProcDone || m.Transcript != "bom dia a todos" || len(m.Frames) != 4 {
		t.Fatalf("video: %+v", m)
	}
	framesDir := strings.TrimSuffix(path, ".mp4") + ".frames"
	checkMode(t, framesDir, 0o700)
	for i, f := range m.Frames {
		if f != filepath.Join(framesDir, []string{"0", "1", "2", "3"}[i]+".jpg") {
			t.Fatalf("frame %d at %s", i, f)
		}
		checkMode(t, f, 0o600)
	}
}

func TestProcessVideoWithoutAudioKeepsFrames(t *testing.T) {
	p, st, _, dir := newProcessor(t, true)
	p.Exec.(*fakeExec).fail["whisper-cli"] = true
	queue(t, st, dir, "V1", KindVideo, "mp4")
	processAll(t, p)
	if m := get(t, st, "V1"); m.Processing != store.ProcDone || len(m.Frames) != 4 || !strings.HasPrefix(m.ProcError, "transcript failed") {
		t.Fatalf("video without transcript: %+v", m)
	}
	p.Exec.(*fakeExec).fail["ffprobe"] = true
	queue(t, st, dir, "V2", KindVideo, "mp4")
	processAll(t, p)
	if m := get(t, st, "V2"); m.Processing != store.ProcFailed || len(m.Frames) != 0 {
		t.Fatalf("video without frames: %+v", m)
	}
}

func TestProcessorResumesAfterRestart(t *testing.T) {
	p, st, _, dir := newProcessor(t, true)
	queue(t, st, dir, "A1", KindAudio, "ogg")
	// Simulate a crash mid-processing.
	if err := st.SetProcessing(context.Background(), "g@g.us", "A1", store.ProcRunning, ""); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	p.Init()
	done := make(chan struct{})
	go func() { p.Run(ctx); close(done) }()
	deadline := time.Now().Add(5 * time.Second)
	for get(t, st, "A1").Processing != store.ProcDone {
		if time.Now().After(deadline) {
			t.Fatal("interrupted item was not processed after restart")
		}
		time.Sleep(10 * time.Millisecond)
	}
	// A newly queued item is picked up after a kick.
	queue(t, st, dir, "A2", KindAudio, "ogg")
	p.Kick()
	for get(t, st, "A2").Processing != store.ProcDone {
		if time.Now().After(deadline) {
			t.Fatal("kicked item was not processed")
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	<-done
}

func TestDownloadQueuesProcessing(t *testing.T) {
	b, _, _ := newTestBridge(t)
	withMedia(t, b)
	kicks := 0
	b.Media.OnQueued = func() { kicks++ }
	b.HandleMessage(context.Background(), mediaEvt(allowedGroup, bobPhone, "V1", videoMessage()))
	b.HandleMessage(context.Background(), mediaEvt(allowedGroup, bobPhone, "I1", imageMessage("", 8)))
	b.Wait()
	if kicks != 1 {
		t.Fatalf("want one kick (the video), got %d", kicks)
	}
}

// A panic while decoding a sticker marks the item failed and leaves the worker running.
func TestStickerDecoderPanicIsFailure(t *testing.T) {
	p, st, _, dir := newProcessor(t, false)
	p.extractSticker = func(context.Context, string, int) ([]string, error) {
		var frames []string
		return frames[:1], nil // index out of range
	}
	path := queue(t, st, dir, "BOOM", KindSticker, "webp")
	if err := st.SetAnimated(context.Background(), "g@g.us", "BOOM", true); err != nil {
		t.Fatal(err)
	}
	queue(t, st, dir, "NEXT", KindAudio, "ogg")
	processAll(t, p)

	item, err := st.GetMedia(context.Background(), "g@g.us", "BOOM")
	if err != nil || item.Processing != store.ProcFailed || !strings.Contains(item.ProcError, "sticker decoder panic") || item.Path != path {
		t.Fatalf("item = %+v, %v", item, err)
	}
	// The worker went on to the next item.
	if next, _ := st.GetMedia(context.Background(), "g@g.us", "NEXT"); next.Processing == store.ProcQueued {
		t.Fatalf("next item still queued: %+v", next)
	}
	// Nothing is left running for RequeueInterrupted to pick up again.
	if err := st.RequeueInterrupted(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := st.NextQueued(context.Background()); !errors.Is(err, store.ErrMediaNotFound) {
		t.Fatalf("an item was requeued: %v", err)
	}
}
