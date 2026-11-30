package media

import (
	"fmt"
	"image"
	"math"
	"os"
	"path/filepath"
	"strings"
)

// PhotoPolicy is what a chat's photo upload accepts. A photo that fits is
// sent as it is; anything else is center-cropped to MaxAspect, resized to
// MaxLongEdge, and re-encoded as JPEG down Qualities until it fits MaxBytes.
type PhotoPolicy struct {
	// Service names the chat service in errors.
	Service     string
	MaxLongEdge int
	// MaxAspect is the largest long-to-short edge ratio, a whole number.
	MaxAspect int
	MaxBytes  int
	Qualities []int
}

// Photo is a photo ready to upload.
type Photo struct {
	Data     []byte
	FileName string
	MIME     string
	// Changed: the bytes differ from the input (cropped, resized, or
	// re-encoded).
	Changed bool
}

// PreparePhotoFile reads path and prepares it under p, typed by its
// content (application/octet-stream when unknown).
func PreparePhotoFile(path string, p PhotoPolicy) (Photo, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return Photo{}, fmt.Errorf("read photo file %s: %w", path, err)
	}
	return PreparePhotoData(path, data, p)
}

// PreparePhotoData is PreparePhotoFile for the bytes of path, already
// read. The result is at most p.MaxBytes, or an error.
func PreparePhotoData(path string, data []byte, p PhotoPolicy) (Photo, error) {
	name := filepath.Base(path)
	if name == "." || name == string(filepath.Separator) || name == "" {
		name = "photo.png"
	}
	mime := SniffMIME(data)
	if mime == "" {
		mime = "application/octet-stream"
	}
	photo, err := PreparePhoto(data, name, mime, p)
	if err != nil {
		return Photo{}, fmt.Errorf("prepare photo for %s %s: %w", p.Service, path, err)
	}
	if len(photo.Data) > p.MaxBytes {
		return Photo{}, fmt.Errorf("photo exceeds %s limit (%d bytes > %d bytes)", p.Service, len(photo.Data), p.MaxBytes)
	}
	return photo, nil
}

// PreparePhoto prepares photo bytes under p; unchanged when they already
// fit or the header cannot be read. EXIF orientation is not applied, as in
// the Rust preparation it replaces.
func PreparePhoto(data []byte, fileName, mime string, p PhotoPolicy) (Photo, error) {
	unchanged := Photo{Data: data, FileName: fileName, MIME: mime}
	h, err := ReadHeader(data)
	if err != nil {
		return unchanged, nil
	}
	if !p.longEdgeTooLarge(h.Width, h.Height) && !p.aspectInvalid(h.Width, h.Height) &&
		len(data) <= p.MaxBytes && strings.EqualFold(mime, "image/jpeg") {
		return unchanged, nil
	}
	d, err := decode(data, 0)
	if err != nil {
		return Photo{}, fmt.Errorf("decode photo: %w", err)
	}
	pixels := toNRGBA(d.img)
	w, hh := pixels.Rect.Dx(), pixels.Rect.Dy()
	if p.aspectInvalid(w, hh) {
		pixels = p.cropToAspect(pixels)
		w, hh = pixels.Rect.Dx(), pixels.Rect.Dy()
	}
	if p.longEdgeTooLarge(w, hh) {
		scale := float64(p.MaxLongEdge) / float64(max(w, hh))
		nw := max(int(math.Floor(float64(w)*scale)), 1)
		nh := max(int(math.Floor(float64(hh)*scale)), 1)
		pixels = resizeExact(pixels, nw, nh, lanczos3)
	}
	var out []byte
	for _, q := range p.Qualities {
		out, err = encodeJPEG(pixels, q)
		if err != nil {
			return Photo{}, fmt.Errorf("encode resized photo: encode JPEG (quality %d): %w", q, err)
		}
		if len(out) <= p.MaxBytes {
			break
		}
	}
	return Photo{Data: out, FileName: jpegName(fileName), MIME: "image/jpeg", Changed: true}, nil
}

func (p PhotoPolicy) longEdgeTooLarge(w, h int) bool { return max(w, h) > p.MaxLongEdge }

func (p PhotoPolicy) aspectInvalid(w, h int) bool {
	short := min(w, h)
	if short == 0 {
		return true
	}
	return float64(max(w, h))/float64(short) > float64(p.MaxAspect)
}

func (p PhotoPolicy) cropToAspect(m *image.NRGBA) *image.NRGBA {
	w, h := m.Rect.Dx(), m.Rect.Dy()
	if w == 0 || h == 0 {
		return m
	}
	if w >= h {
		target := min(h*p.MaxAspect, w)
		if target == w {
			return m
		}
		return crop(m, (w-target)/2, 0, target, h)
	}
	target := min(w*p.MaxAspect, h)
	if target == h {
		return m
	}
	return crop(m, 0, (h-target)/2, w, target)
}

// jpegName swaps the extension for .jpg (photo.jpg without a stem).
func jpegName(name string) string {
	base := filepath.Base(name)
	if base == "." || base == "/" || base == "" || base == ".." {
		return "photo.jpg"
	}
	stem := base
	if i := strings.LastIndexByte(base, '.'); i > 0 {
		stem = base[:i]
	}
	return stem + ".jpg"
}
