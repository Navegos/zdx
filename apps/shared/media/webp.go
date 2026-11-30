package media

import (
	"bytes"
	"encoding/binary"
	"errors"
	"image"

	"golang.org/x/image/webp"
)

// errWebPFrame is an animated WebP whose first frame cannot be read.
var errWebPFrame = errors.New("webp: the first animation frame cannot be read")

// decodeWebP decodes a still WebP, or the first frame of an animated one
// on its canvas, as the Rust decoder did: golang.org/x/image/webp reads
// still images only.
func decodeWebP(data []byte, h Header) (image.Image, error) {
	chunks := webpChunks(data)
	if len(chunks) == 0 || chunks[0].kind != "VP8X" || len(chunks[0].body) < 1 || chunks[0].body[0]&0x02 == 0 {
		img, err := webp.Decode(bytes.NewReader(data))
		if err != nil {
			return nil, err
		}
		return vp8RGB(img), nil
	}
	for _, c := range chunks[1:] {
		if c.kind == "ANMF" {
			if c.truncated {
				return nil, errWebPFrame
			}
			return firstFrame(c.body, h)
		}
	}
	return nil, errWebPFrame
}

// firstFrame decodes the first ANMF frame and places it on a canvas of the
// header's size, cleared to transparent black. The frame is blended onto
// the canvas unless its flags say not to, with the Rust decoder's
// non-premultiplied blend (exact for that empty canvas). A canvas without
// the VP8X alpha flag drops alpha, so uncovered pixels are black.
func firstFrame(anmf []byte, h Header) (image.Image, error) {
	if len(anmf) < 16 {
		return nil, errWebPFrame
	}
	u24 := func(b []byte) int { return int(b[0]) | int(b[1])<<8 | int(b[2])<<16 }
	x, y := u24(anmf[0:])*2, u24(anmf[3:])*2
	w, fh := u24(anmf[6:])+1, u24(anmf[9:])+1
	blend := anmf[15]&0x02 == 0
	if w > 16384 || fh > 16384 || x+w > h.Width || y+fh > h.Height {
		return nil, errWebPFrame
	}
	still, frameAlpha, err := stillWebP(anmf[16:], w, fh)
	if err != nil {
		return nil, err
	}
	frame, err := webp.Decode(bytes.NewReader(still))
	if err != nil {
		return nil, err
	}
	if b := frame.Bounds(); b.Dx() != w || b.Dy() != fh {
		return nil, errWebPFrame
	}
	src := toNRGBA(vp8RGB(frame))
	canvas := image.NewNRGBA(image.Rect(0, 0, h.Width, h.Height))
	for row := range fh {
		out := canvas.Pix[(y+row)*canvas.Stride+x*4:][:w*4]
		in := src.Pix[row*src.Stride:][:w*4]
		if !frameAlpha {
			copy(out, in)
			continue
		}
		for i := 0; i < len(in); i += 4 {
			if blend {
				blendOver(out[i:i+4], in[i:i+4])
			} else {
				copy(out[i:i+4], in[i:i+4])
			}
		}
	}
	if !h.Alpha {
		for i := 3; i < len(canvas.Pix); i += 4 {
			canvas.Pix[i] = 0xff
		}
	}
	return canvas, nil
}

// blendOver is image-webp's non-premultiplied src-over blend, in place on
// dst.
func blendOver(dst, src []uint8) {
	sa := uint32(src[3])
	if sa == 0 {
		return
	}
	div255 := func(v uint32) uint32 { return (((v + 0x80) >> 8) + v + 0x80) >> 8 }
	da := div255(uint32(dst[3]) * (255 - sa))
	ba := sa + da
	scale := (uint32(1) << 24) / ba
	for c := range 3 {
		dst[c] = uint8(((uint32(src[c])*sa + uint32(dst[c])*da) * scale) >> 24)
	}
	dst[3] = uint8(ba)
}

