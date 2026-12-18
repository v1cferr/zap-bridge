package bridge

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"image/png"
	"os"
	"path/filepath"
	"strings"

	"github.com/gen2brain/webp"
)

// StickerFrames is how many evenly spaced frames are extracted from an animated sticker.
const StickerFrames = 3

// maxStickerDecodeBytes bounds the memory decoding an animated sticker may take: every
// frame is decoded to a full RGBA canvas. A WhatsApp sticker (512x512, a few dozen
// frames) needs well under 100 MB.
const maxStickerDecodeBytes = 256 << 20

// webpAnimation is what the RIFF header of an animated WebP announces.
type webpAnimation struct {
	width, height int
	frames        int
}

// parseWebPAnimation walks the RIFF chunks of an animated WebP: the canvas size from
// VP8X and the number of ANMF (frame) chunks. It decodes no pixels.
func parseWebPAnimation(data []byte) (webpAnimation, error) {
	var a webpAnimation
	if len(data) < 12 || string(data[0:4]) != "RIFF" || string(data[8:12]) != "WEBP" {
		return a, errors.New("not a WebP file")
	}
	for off := 12; off+8 <= len(data); {
		fourCC := string(data[off : off+4])
		size := int(binary.LittleEndian.Uint32(data[off+4 : off+8]))
		body := off + 8
		if size < 0 || body+size > len(data) {
			return a, fmt.Errorf("truncated %s chunk", strings.TrimSpace(fourCC))
		}
		switch fourCC {
		case "VP8X":
			if size < 10 {
				return a, errors.New("short VP8X chunk")
			}
			c := data[body:]
			a.width = 1 + int(c[4]) | int(c[5])<<8 | int(c[6])<<16
			a.height = 1 + int(c[7]) | int(c[8])<<8 | int(c[9])<<16
		case "ANMF":
			a.frames++
		}
		off = body + size + size&1 // chunks are padded to an even size
	}
	if a.width == 0 || a.frames == 0 {
		return a, errors.New("not an animated WebP")
	}
	return a, nil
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
// PNG into <path without extension>.frames/, mode 0600 in a 0700 directory. Frames
// are fully composited (blending and disposal applied), so each one shows the whole
// sticker as it appears at that moment.
func extractStickerFrames(path string, n int) ([]string, error) {
	data, err := os.ReadFile(path) //nolint:gosec // a file this process wrote under the media dir
	if err != nil {
		return nil, err
	}
	info, err := parseWebPAnimation(data)
	if err != nil {
		return nil, err
	}
	if need := int64(info.width) * int64(info.height) * 4 * int64(info.frames); need > maxStickerDecodeBytes {
		return nil, fmt.Errorf("animation too large to decode: %dx%d, %d frames", info.width, info.height, info.frames)
	}
	anim, err := webp.DecodeAll(bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("decode animated webp: %w", err)
	}
	if len(anim.Image) == 0 {
		return nil, errors.New("decode animated webp: no frames")
	}
	dir := strings.TrimSuffix(path, filepath.Ext(path)) + ".frames"
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	if err := os.Chmod(dir, 0o700); err != nil { //nolint:gosec // 0700: directories need the execute bit
		return nil, err
	}
	var frames []string
	for i, idx := range pickFrames(len(anim.Image), n) {
		frame := filepath.Join(dir, fmt.Sprintf("%d.png", i))
		if err := writePNG(frame, anim.Image[idx]); err != nil {
			return nil, err
		}
		frames = append(frames, frame)
	}
	return frames, nil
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
