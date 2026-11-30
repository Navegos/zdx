package media

import (
	"bytes"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"math"
)

// readRow writes row y of img (relative to its bounds) as 8-bit
// non-premultiplied RGBA into dst (len 4*width), with fast paths for the
// types the decoders return.
func readRow(img image.Image, y int, dst []uint8) {
	b := img.Bounds()
	w := b.Dx()
	sy := b.Min.Y + y
	switch m := img.(type) {
	case *image.NRGBA:
		copy(dst, m.Pix[m.PixOffset(b.Min.X, sy):][:4*w])
	case *image.RGBA:
		src := m.Pix[m.PixOffset(b.Min.X, sy):][:4*w]
		for i := 0; i < len(src); i += 4 {
			a := src[i+3]
			switch a {
			case 0xff:
				copy(dst[i:i+4], src[i:i+4])
			case 0:
				dst[i], dst[i+1], dst[i+2], dst[i+3] = 0, 0, 0, 0
			default:
				dst[i] = uint8(uint32(src[i]) * 0xff / uint32(a))
				dst[i+1] = uint8(uint32(src[i+1]) * 0xff / uint32(a))
				dst[i+2] = uint8(uint32(src[i+2]) * 0xff / uint32(a))
				dst[i+3] = a
			}
		}
	case *image.Gray:
		src := m.Pix[m.PixOffset(b.Min.X, sy):][:w]
		for x, v := range src {
			dst[4*x], dst[4*x+1], dst[4*x+2], dst[4*x+3] = v, v, v, 0xff
		}
	case *image.YCbCr:
		ycbcrRow(m, b.Min.X, sy, w, dst)
	case *image.NYCbCrA:
		for x := range w {
			yi := m.YOffset(b.Min.X+x, sy)
			ci := m.COffset(b.Min.X+x, sy)
			r, g, bl := color.YCbCrToRGB(m.Y[yi], m.Cb[ci], m.Cr[ci])
			dst[4*x], dst[4*x+1], dst[4*x+2], dst[4*x+3] = r, g, bl, m.A[m.AOffset(b.Min.X+x, sy)]
		}
	case *image.CMYK:
		src := m.Pix[m.PixOffset(b.Min.X, sy):][:4*w]
		for x := range w {
			r, g, bl := color.CMYKToRGB(src[4*x], src[4*x+1], src[4*x+2], src[4*x+3])
			dst[4*x], dst[4*x+1], dst[4*x+2], dst[4*x+3] = r, g, bl, 0xff
		}
	case *image.Paletted:
		palette := make([][4]uint8, len(m.Palette))
		for i, c := range m.Palette {
			n := color.NRGBAModel.Convert(c).(color.NRGBA)
			palette[i] = [4]uint8{n.R, n.G, n.B, n.A}
		}
		src := m.Pix[m.PixOffset(b.Min.X, sy):][:w]
		for x, idx := range src {
			if int(idx) < len(palette) {
				copy(dst[4*x:4*x+4], palette[idx][:])
			} else {
				dst[4*x], dst[4*x+1], dst[4*x+2], dst[4*x+3] = 0, 0, 0, 0xff
			}
		}
	default:
		for x := range w {
			c := color.NRGBAModel.Convert(img.At(b.Min.X+x, sy)).(color.NRGBA)
			dst[4*x], dst[4*x+1], dst[4*x+2], dst[4*x+3] = c.R, c.G, c.B, c.A
		}
	}
}

// ycbcrRow is readRow for YCbCr without per-pixel offset math: one luma
// row, one chroma row, and the chroma step of the subsampling.
func ycbcrRow(m *image.YCbCr, x0, sy, w int, dst []uint8) {
	yRow := m.Y[(sy-m.Rect.Min.Y)*m.YStride+(x0-m.Rect.Min.X):]
	cy := sy - m.Rect.Min.Y
	if m.SubsampleRatio == image.YCbCrSubsampleRatio420 || m.SubsampleRatio == image.YCbCrSubsampleRatio440 {
		cy = sy/2 - m.Rect.Min.Y/2
	}
	half := m.SubsampleRatio == image.YCbCrSubsampleRatio420 || m.SubsampleRatio == image.YCbCrSubsampleRatio422
	if !half && m.SubsampleRatio != image.YCbCrSubsampleRatio444 && m.SubsampleRatio != image.YCbCrSubsampleRatio440 {
		for x := range w {
			yi, ci := m.YOffset(x0+x, sy), m.COffset(x0+x, sy)
			r, g, bl := color.YCbCrToRGB(m.Y[yi], m.Cb[ci], m.Cr[ci])
			dst[4*x], dst[4*x+1], dst[4*x+2], dst[4*x+3] = r, g, bl, 0xff
		}
		return
	}
	cRow := cy * m.CStride
	for x := range w {
		cx := x0 + x - m.Rect.Min.X
		if half {
			cx = (x0+x)/2 - m.Rect.Min.X/2
		}
		yy := int32(yRow[x]) * 0x10101
		cb := int32(m.Cb[cRow+cx]) - 128
		cr := int32(m.Cr[cRow+cx]) - 128
		d := dst[4*x : 4*x+4 : 4*x+4]
		d[0] = clampFixed(yy + 91881*cr)
		d[1] = clampFixed(yy - 22554*cb - 46802*cr)
		d[2] = clampFixed(yy + 116130*cb)
		d[3] = 0xff
	}
}

