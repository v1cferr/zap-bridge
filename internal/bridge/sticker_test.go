package bridge

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"google.golang.org/protobuf/proto"

	"github.com/v1cferr/zap-bridge/internal/store"
)

// The fixtures were made with libwebp's img2webp. sticker-animated.webp is 16x16,
// lossless, 6 frames: a solid color, then a 4x4 square at (4,4) drawn as a sub-frame
// over it, three times (red/green, blue/yellow, magenta/cyan). sticker-alpha.webp is
// 32x32, lossy with alpha, 4 frames of an 8-pixel-wide red square moving right over a
// transparent canvas, using sub-frames, ALPH chunks and dispose-to-background.
func fixture(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func animatedSticker(t *testing.T) []byte { return fixture(t, "sticker-animated.webp") }
func staticSticker(t *testing.T) []byte   { return fixture(t, "sticker-static.webp") }

// craftAnimation builds an animated WebP header by hand: a w x h canvas and frames
// copies of one ANMF chunk of fw x fh carrying bit as its VP8L bitstream.
func craftAnimation(w, h, frames, fw, fh int, bit []byte) []byte {
	le24 := func(v int) []byte { return []byte{byte(v), byte(v >> 8), byte(v >> 16)} } //nolint:gosec // small test values
	chunk := func(fourCC string, body []byte) []byte {
		out := binary.LittleEndian.AppendUint32([]byte(fourCC), uint32(len(body))) //nolint:gosec // test files are small
		out = append(out, body...)
		if len(body)%2 == 1 {
			out = append(out, 0)
		}
		return out
	}
	vp8x := append([]byte{0x02, 0, 0, 0}, append(le24(w-1), le24(h-1)...)...)
	anmf := append(append(append(le24(0), le24(0)...), append(le24(fw-1), le24(fh-1)...)...), append(le24(100), 0)...)
	anmf = append(anmf, chunk("VP8L", bit)...)
	body := []byte("WEBP")
	body = append(body, chunk("VP8X", vp8x)...)
	body = append(body, chunk("ANIM", make([]byte, 6))...)
	frame := chunk("ANMF", anmf)
	for range frames {
		body = append(body, frame...)
	}
	return append(binary.LittleEndian.AppendUint32([]byte("RIFF"), uint32(len(body))), body...) //nolint:gosec // test files are small
}

// sha is the hex SHA-256 of data.
func sha(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// stickerMessage announces a sticker whose file is data (nil: no announced hash).
func stickerMessage(data []byte, animated bool) *waE2E.Message {
	var sum []byte
	if data != nil {
		s := sha256.Sum256(data)
		sum = s[:]
	}
	return &waE2E.Message{StickerMessage: &waE2E.StickerMessage{
		Mimetype: proto.String("image/webp"), DirectPath: proto.String("/v/s"), MediaKey: []byte("k"),
		FileSHA256: sum, IsAnimated: proto.Bool(animated), FileLength: proto.Uint64(100),
	}}
}

func TestAnimatedWebPHeader(t *testing.T) {
	if !animatedWebP(animatedSticker(t)) || !animatedWebP(fixture(t, "sticker-alpha.webp")) {
		t.Fatal("animated sticker not detected")
	}
	if animatedWebP(staticSticker(t)) || animatedWebP([]byte("RIFF")) || animatedWebP(nil) {
		t.Fatal("static or short data detected as animated")
	}
	info, err := parseWebPAnimation(animatedSticker(t))
	if err != nil || info.width != 16 || info.height != 16 || len(info.frames) != 6 {
		t.Fatalf("parseWebPAnimation = %+v, %v", info, err)
	}
	if r := info.frames[1].rect; r != image.Rect(4, 4, 8, 8) {
		t.Fatalf("frame 1 is a sub-frame at (4,4), got %v", r)
	}
	if _, err := parseWebPAnimation(staticSticker(t)); err == nil {
		t.Fatal("a static WebP is not an animation")
	}
}

func TestPickFrames(t *testing.T) {
	for _, c := range []struct {
		total, n int
		want     []int
	}{
		{6, 3, []int{1, 3, 5}},
		{30, 3, []int{5, 15, 25}},
		{2, 3, []int{0, 1}},
		{1, 3, []int{0}},
	} {
		if got := pickFrames(c.total, c.n); !equalInts(got, c.want) {
			t.Errorf("pickFrames(%d, %d) = %v, want %v", c.total, c.n, got, c.want)
		}
	}
}

func equalInts(a, b []int) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func at(t *testing.T, path string, x, y int) color.NRGBA {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	img, err := png.Decode(f)
	if err != nil {
		t.Fatal(err)
	}
	return color.NRGBAModel.Convert(img.At(x, y)).(color.NRGBA)
}

func writeSticker(t *testing.T, data []byte) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "STK.webp")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestExtractStickerFrames(t *testing.T) {
	path := writeSticker(t, animatedSticker(t))
	frames, err := extractStickerFrames(context.Background(), path, StickerFrames)
	if err != nil || len(frames) != 3 {
		t.Fatalf("frames = %v, %v", frames, err)
	}
	// Frames 1, 3 and 5: each a sub-frame square composited over the previous full frame.
	want := []struct{ base, square color.NRGBA }{
		{color.NRGBA{255, 0, 0, 255}, color.NRGBA{0, 255, 0, 255}},
		{color.NRGBA{0, 0, 255, 255}, color.NRGBA{255, 255, 0, 255}},
		{color.NRGBA{255, 0, 255, 255}, color.NRGBA{0, 255, 255, 255}},
	}
	for i, w := range want {
		if frames[i] != filepath.Join(filepath.Dir(path), "STK.frames", fmt.Sprintf("%d.png", i)) {
			t.Fatalf("frame path %q", frames[i])
		}
		checkMode(t, frames[i], 0o600)
		if got := at(t, frames[i], 0, 0); got != w.base {
			t.Errorf("frame %d corner = %v, want %v", i, got, w.base)
		}
		if got := at(t, frames[i], 5, 5); got != w.square {
			t.Errorf("frame %d square = %v, want %v", i, got, w.square)
		}
	}
	checkMode(t, filepath.Dir(frames[0]), 0o700)
}

func TestExtractStickerFramesAlphaAndDispose(t *testing.T) {
	frames, err := extractStickerFrames(context.Background(), writeSticker(t, fixture(t, "sticker-alpha.webp")), StickerFrames)
	if err != nil || len(frames) != 3 {
		t.Fatalf("frames = %v, %v", frames, err)
	}
	// Frames 0, 2 and 3. The square is at x=8..15 in frame 0 and x=9..16 in frame 1,
	// whose sub-frame disposes to background; frame 2 draws only x=10..17. So x=9 is
	// transparent in frame 2 only because frame 1's area was cleared.
	if c := at(t, frames[0], 9, 16); c.A != 255 || c.R < 150 {
		t.Errorf("frame 0 at x=9: %v, want opaque red", c)
	}
	if c := at(t, frames[1], 9, 16); c.A != 0 {
		t.Errorf("frame 2 at x=9: %v, want transparent (disposed)", c)
	}
	if c := at(t, frames[1], 12, 16); c.A != 255 || c.R < 150 {
		t.Errorf("frame 2 at x=12: %v, want opaque red", c)
	}
	if c := at(t, frames[2], 0, 0); c.A != 0 {
		t.Errorf("frame 3 corner: %v, want transparent", c)
	}
}

func TestStickerLimits(t *testing.T) {
	anim := animatedSticker(t)
	info, err := parseWebPAnimation(anim)
	if err != nil {
		t.Fatal(err)
	}
	bit16 := info.frames[0].bit // a 16x16 VP8L bitstream
	big := append([]byte{}, anim...)
	big = append(big, make([]byte, maxStickerFileBytes)...)

	cases := []struct {
		name  string
		data  []byte
		limit bool // refused by a limit (errStickerLimit), not as malformed
	}{
		{"file over 5 MB", big, true},
		{"canvas over 1024", craftAnimation(4096, 4096, 4, 16, 16, bit16), true},
		{"canvas over 1024 on one side", craftAnimation(16, 1025, 1, 16, 16, bit16), true},
		{"more than 500 frames", craftAnimation(16, 16, 501, 16, 16, bit16), true},
		{"too many pixels to decode", craftAnimation(1024, 1024, 100, 1024, 1024, bit16), true},
		{"frame outside the canvas", craftAnimation(8, 8, 1, 16, 16, bit16), false},
		{"header smaller than the bitstream", craftAnimation(16, 16, 1, 1, 1, bit16), false},
		{"garbage", []byte("RIFF\x10\x00\x00\x00WEBPgarbage!"), false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			path := writeSticker(t, c.data)
			frames, err := extractStickerFrames(context.Background(), path, StickerFrames)
			if err == nil {
				t.Fatalf("want an error, got %d frames", len(frames))
			}
			if errors.Is(err, errStickerLimit) != c.limit {
				t.Fatalf("limit = %v, want %v: %v", errors.Is(err, errStickerLimit), c.limit, err)
			}
		})
	}
	// Exactly 500 frames is allowed.
	if _, err := parseWebPAnimation(craftAnimation(16, 16, 500, 16, 16, bit16)); err != nil {
		t.Fatalf("500 frames: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := extractStickerFrames(ctx, writeSticker(t, anim), StickerFrames); !errors.Is(err, context.Canceled) {
		t.Fatalf("a cancelled decode must stop, got %v", err)
	}
}

// An animated sticker over a limit is marked processing failed at download, so it is
// never queued and never decoded.
func TestOversizedStickerIsNeverQueued(t *testing.T) {
	b, _, _ := newTestBridge(t)
	dl := withMedia(t, b)
	b.Media.Stickers = true
	info, _ := parseWebPAnimation(animatedSticker(t))
	dl.data = craftAnimation(4096, 4096, 4, 16, 16, info.frames[0].bit)
	msg := stickerMessage(nil, true)
	b.HandleMessage(context.Background(), mediaEvt(allowedGroup, bobPhone, "HUGE", msg))
	b.Wait()
	item, err := b.Store.GetMedia(context.Background(), allowedGroup.String(), "HUGE")
	if err != nil || item.Status != store.MediaDownloaded || item.Processing != store.ProcFailed ||
		!strings.Contains(item.ProcError, "over limit") {
		t.Fatalf("item = %+v, %v", item, err)
	}
	if _, err := b.Store.NextQueued(context.Background()); !errors.Is(err, store.ErrMediaNotFound) {
		t.Fatalf("nothing must be queued, got %v", err)
	}
}

func TestStickersAreIndexed(t *testing.T) {
	b, _, _ := newTestBridge(t)
	dl := withMedia(t, b)
	b.Media.Stickers = true
	p := &Processor{Store: b.Store, Exec: &fakeExec{}, Log: b.Log}
	ctx := context.Background()

	// Static sticker: kept as a WebP and read like an image.
	dl.data = staticSticker(t)
	b.HandleMessage(ctx, mediaEvt(allowedGroup, bobPhone, "STATIC", stickerMessage(staticSticker(t), false)))
	b.Wait()
	// Animated sticker whose message does not say so: the file tells.
	dl.data = animatedSticker(t)
	b.HandleMessage(ctx, mediaEvt(allowedGroup, bobPhone, "ANIM", stickerMessage(animatedSticker(t), false)))
	b.Wait()
	// Lottie sticker: recorded as failed, never downloaded.
	lottie := stickerMessage(nil, true)
	lottie.StickerMessage.Mimetype = proto.String("application/was")
	lottie.StickerMessage.IsLottie = proto.Bool(true)
	calls := dl.calls
	b.HandleMessage(ctx, mediaEvt(allowedGroup, bobPhone, "LOTTIE", lottie))
	// Not served: not recorded.
	b.HandleMessage(ctx, mediaEvt(otherGroup, bobPhone, "OTHER", stickerMessage(nil, false)))
	b.Wait()
	if dl.calls != calls {
		t.Fatalf("a lottie sticker must not be downloaded (%d downloads, want %d)", dl.calls, calls)
	}
	processAll(t, p)

	st, err := b.Store.GetMedia(ctx, allowedGroup.String(), "STATIC")
	if err != nil || st.Kind != KindSticker || st.Status != store.MediaDownloaded || st.Animated ||
		st.Processing != store.ProcNone || filepath.Ext(st.Path) != ".webp" || st.FileSHA256 != sha(staticSticker(t)) || len(st.Frames) != 0 {
		t.Fatalf("static = %+v, %v", st, err)
	}
	an, err := b.Store.GetMedia(ctx, allowedGroup.String(), "ANIM")
	if err != nil || !an.Animated || an.Processing != store.ProcDone || len(an.Frames) != StickerFrames || an.FileSHA256 != sha(animatedSticker(t)) {
		t.Fatalf("animated = %+v, %v", an, err)
	}
	lo, err := b.Store.GetMedia(ctx, allowedGroup.String(), "LOTTIE")
	if err != nil || lo.Status != store.MediaFailed || lo.Error != ErrLottieSticker || lo.Path != "" || lo.Raw != nil {
		t.Fatalf("lottie = %+v, %v", lo, err)
	}
	if _, err := b.Store.GetMedia(ctx, otherGroup.String(), "OTHER"); err == nil {
		t.Fatal("stickers of an inactive group must not be recorded")
	}

	// GET /messages summarizes stickers, with frames for the animated one.
	_, out := doJSON(t, b.Handler(), "GET", "/messages?chat="+allowedGroup.String(), "")
	summaries := map[string]map[string]any{}
	for _, raw := range out["messages"].([]any) {
		m := raw.(map[string]any)
		if media, ok := m["media"].(map[string]any); ok {
			summaries[m["id"].(string)] = media
		}
	}
	if s := summaries["STATIC"]; s["kind"] != KindSticker || s["path"] != st.Path || s["animated"] != nil {
		t.Fatalf("static summary = %v", s)
	}
	if s := summaries["ANIM"]; s["animated"] != true || len(s["frames"].([]any)) != StickerFrames {
		t.Fatalf("animated summary = %v", s)
	}
	if s := summaries["LOTTIE"]; s["status"] != store.MediaFailed {
		t.Fatalf("lottie summary = %v", s)
	}

	// A frame is served as PNG.
	rec := getRaw(t, b.Handler(), "/media/file?chat="+allowedGroup.String()+"&id=ANIM&frame=1")
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "image/png" {
		t.Fatalf("frame: %d %q", rec.Code, rec.Header().Get("Content-Type"))
	}
}

func TestFetchSticker(t *testing.T) {
	b, _, _ := newTestBridge(t)
	dl := withMedia(t, b)
	b.Media.Stickers = true
	dl.data = staticSticker(t)
	rec, out := doJSON(t, b.Handler(), "POST", "/media/fetch", fetchBody(t, allowedGroup.String(), "OLDSTK", stickerMessage(staticSticker(t), false)))
	if rec.Code != http.StatusOK || out["kind"] != KindSticker || out["status"] != store.MediaDownloaded || out["file_sha256"] != sha(staticSticker(t)) {
		t.Fatalf("fetch sticker: %d %v", rec.Code, out)
	}
	lottie := stickerMessage(nil, true)
	lottie.StickerMessage.Mimetype = proto.String("application/was")
	rec, out = doJSON(t, b.Handler(), "POST", "/media/fetch", fetchBody(t, allowedGroup.String(), "OLDLOT", lottie))
	if rec.Code != http.StatusOK || out["status"] != store.MediaFailed || out["error"] != ErrLottieSticker {
		t.Fatalf("fetch lottie: %d %v", rec.Code, out)
	}
}

func TestStickerDescriptionCache(t *testing.T) {
	b, _, _ := newTestBridge(t)
	dl := withMedia(t, b)
	b.Media.Stickers = true
	// A second served group, to check the cache stays inside a chat.
	groups, _ := ParseJIDSet([]string{allowedGroup.String(), otherGroup.String()})
	b.Policy.Allow = groups
	data := staticSticker(t)
	dl.data = data
	ctx := context.Background()
	send := func(chat types.JID, id string, msg *waE2E.Message) {
		t.Helper()
		b.HandleMessage(ctx, mediaEvt(chat, bobPhone, id, msg))
		b.Wait()
	}
	desc := func(chat types.JID, id string) string {
		t.Helper()
		m, err := b.Store.GetMedia(ctx, chat.String(), id)
		if err != nil {
			t.Fatal(err)
		}
		return m.Description
	}
	send(allowedGroup, "S1", stickerMessage(data, false))
	send(allowedGroup, "S2", stickerMessage(data, false))
	send(otherGroup, "X1", stickerMessage(data, false))

	rec, out := doJSON(t, b.Handler(), "POST", "/media/description",
		`{"chat":"`+allowedGroup.String()+`","id":"S1","description":"a thumbs-up cat"}`)
	if rec.Code != http.StatusOK || out["description"] != "a thumbs-up cat" {
		t.Fatalf("describe: %d %v", rec.Code, out)
	}
	if got := desc(allowedGroup, "S2"); got != "a thumbs-up cat" {
		t.Fatalf("S2 not filled: %q", got)
	}
	if got := desc(otherGroup, "X1"); got != "" {
		t.Fatalf("a description crossed chats: %q", got)
	}
	// The same sticker sent later in the same chat arrives described; in another chat not.
	send(allowedGroup, "S3", stickerMessage(data, false))
	if got := desc(allowedGroup, "S3"); got != "a thumbs-up cat" {
		t.Fatalf("S3 not described: %q", got)
	}
	send(otherGroup, "X2", stickerMessage(data, false))
	if got := desc(otherGroup, "X2"); got != "" {
		t.Fatalf("a description crossed chats: %q", got)
	}

	// A message announcing the described hash whose download fails, or whose file does
	// not match the hash, learns nothing.
	dl.err = errors.New("network down")
	send(allowedGroup, "F1", stickerMessage(data, false))
	dl.err = nil
	dl.data = animatedSticker(t)
	send(allowedGroup, "F2", stickerMessage(data, false))
	for _, id := range []string{"F1", "F2"} {
		m, _ := b.Store.GetMedia(ctx, allowedGroup.String(), id)
		if m.Status != store.MediaFailed || m.Description != "" {
			t.Fatalf("%s = status %q, description %q", id, m.Status, m.Description)
		}
	}
	if m, _ := b.Store.GetMedia(ctx, allowedGroup.String(), "F2"); !strings.Contains(m.Error, "hash") {
		t.Fatalf("F2 error = %q", m.Error)
	}
}

// audioSticker has the shape of the audio stickers WhatsApp sent on 2026-12-18:
// Message.audioStickerMessage (field 134, a FutureProofMessage) around a
// stickerMessage (an animated WebP) that nests an Opus audio part. Keys and paths
// are fake.
func audioSticker(webp, ogg []byte) *waE2E.Message {
	msg := stickerMessage(webp, true)
	audioSum := sha256.Sum256(ogg)
	msg.StickerMessage.Audio = &waE2E.StickerMessage_AudioMessage{AudioMessage: &waE2E.AudioMessage{
		Mimetype: proto.String("audio/ogg; codecs=opus"), DirectPath: proto.String("/v/fake-audio"),
		MediaKey: []byte("fake-audio-key"), FileSHA256: audioSum[:], FileLength: proto.Uint64(uint64(len(ogg))),
		Seconds: proto.Uint32(2),
	}}
	return &waE2E.Message{AudioStickerMessage: &waE2E.FutureProofMessage{Message: msg}}
}

func TestWrappedMediaIsUnwrapped(t *testing.T) {
	b, _, _ := newTestBridge(t)
	dl := withMedia(t, b)
	b.Media.Stickers = true
	ctx := context.Background()

	// POST /media/fetch takes the raw message, wrappers included.
	dl.data = animatedSticker(t)
	rec, out := doJSON(t, b.Handler(), "POST", "/media/fetch",
		fetchBody(t, allowedGroup.String(), "AUDSTK", audioSticker(animatedSticker(t), []byte("OGG"))))
	if rec.Code != http.StatusOK || out["kind"] != KindSticker || out["status"] != store.MediaDownloaded || out["animated"] != true {
		t.Fatalf("fetch audio sticker: %d %v", rec.Code, out)
	}

	// Ephemeral and view-once wrappers, live and fetched.
	dl.data = []byte("JPEGDATA")
	image := imageMessage("wrapped", 8)
	ephemeral := &waE2E.Message{EphemeralMessage: &waE2E.FutureProofMessage{Message: image}}
	viewOnce := &waE2E.Message{ViewOnceMessageV2: &waE2E.FutureProofMessage{
		Message: &waE2E.Message{ImageMessage: proto.Clone(image.ImageMessage).(*waE2E.ImageMessage)},
	}}
	rec, out = doJSON(t, b.Handler(), "POST", "/media/fetch", fetchBody(t, allowedGroup.String(), "EPH", ephemeral))
	if rec.Code != http.StatusOK || out["kind"] != KindImage || out["caption"] != "wrapped" {
		t.Fatalf("fetch ephemeral: %d %v", rec.Code, out)
	}
	b.HandleMessage(ctx, mediaEvt(allowedGroup, bobPhone, "VO", viewOnce))
	b.Wait()
	if item, err := b.Store.GetMedia(ctx, allowedGroup.String(), "VO"); err != nil || item.Kind != KindImage || item.Status != store.MediaDownloaded {
		t.Fatalf("view-once = %+v, %v", item, err)
	}
	if m, err := b.Store.Get(ctx, allowedGroup.String(), "VO"); err != nil || m.Kind != KindImage || m.Text != "wrapped" {
		t.Fatalf("view-once message = %+v, %v", m, err)
	}
	lottie := stickerMessage(nil, true)
	lottie.StickerMessage.IsLottie = proto.Bool(true)
	rec, out = doJSON(t, b.Handler(), "POST", "/media/fetch", fetchBody(t, allowedGroup.String(), "LOT",
		&waE2E.Message{LottieStickerMessage: &waE2E.FutureProofMessage{Message: lottie}}))
	if rec.Code != http.StatusOK || out["error"] != ErrLottieSticker {
		t.Fatalf("fetch lottie wrapper: %d %v", rec.Code, out)
	}
}

func TestAudioStickerTranscript(t *testing.T) {
	ogg := []byte("OGGOPUS")
	cases := []struct {
		name           string
		model          bool
		audioErr       error
		wantTranscript string
		wantNote       string
		wantAudioFile  bool
	}{
		{"transcribed", true, nil, "bom dia a todos", "", true},
		{"no whisper model", false, nil, "", "transcript skipped: no whisper_model configured", true},
		{"audio download fails", true, errors.New("cdn down"), "", "", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			b, _, _ := newTestBridge(t)
			dl := withMedia(t, b)
			b.Media.Stickers = true
			dl.data, dl.audio, dl.audioErr = animatedSticker(t), ogg, c.audioErr
			p, _, ex, _ := newProcessor(t, c.model)
			p.Store = b.Store
			ctx := context.Background()

			b.HandleMessage(ctx, mediaEvt(allowedGroup, bobPhone, "AUDSTK", audioSticker(animatedSticker(t), ogg)))
			b.Wait()
			if dl.calls != 2 {
				t.Fatalf("want 2 downloads (sticker, sound), got %d", dl.calls)
			}
			processAll(t, p)

			item, err := b.Store.GetMedia(ctx, allowedGroup.String(), "AUDSTK")
			if err != nil || item.Kind != KindSticker || item.Status != store.MediaDownloaded || !item.Animated ||
				item.Processing != store.ProcDone || len(item.Frames) != StickerFrames {
				t.Fatalf("item = %+v, %v", item, err)
			}
			if item.Transcript != c.wantTranscript || item.ProcError != c.wantNote {
				t.Fatalf("transcript %q, note %q", item.Transcript, item.ProcError)
			}
			audio := stickerAudioPath(item.Path)
			if fileExists(audio) != c.wantAudioFile {
				t.Fatalf("sound file %s exists = %v", audio, !c.wantAudioFile)
			}
			if c.wantAudioFile {
				checkMode(t, audio, 0o600)
				if data, _ := os.ReadFile(audio); string(data) != string(ogg) {
					t.Fatalf("sound file = %q", data)
				}
			}
			if c.model && c.wantAudioFile && !slices.Contains(ex.calls, "whisper-cli") {
				t.Fatalf("whisper not run: %v", ex.calls)
			}
		})
	}
}

