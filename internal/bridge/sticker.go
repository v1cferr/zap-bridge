package bridge

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"image/draw"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/image/webp"
)

// StickerFrames is how many evenly spaced frames are extracted from an animated sticker.
const StickerFrames = 3

// Limits on animated stickers. A WhatsApp sticker is 512x512, under 1 MB, with at most
// a few hundred frames; anything past these is refused before a single pixel is decoded,
// and the item is marked processing failed (never queued, so never retried).
const (
	maxStickerFileBytes = 5 << 20
	maxStickerSide      = 1024
	maxStickerFrames    = 500
	// maxStickerPixels bounds the CPU of one extraction: the total area of the frames
	// decoded, which stops at the last frame needed.
	maxStickerPixels = 64 << 20
	// stickerTimeout bounds one extraction in wall time.
	stickerTimeout = 30 * time.Second
)

// errStickerLimit marks a sticker refused by a limit.
var errStickerLimit = errors.New("animated sticker over limit")

// webpFrame is one ANMF chunk: its rectangle on the canvas, how it is drawn, and the
// frame's own bitstream chunks.
type webpFrame struct {
	rect      image.Rectangle
	noBlend   bool // draw over the canvas without alpha blending
	dispose   bool // clear the rectangle to transparent before the next frame
	alph, bit []byte
	lossless  bool
}

// webpAnimation is what the RIFF chunks of an animated WebP announce.
type webpAnimation struct {
	width, height int
	frames        []webpFrame
}

// chunks walks RIFF-style chunks (fourCC, little-endian size, body, pad to even).
func chunks(data []byte, fn func(fourCC string, body []byte) error) error {
	for off := 0; off < len(data); {
		if off+8 > len(data) {
			return errors.New("truncated chunk header")
		}
		fourCC := string(data[off : off+4])
		size := int(binary.LittleEndian.Uint32(data[off+4 : off+8]))
		body := off + 8
		if size > len(data)-body {
			return fmt.Errorf("truncated %s chunk", strings.TrimSpace(fourCC))
		}
		if err := fn(fourCC, data[body:body+size]); err != nil {
			return err
		}
		off = body + size + size&1
	}
	return nil
}

func uint24(b []byte) int { return int(b[0]) | int(b[1])<<8 | int(b[2])<<16 }

// parseWebPAnimation reads the canvas and the frames of an animated WebP from its
// headers, enforcing the sticker limits. It decodes no pixels.
func parseWebPAnimation(data []byte) (webpAnimation, error) {
	var a webpAnimation
	if len(data) < 12 || string(data[0:4]) != "RIFF" || string(data[8:12]) != "WEBP" {
		return a, errors.New("not a WebP file")
	}
	riff := int(binary.LittleEndian.Uint32(data[4:8]))
	if riff < 4 || riff+8 > len(data) {
		return a, errors.New("truncated RIFF")
	}
	var vp8x, anim bool
	err := chunks(data[12:8+riff], func(fourCC string, body []byte) error {
		switch fourCC {
		case "VP8X":
			if len(body) < 10 {
				return errors.New("short VP8X chunk")
			}
			vp8x = true
			a.width, a.height = 1+uint24(body[4:7]), 1+uint24(body[7:10])
			if a.width > maxStickerSide || a.height > maxStickerSide {
				return fmt.Errorf("%w: canvas %dx%d, max %d per side", errStickerLimit, a.width, a.height, maxStickerSide)
			}
		case "ANIM":
			anim = true
		case "ANMF":
			if !vp8x {
				return errors.New("ANMF before VP8X")
			}
			if len(a.frames) >= maxStickerFrames {
				return fmt.Errorf("%w: more than %d frames", errStickerLimit, maxStickerFrames)
			}
			f, err := parseFrame(body, a.width, a.height)
			if err != nil {
				return fmt.Errorf("frame %d: %w", len(a.frames), err)
			}
			a.frames = append(a.frames, f)
		}
		return nil
	})
	if err != nil {
		return a, err
	}
	if !vp8x || !anim || len(a.frames) == 0 {
		return a, errors.New("not an animated WebP")
	}
	return a, nil
}

// parseFrame reads an ANMF body: a 16-byte header, then ALPH? and VP8 or VP8L.
func parseFrame(body []byte, canvasW, canvasH int) (webpFrame, error) {
	var f webpFrame
	if len(body) < 16 {
		return f, errors.New("short ANMF chunk")
	}
	x, y := 2*uint24(body[0:3]), 2*uint24(body[3:6])
	w, h := 1+uint24(body[6:9]), 1+uint24(body[9:12])
	f.rect = image.Rect(x, y, x+w, y+h)
	if !f.rect.In(image.Rect(0, 0, canvasW, canvasH)) {
		return f, fmt.Errorf("rectangle %v outside the %dx%d canvas", f.rect, canvasW, canvasH)
	}
	f.noBlend, f.dispose = body[15]&0x02 != 0, body[15]&0x01 != 0
	err := chunks(body[16:], func(fourCC string, b []byte) error {
		switch fourCC {
		case "ALPH":
			f.alph = b
		case "VP8 ", "VP8L":
			if f.bit != nil {
				return errors.New("two bitstreams in one frame")
			}
			f.bit, f.lossless = b, fourCC == "VP8L"
		}
		return nil
	})
	if err == nil && f.bit == nil {
		err = errors.New("frame has no bitstream")
	}
	return f, err
}