// clampFixed is image/color's 16.16 fixed-point clamp to a byte.
func clampFixed(v int32) uint8 {
	if uint32(v)&0xff000000 == 0 {
		return uint8(v >> 16)
	}
	return uint8(^(v >> 31))
}

// toNRGBA converts img to 8-bit non-premultiplied RGBA at the origin.
func toNRGBA(img image.Image) *image.NRGBA {
	b := img.Bounds()
	if m, ok := img.(*image.NRGBA); ok && b.Min == (image.Point{}) {
		return m
	}
	out := image.NewNRGBA(image.Rect(0, 0, b.Dx(), b.Dy()))
	for y := range b.Dy() {
		readRow(img, y, out.Pix[y*out.Stride:][:4*b.Dx()])
	}
	return out
}

func clone(m *image.NRGBA) *image.NRGBA {
	out := image.NewNRGBA(m.Rect)
	copy(out.Pix, m.Pix)
	return out
}

// fitDimensions is the Rust image crate's aspect-preserving size within
// (nw, nh): the largest that fits, rounded, at least 1. It enlarges an image
// smaller than the bounds, as Rust's `resize` does.
func fitDimensions(w, h, nw, nh int) (int, int) {
	wr := float64(nw) / float64(w)
	hr := float64(nh) / float64(h)
	ratio := math.Min(wr, hr)
	return max(int(math.Round(float64(w)*ratio)), 1), max(int(math.Round(float64(h)*ratio)), 1)
}

// filter is a resampling kernel with its support, as in the Rust image crate.
type filter struct {
	kernel  func(float32) float32
	support float32
}

var (
	nearest  = filter{kernel: func(float32) float32 { return 1 }, support: 0}
	triangle = filter{kernel: func(x float32) float32 {
		if a := float32(math.Abs(float64(x))); a < 1 {
			return 1 - a
		}
		return 0
	}, support: 1}
	lanczos3 = filter{kernel: func(x float32) float32 {
		if math.Abs(float64(x)) >= 3 {
			return 0
		}
		return sinc(x) * sinc(x/3)
	}, support: 3}
)

func sinc(t float32) float32 {
	if t == 0 {
		return 1
	}
	a := float64(t) * math.Pi
	return float32(math.Sin(a) / a)
}

// weights are the taps of one output sample: input index left.. and weights.
func weights(out, inSize int, ratio, sratio, support float32, f filter, ws []float32) (int, []float32) {
	center := (float32(out) + 0.5) * ratio
	left := int(math.Floor(float64(center - support)))
	left = min(max(left, 0), inSize-1)
	right := int(math.Ceil(float64(center + support)))
	right = min(max(right, left+1), inSize)
	center -= 0.5
	ws = ws[:0]
	var sum float32
	for i := left; i < right; i++ {
		w := f.kernel((float32(i) - center) / sratio)
		ws = append(ws, w)
		sum += w
	}
	if sum != 0 {
		for i := range ws {
			ws[i] /= sum
		}
	}
	return left, ws
}

// resizeExact resamples src to nw×nh with f, vertically then horizontally
// (the Rust image crate's order and sampling), without premultiplying alpha.
func resizeExact(src *image.NRGBA, nw, nh int, f filter) *image.NRGBA {
	w, h := src.Rect.Dx(), src.Rect.Dy()
	if nw == w && nh == h {
		return clone(src)
	}
	// Vertical pass into a w×nh float buffer.
	tmp := make([]float32, w*nh*4)
	ratio := float32(h) / float32(nh)
	sratio := max(ratio, 1)
	var ws []float32
	for oy := range nh {
		var top int
		top, ws = weights(oy, h, ratio, sratio, f.support*sratio, f, ws)
		row := tmp[oy*w*4 : (oy+1)*w*4]
		for i, wt := range ws {
			srcRow := src.Pix[(top+i)*src.Stride:][:w*4]
			for x := range w * 4 {
				row[x] += float32(srcRow[x]) * wt
			}
		}
	}
	out := image.NewNRGBA(image.Rect(0, 0, nw, nh))
	ratio = float32(w) / float32(nw)
	sratio = max(ratio, 1)
	for ox := range nw {
		var left int
		left, ws = weights(ox, w, ratio, sratio, f.support*sratio, f, ws)
		for y := range nh {
			row := tmp[y*w*4:]
			var r, g, b, a float32
			for i, wt := range ws {
				p := row[(left+i)*4:]
				r += p[0] * wt
				g += p[1] * wt
				b += p[2] * wt
				a += p[3] * wt
			}
			o := out.Pix[y*out.Stride+ox*4:]
			o[0], o[1], o[2], o[3] = clamp8(r), clamp8(g), clamp8(b), clamp8(a)
		}
	}
	return out
}