// A static audio sticker is queued only for its transcript; a sound whose hash does not
// match is not kept.
func TestStaticAudioSticker(t *testing.T) {
	b, _, _ := newTestBridge(t)
	dl := withMedia(t, b)
	b.Media.Stickers = true
	ogg := []byte("OGGOPUS")
	dl.data, dl.audio = staticSticker(t), ogg
	ctx := context.Background()
	msg := audioSticker(staticSticker(t), ogg)
	msg.AudioStickerMessage.Message.StickerMessage.IsAnimated = proto.Bool(false)
	b.HandleMessage(ctx, mediaEvt(allowedGroup, bobPhone, "S1", msg))
	b.Wait()
	item, _ := b.Store.GetMedia(ctx, allowedGroup.String(), "S1")
	if item.Animated || item.Processing != store.ProcQueued {
		t.Fatalf("static audio sticker = %+v", item)
	}

	dl.audio = []byte("SOMETHING ELSE")
	b.HandleMessage(ctx, mediaEvt(allowedGroup, bobPhone, "S2", audioSticker(staticSticker(t), ogg)))
	b.Wait()
	item, _ = b.Store.GetMedia(ctx, allowedGroup.String(), "S2")
	if fileExists(stickerAudioPath(item.Path)) || item.Processing != store.ProcNone {
		t.Fatalf("mismatched sound kept: %+v", item)
	}
}