// standalone wraps a frame's bitstream as a still WebP that x/image/webp can decode.
func (f webpFrame) standalone() []byte {
	var body bytes.Buffer
	body.WriteString("WEBP")
	chunk := func(fourCC string, b []byte) {
		body.WriteString(fourCC)
		_ = binary.Write(&body, binary.LittleEndian, uint32(len(b))) //nolint:gosec // sizes come from 32-bit chunk headers
		body.Write(b)
		if len(b)%2 == 1 {
			body.WriteByte(0)
		}
	}
	if f.alph != nil && !f.lossless {
		w, h := f.rect.Dx()-1, f.rect.Dy()-1
		chunk("VP8X", []byte{0x10, 0, 0, 0, byte(w), byte(w >> 8), byte(w >> 16), byte(h), byte(h >> 8), byte(h >> 16)}) //nolint:gosec // w, h < maxStickerSide
		chunk("ALPH", f.alph)
	}
	if f.lossless {
		chunk("VP8L", f.bit)
	} else {
		chunk("VP8 ", f.bit)
	}
	out := make([]byte, 0, 8+body.Len())
	out = append(out, "RIFF"...)
	out = binary.LittleEndian.AppendUint32(out, uint32(body.Len())) //nolint:gosec // bounded by maxStickerFileBytes
	return append(out, body.Bytes()...)
}

// checkStickerFile reads and parses the animated sticker at path within the limits.
func checkStickerFile(path string) (webpAnimation, error) {
	fi, err := os.Stat(path) //nolint:gosec // a file this process wrote under the media dir
	if err != nil {
		return webpAnimation{}, err
	}
	if fi.Size() > maxStickerFileBytes {
		return webpAnimation{}, fmt.Errorf("%w: %d bytes, max %d", errStickerLimit, fi.Size(), maxStickerFileBytes)
	}
	data, err := os.ReadFile(path) //nolint:gosec // a file this process wrote under the media dir
	if err != nil {
		return webpAnimation{}, err
	}
	return parseWebPAnimation(data)
}

// pickFrames returns n evenly spaced indexes into total frames, each frame at most once.
func pickFrames(total, n int) []int {
	n = min(max(n, 1), total)
	out := make([]int, 0, n)
	for i := range n {
		idx := int((float64(i) + 0.5) * float64(total) / float64(n))
		if len(out) == 0 || out[len(out)-1] != idx {
			out = append(out, idx)
		}
	}
	return out
}

// extractStickerFrames saves n evenly spaced frames of the animated WebP at path as
// PNG into <path without extension>.frames/, mode 0600 in a 0700 directory. Frames are
// composited the way a player shows them (blending and disposal applied) on a single
// canvas, one frame at a time, and decoding stops at the last frame needed, so memory
// stays at one canvas plus one frame.
func extractStickerFrames(ctx context.Context, path string, n int) ([]string, error) {
	anim, err := checkStickerFile(path)
	if err != nil {
		return nil, err
	}
	picks := pickFrames(len(anim.frames), n)
	last := picks[len(picks)-1]
	pixels := 0
	for _, f := range anim.frames[:last+1] {
		pixels += f.rect.Dx() * f.rect.Dy()
	}
	if pixels > maxStickerPixels {
		return nil, fmt.Errorf("%w: %d pixels to decode, max %d", errStickerLimit, pixels, maxStickerPixels)
	}

	dir := strings.TrimSuffix(path, filepath.Ext(path)) + ".frames"
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	if err := os.Chmod(dir, 0o700); err != nil { //nolint:gosec // 0700: directories need the execute bit
		return nil, err
	}
	canvas := image.NewNRGBA(image.Rect(0, 0, anim.width, anim.height))
	var disposed image.Rectangle // the previous frame's area, when it disposes to background
	var frames []string
	for i, f := range anim.frames[:last+1] {
		if err := ctx.Err(); err != nil {
			return nil, fmt.Errorf("decode animated webp: %w", err)
		}
		if !disposed.Empty() {
			draw.Draw(canvas, disposed, image.Transparent, image.Point{}, draw.Src)
			disposed = image.Rectangle{}
		}
		img, err := decodeFrame(f)
		if err != nil {
			return nil, fmt.Errorf("decode animated webp frame %d: %w", i, err)
		}
		op := draw.Over
		if f.noBlend {
			op = draw.Src
		}
		draw.Draw(canvas, f.rect, img, img.Bounds().Min, op)
		if f.dispose {
			disposed = f.rect
		}
		if len(frames) < len(picks) && picks[len(frames)] == i {
			frame := filepath.Join(dir, fmt.Sprintf("%d.png", len(frames)))
			if err := writePNG(frame, canvas); err != nil {
				return nil, err
			}
			frames = append(frames, frame)
		}
	}
	return frames, nil
}

// decodeFrame decodes one frame, after checking its bitstream's size matches the
// rectangle the ANMF header announced (so a lying header cannot make it allocate more).
func decodeFrame(f webpFrame) (image.Image, error) {
	data := f.standalone()
	cfg, err := webp.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	if cfg.Width != f.rect.Dx() || cfg.Height != f.rect.Dy() {
		return nil, fmt.Errorf("bitstream is %dx%d, header says %dx%d", cfg.Width, cfg.Height, f.rect.Dx(), f.rect.Dy())
	}
	return webp.Decode(bytes.NewReader(data))
}

func writePNG(path string, img image.Image) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600) //nolint:gosec // inside the item's frames dir
	if err != nil {
		return err
	}
	if err := png.Encode(f, img); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Chmod(path, 0o600)
}