func clamp8(v float32) uint8 {
	switch {
	case v <= 0:
		return 0
	case v >= 255:
		return 255
	}
	return uint8(math.Round(float64(v)))
}

// thumbnail shrinks src to nw×nh with the Rust image crate's box filter:
// each output pixel is the rounded mean of the source block it covers, and
// rows are read one at a time, so no full-size intermediate is made.
// Neither side may be enlarged.
func thumbnail(src image.Image, nw, nh int) *image.NRGBA {
	b := src.Bounds()
	w, h := b.Dx(), b.Dy()
	out := image.NewNRGBA(image.Rect(0, 0, nw, nh))
	xr := float32(w) / float32(nw)
	yr := float32(h) / float32(nh)
	lefts := make([]int, nw+1)
	for ox := range nw {
		lefts[ox] = min(int(math.Ceil(float64(float32(ox)*xr))), w-1)
	}
	rights := make([]int, nw)
	for ox := range nw {
		rights[ox] = min(max(int(math.Ceil(float64(float32(ox)*xr+xr))), lefts[ox]+1), w)
	}
	row := make([]uint8, 4*w)
	sums := make([]uint64, 4*nw)
	for oy := range nh {
		bottom := min(int(math.Ceil(float64(float32(oy)*yr))), h-1)
		top := min(max(int(math.Ceil(float64(float32(oy)*yr+yr))), bottom+1), h)
		clear(sums)
		for y := bottom; y < top; y++ {
			readRow(src, y, row)
			for ox := range nw {
				s := sums[4*ox:]
				for x := lefts[ox]; x < rights[ox]; x++ {
					p := row[4*x:]
					s[0] += uint64(p[0])
					s[1] += uint64(p[1])
					s[2] += uint64(p[2])
					s[3] += uint64(p[3])
				}
			}
		}
		o := out.Pix[oy*out.Stride:]
		for ox := range nw {
			n := uint64((rights[ox] - lefts[ox]) * (top - bottom))
			for c := range 4 {
				o[4*ox+c] = uint8(min((sums[4*ox+c]+n/2)/n, 255))
			}
		}
	}
	return out
}

// orient applies EXIF orientation o (1 to 8) as the Rust image crate does.
func orient(src *image.NRGBA, o int) *image.NRGBA {
	if o <= 1 || o > 8 {
		return src
	}
	w, h := src.Rect.Dx(), src.Rect.Dy()
	dw, dh := w, h
	if o >= 5 {
		dw, dh = h, w
	}
	out := image.NewNRGBA(image.Rect(0, 0, dw, dh))
	for dy := range dh {
		for dx := range dw {
			var sx, sy int
			switch o {
			case 2:
				sx, sy = w-1-dx, dy
			case 3:
				sx, sy = w-1-dx, h-1-dy
			case 4:
				sx, sy = dx, h-1-dy
			case 5:
				sx, sy = dy, dx
			case 6:
				sx, sy = dy, h-1-dx
			case 7:
				sx, sy = w-1-dy, h-1-dx
			case 8:
				sx, sy = w-1-dy, dx
			}
			copy(out.Pix[dy*out.Stride+dx*4:][:4], src.Pix[sy*src.Stride+sx*4:][:4])
		}
	}
	return out
}

// crop copies the region (x, y, w, h) of src.
func crop(src *image.NRGBA, x, y, w, h int) *image.NRGBA {
	out := image.NewNRGBA(image.Rect(0, 0, w, h))
	for row := range h {
		copy(out.Pix[row*out.Stride:][:4*w], src.Pix[(y+row)*src.Stride+x*4:][:4*w])
	}
	return out
}

// flatten blends transparency onto white, in place on a copy.
func flatten(src *image.NRGBA) *image.NRGBA {
	out := clone(src)
	for i := 0; i < len(out.Pix); i += 4 {
		a := uint32(out.Pix[i+3])
		if a == 0xff {
			continue
		}
		for c := range 3 {
			out.Pix[i+c] = uint8((uint32(out.Pix[i+c])*a + 255*(255-a)) / 255)
		}
		out.Pix[i+3] = 0xff
	}
	return out
}

// opaque reports whether every pixel has full alpha.
func opaque(m *image.NRGBA) bool {
	for i := 3; i < len(m.Pix); i += 4 {
		if m.Pix[i] != 0xff {
			return false
		}
	}
	return true
}

// encodeJPEG encodes the color channels of m and ignores alpha (the Rust
// encoder's handling of RGBA input); callers flatten first when they want
// transparency on white.
func encodeJPEG(m *image.NRGBA, quality int) ([]byte, error) {
	rgba := &image.RGBA{Pix: make([]uint8, len(m.Pix)), Stride: m.Stride, Rect: m.Rect}
	copy(rgba.Pix, m.Pix)
	for i := 3; i < len(rgba.Pix); i += 4 {
		rgba.Pix[i] = 0xff
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, rgba, &jpeg.Options{Quality: quality}); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func encodePNG(m *image.NRGBA) ([]byte, error) {
	var buf bytes.Buffer
	if err := png.Encode(&buf, m); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}