// stillWebP wraps one frame's bitstream (VP8L, VP8, or ALPH then VP8) as a
// still WebP file, and reports whether the frame carries alpha.
func stillWebP(frame []byte, w, h int) ([]byte, bool, error) {
	var parts []webpChunk
	for at := 0; at+8 <= len(frame) && len(parts) < 2; {
		size := int(binary.LittleEndian.Uint32(frame[at+4:]))
		if size < 0 || at+8+size > len(frame) {
			return nil, false, errWebPFrame
		}
		parts = append(parts, webpChunk{kind: string(frame[at : at+4]), body: frame[at+8 : at+8+size]})
		at += 8 + size + size%2
	}
	chunk := func(out []byte, c webpChunk) []byte {
		out = append(out, c.kind...)
		out = binary.LittleEndian.AppendUint32(out, uint32(len(c.body)))
		out = append(out, c.body...)
		if len(c.body)%2 == 1 {
			out = append(out, 0)
		}
		return out
	}
	body := []byte("WEBP")
	alpha := false
	switch {
	case len(parts) >= 1 && parts[0].kind == "VP8L":
		body, alpha = chunk(body, parts[0]), true
	case len(parts) >= 1 && parts[0].kind == "VP8 ":
		body = chunk(body, parts[0])
	case len(parts) == 2 && parts[0].kind == "ALPH" && parts[1].kind == "VP8 ":
		vp8x := make([]byte, 10)
		vp8x[0] = 0x10
		vp8x[4], vp8x[5], vp8x[6] = byte(w-1), byte((w-1)>>8), byte((w-1)>>16)
		vp8x[7], vp8x[8], vp8x[9] = byte(h-1), byte((h-1)>>8), byte((h-1)>>16)
		body = chunk(body, webpChunk{kind: "VP8X", body: vp8x})
		body = chunk(chunk(body, parts[0]), parts[1])
		alpha = true
	default:
		return nil, false, errWebPFrame
	}
	out := append([]byte("RIFF"), binary.LittleEndian.AppendUint32(nil, uint32(len(body)))...)
	return append(out, body...), alpha, nil
}

// vp8RGB converts a lossy frame from golang.org/x/image/webp to RGB as
// libwebp does by default: VP8 stores BT.601 limited-range YUV 4:2:0
// (image.YCbCr's JFIF full-range conversion shifts every colour), and
// chroma is upsampled with libwebp's "fancy" 9-3-3-1 filter. Lossless
// frames (already RGB) are returned as they are.
func vp8RGB(img image.Image) image.Image {
	var (
		yuv   *image.YCbCr
		alpha []uint8
		astr  int
	)
	switch m := img.(type) {
	case *image.YCbCr:
		yuv = m
	case *image.NYCbCrA:
		yuv, alpha, astr = &m.YCbCr, m.A, m.AStride
	default:
		return img
	}
	if yuv.SubsampleRatio != image.YCbCrSubsampleRatio420 || yuv.Rect.Min != (image.Point{}) {
		return img
	}
	w, h := yuv.Rect.Dx(), yuv.Rect.Dy()
	cw, ch := (w+1)/2, (h+1)/2
	out := image.NewNRGBA(image.Rect(0, 0, w, h))
	chroma := func(plane []uint8, x, y int) int32 {
		cx, cy := x/2, y/2
		nx, ny := cx-1+2*(x&1), cy-1+2*(y&1)
		nx, ny = min(max(nx, 0), cw-1), min(max(ny, 0), ch-1)
		at := func(i, j int) int32 { return int32(plane[j*yuv.CStride+i]) }
		return (9*at(cx, cy) + 3*at(nx, cy) + 3*at(cx, ny) + at(nx, ny) + 8) >> 4
	}
	for y := range h {
		row := out.Pix[y*out.Stride:]
		for x := range w {
			yy := int32(yuv.Y[y*yuv.YStride+x])
			u, v := chroma(yuv.Cb, x, y), chroma(yuv.Cr, x, y)
			p := row[4*x : 4*x+4 : 4*x+4]
			p[0] = vp8Clip(mulHi(yy, 19077) + mulHi(v, 26149) - 14234)
			p[1] = vp8Clip(mulHi(yy, 19077) - mulHi(u, 6419) - mulHi(v, 13320) + 8708)
			p[2] = vp8Clip(mulHi(yy, 19077) + mulHi(u, 33050) - 17685)
			p[3] = 0xff
			if alpha != nil {
				p[3] = alpha[y*astr+x]
			}
		}
	}
	return out
}

func mulHi(v, coeff int32) int32 { return (v * coeff) >> 8 }

// vp8Clip is libwebp's VP8Clip8: a 14-bit fixed-point value to a byte.
func vp8Clip(v int32) uint8 {
	if v&^16383 == 0 {
		return uint8(v >> 6)
	}
	if v < 0 {
		return 0
	}
	return 255
}
