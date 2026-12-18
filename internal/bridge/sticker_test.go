package bridge

import (
	"bytes"
	"context"
	"encoding/hex"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/gen2brain/webp"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"google.golang.org/protobuf/proto"

	"github.com/v1cferr/zap-bridge/internal/store"
)

// frameColors are the solid colors of the test animation, one per frame.
var frameColors = []color.NRGBA{
	{255, 0, 0, 255}, {0, 255, 0, 255}, {0, 0, 255, 255},
	{255, 255, 0, 255}, {0, 255, 255, 255}, {255, 0, 255, 255},
}

func solid(c color.NRGBA) *image.NRGBA {
	img := image.NewNRGBA(image.Rect(0, 0, 16, 16))
	for i := 0; i < len(img.Pix); i += 4 {
		img.Pix[i], img.Pix[i+1], img.Pix[i+2], img.Pix[i+3] = c.R, c.G, c.B, c.A
	}
	return img
}

// animatedSticker encodes a lossless animated WebP, one solid frame per frameColors.
func animatedSticker(t *testing.T) []byte {
	t.Helper()
	anim := &webp.WEBP{}
	for _, c := range frameColors {
		anim.Image = append(anim.Image, solid(c))
		anim.Delay = append(anim.Delay, 100)
	}
	var buf bytes.Buffer
	if err := webp.EncodeAll(&buf, anim, webp.Options{Lossless: true}); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func staticSticker(t *testing.T) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := webp.Encode(&buf, solid(frameColors[0]), webp.Options{Lossless: true}); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func stickerMessage(sha string, animated bool) *waE2E.Message {
	sum, _ := hex.DecodeString(sha)
	return &waE2E.Message{StickerMessage: &waE2E.StickerMessage{
		Mimetype: proto.String("image/webp"), DirectPath: proto.String("/v/s"), MediaKey: []byte("k"),
		FileSHA256: sum, IsAnimated: proto.Bool(animated), FileLength: proto.Uint64(100),
	}}
}

func TestAnimatedWebPHeader(t *testing.T) {
	if !animatedWebP(animatedSticker(t)) {
		t.Fatal("animated sticker not detected")
	}
	if animatedWebP(staticSticker(t)) || animatedWebP([]byte("RIFF")) || animatedWebP(nil) {
		t.Fatal("static or short data detected as animated")
	}
	info, err := parseWebPAnimation(animatedSticker(t))
	if err != nil || info.width != 16 || info.height != 16 || info.frames != len(frameColors) {
		t.Fatalf("parseWebPAnimation = %+v, %v", info, err)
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

func TestExtractStickerFrames(t *testing.T) {
	path := filepath.Join(t.TempDir(), "STK.webp")
	if err := os.WriteFile(path, animatedSticker(t), 0o600); err != nil {
		t.Fatal(err)
	}
	frames, err := extractStickerFrames(path, StickerFrames)
	if err != nil || len(frames) != 3 {
		t.Fatalf("frames = %v, %v", frames, err)
	}
	for i, want := range []color.NRGBA{frameColors[1], frameColors[3], frameColors[5]} {
		if frames[i] != filepath.Join(filepath.Dir(path), "STK.frames", []string{"0.png", "1.png", "2.png"}[i]) {
			t.Fatalf("frame path %q", frames[i])
		}
		checkMode(t, frames[i], 0o600)
		f, err := os.Open(frames[i])
		if err != nil {
			t.Fatal(err)
		}
		img, err := png.Decode(f)
		_ = f.Close()
		if err != nil {
			t.Fatal(err)
		}
		if got := color.NRGBAModel.Convert(img.At(8, 8)).(color.NRGBA); got != want {
			t.Errorf("frame %d color = %v, want %v", i, got, want)
		}
	}
	checkMode(t, filepath.Dir(frames[0]), 0o700)

	bad := filepath.Join(t.TempDir(), "BAD.webp")
	if err := os.WriteFile(bad, []byte("RIFF\x10\x00\x00\x00WEBPgarbage!"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := extractStickerFrames(bad, StickerFrames); err == nil {
		t.Fatal("garbage must fail, not panic")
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
	b.HandleMessage(ctx, mediaEvt(allowedGroup, bobPhone, "STATIC", stickerMessage("aa01", false)))
	b.Wait()
	// Animated sticker whose message does not say so: the file tells.
	dl.data = animatedSticker(t)
	b.HandleMessage(ctx, mediaEvt(allowedGroup, bobPhone, "ANIM", stickerMessage("bb02", false)))
	b.Wait()
	// Lottie sticker: recorded as failed, never downloaded.
	lottie := stickerMessage("cc03", true)
	lottie.StickerMessage.Mimetype = proto.String("application/was")
	lottie.StickerMessage.IsLottie = proto.Bool(true)
	calls := dl.calls
	b.HandleMessage(ctx, mediaEvt(allowedGroup, bobPhone, "LOTTIE", lottie))
	// Not served: not recorded.
	b.HandleMessage(ctx, mediaEvt(otherGroup, bobPhone, "OTHER", stickerMessage("dd04", false)))
	b.Wait()
	if dl.calls != calls {
		t.Fatalf("a lottie sticker must not be downloaded (%d downloads, want %d)", dl.calls, calls)
	}
	processAll(t, p)

	st, err := b.Store.GetMedia(ctx, allowedGroup.String(), "STATIC")
	if err != nil || st.Kind != KindSticker || st.Status != store.MediaDownloaded || st.Animated ||
		st.Processing != store.ProcNone || filepath.Ext(st.Path) != ".webp" || st.FileSHA256 != "aa01" || len(st.Frames) != 0 {
		t.Fatalf("static = %+v, %v", st, err)
	}
	an, err := b.Store.GetMedia(ctx, allowedGroup.String(), "ANIM")
	if err != nil || !an.Animated || an.Processing != store.ProcDone || len(an.Frames) != StickerFrames || an.FileSHA256 != "bb02" {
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
	rec, out := doJSON(t, b.Handler(), "POST", "/media/fetch", fetchBody(t, allowedGroup.String(), "OLDSTK", stickerMessage("ee05", false)))
	if rec.Code != http.StatusOK || out["kind"] != KindSticker || out["status"] != store.MediaDownloaded || out["file_sha256"] != "ee05" {
		t.Fatalf("fetch sticker: %d %v", rec.Code, out)
	}
	lottie := stickerMessage("ff06", true)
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
	dl.data = staticSticker(t)
	ctx := context.Background()
	b.HandleMessage(ctx, mediaEvt(allowedGroup, bobPhone, "S1", stickerMessage("abcd", false)))
	b.HandleMessage(ctx, mediaEvt(allowedGroup, bobPhone, "S2", stickerMessage("abcd", false)))
	b.Wait()

	rec, out := doJSON(t, b.Handler(), "POST", "/media/description",
		`{"chat":"`+allowedGroup.String()+`","id":"S1","description":"a thumbs-up cat"}`)
	if rec.Code != http.StatusOK || out["description"] != "a thumbs-up cat" {
		t.Fatalf("describe: %d %v", rec.Code, out)
	}
	if s2, _ := b.Store.GetMedia(ctx, allowedGroup.String(), "S2"); s2.Description != "a thumbs-up cat" {
		t.Fatalf("S2 not filled: %+v", s2)
	}
	// The same sticker sent later arrives described.
	b.HandleMessage(ctx, mediaEvt(allowedGroup, bobPhone, "S3", stickerMessage("abcd", false)))
	b.Wait()
	if s3, _ := b.Store.GetMedia(ctx, allowedGroup.String(), "S3"); s3.Description != "a thumbs-up cat" {
		t.Fatalf("S3 not described: %+v", s3)
	}
}
