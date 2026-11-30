package media

import (
	"errors"
	"image"
	"math"
	"strings"
)

// The canonical copy of an image artifact: one small, upright JPEG or PNG
// made from the original, which the Mini App shows as is and annotation
// marks are fractions of. The caller owns identity and caching (Rust
// core/artifact_feedback/canonical.rs); this is the pixel work.
const (
	// CanonicalMaxEdge is the copy's long edge: the inline image edge, so
	// the marked copy reaches the model without another resize.
	CanonicalMaxEdge = 1568
	// CanonicalMaxBytes leaves room under the 1 MiB inline limit for the
	// marked copy, which is re-encoded with the marks drawn on it.
	CanonicalMaxBytes = 768 * 1024
)

// canonicalQualities is the copy's JPEG ladder, highest first, before it
// shrinks further.
var canonicalQualities = []int{90, 80, 70}

// CanonicalLimits bound what is decoded. Both are required.
type CanonicalLimits struct {
	// MaxPixels bounds the stored size from the header, before decoding.
	MaxPixels uint64
	// MaxDecodedBytes bounds the decoded pixel buffer.
	MaxDecodedBytes uint64
}

// CanonicalCopy is a canonical copy and what it was made from.
type CanonicalCopy struct {
	Data []byte
	// MIME is image/jpeg, or image/png when the image uses transparency.
	MIME string
	// Width and Height: upright, at most CanonicalMaxEdge on the long edge.
	Width, Height int
	// SourceFormat is PNG, JPEG, or WebP.
	SourceFormat string
	// SourceWidth and SourceHeight are the original's size as stored.
	SourceWidth, SourceHeight int
	// SourceOrientation is the EXIF orientation applied (1 means none).
	SourceOrientation int
}

// CanonicalError is why no copy was made. Code is one of the Canonical*
// codes; the caller words the message.
type CanonicalError struct {
	Code string
	// What names an unsupported format: GIF, SVG, or "this kind of".
	What string
	// Width and Height are the stored size for CodeTooManyPixels.
	Width, Height int
	Err           error
}

const (
	CodeUnsupported    = "unsupported"
	CodeUnreadable     = "unreadable"
	CodeTooManyPixels  = "too_many_pixels"
	CodeTooMuchMemory  = "too_much_memory"
	CodeExifUnreadable = "exif_unreadable"
	CodeEncode         = "encode"
)

func (e *CanonicalError) Error() string {
	msg := "canonical copy: " + e.Code
	if e.What != "" {
		msg += " (" + e.What + ")"
	}
	if e.Err != nil {
		msg += ": " + e.Err.Error()
	}
	return msg
}

// canonicalFormat is the annotatable format of data, typed by its bytes.
func canonicalFormat(data []byte) (string, *CanonicalError) {
	switch SniffMIME(data) {
	case "image/png":
		return "PNG", nil
	case "image/jpeg":
		return "JPEG", nil
	case "image/webp":
		return "WebP", nil
	case "image/gif":
		return "", &CanonicalError{Code: CodeUnsupported, What: "GIF"}
	}
	head := data[:min(len(data), 1024)]
	if strings.Contains(strings.ToValidUTF8(string(head), "\uFFFD"), "<svg") {
		return "", &CanonicalError{Code: CodeUnsupported, What: "SVG"}
	}
	return "", &CanonicalError{Code: CodeUnsupported, What: "this kind of"}
}

// Canonical makes the canonical copy of an original within limits: the
// stored size is checked from the header, the EXIF orientation is read
// (strictly), the decoded size is checked, and only then are pixels
// decoded. The original is shrunk as stored with a box filter, then turned
// upright, so no full-size rotated buffer is made, and encoded within
// CanonicalMaxBytes: PNG when some pixel is not opaque and it fits, else
// JPEG down the ladder with transparency on white, halving the size when
// nothing fits.
func Canonical(data []byte, limits CanonicalLimits) (CanonicalCopy, error) {
	return canonical(data, limits, CanonicalMaxEdge, CanonicalMaxBytes)
}

func canonical(data []byte, limits CanonicalLimits, maxEdge, maxBytes int) (CanonicalCopy, error) {
	formatName, cerr := canonicalFormat(data)
	if cerr != nil {
		return CanonicalCopy{}, cerr
	}
	h, err := ReadHeader(data)
	if err != nil || h.Format.MIME() != SniffMIME(data) {
		return CanonicalCopy{}, &CanonicalError{Code: CodeUnreadable, Err: err}
	}
	if uint64(h.Width)*uint64(h.Height) > limits.MaxPixels {
		return CanonicalCopy{}, &CanonicalError{Code: CodeTooManyPixels, Width: h.Width, Height: h.Height}
	}
	o, err := orientation(data, h.Format, true)
	if err != nil {
		return CanonicalCopy{}, &CanonicalError{Code: CodeExifUnreadable, Err: err}
	}
	if h.DecodedBytes > limits.MaxDecodedBytes {
		return CanonicalCopy{}, &CanonicalError{Code: CodeTooMuchMemory}
	}
	d, err := decode(data, limits.MaxDecodedBytes)
	if err != nil {
		return CanonicalCopy{}, &CanonicalError{Code: CodeUnreadable, Err: err}
	}
	small := shrinkTo(d.img, maxEdge)
	if !h.Alpha {
		for i := 3; i < len(small.Pix); i += 4 {
			small.Pix[i] = 0xff
		}
	}
	upright := orient(small, o)
	out, mime, err := encodeCanonical(upright, h.Alpha, maxBytes)
	if err != nil {
		return CanonicalCopy{}, &CanonicalError{Code: CodeEncode, Err: err}
	}
	eh, err := ReadHeader(out)
	if err != nil {
		return CanonicalCopy{}, &CanonicalError{Code: CodeUnreadable, Err: err}
	}
	return CanonicalCopy{
		Data: out, MIME: mime, Width: eh.Width, Height: eh.Height,
		SourceFormat: formatName, SourceWidth: h.Width, SourceHeight: h.Height, SourceOrientation: o,
	}, nil
}

// shrinkTo is at most maxEdge on the long edge, never enlarged.
func shrinkTo(img image.Image, maxEdge int) *image.NRGBA {
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	long := max(w, h, 1)
	if long <= maxEdge {
		return toNRGBA(img)
	}
	scale := float64(maxEdge) / float64(long)
	fit := func(side int) int { return max(clampInt(math.Round(float64(side)*scale)), 1) }
	return thumbnail(img, fit(w), fit(h))
}

func encodeCanonical(pixels *image.NRGBA, alpha bool, maxBytes int) ([]byte, string, error) {
	for {
		if alpha && !opaque(pixels) {
			png, err := encodePNG(pixels)
			if err != nil {
				return nil, "", err
			}
			if len(png) <= maxBytes {
				return png, "image/png", nil
			}
		}
		flat := flatten(pixels)
		w, h := flat.Rect.Dx(), flat.Rect.Dy()
		for _, q := range canonicalQualities {
			jpg, err := encodeJPEG(flat, q)
			if err != nil {
				return nil, "", err
			}
			if len(jpg) <= maxBytes || (w <= 1 && h <= 1) {
				return jpg, "image/jpeg", nil
			}
		}
		pixels = thumbnail(pixels, max(w/2, 1), max(h/2, 1))
	}
}

// clampInt truncates v into [0, MaxUint32], as Rust's saturating cast does
// (NaN is 0).
func clampInt(v float64) int {
	switch {
	case math.IsNaN(v) || v <= 0:
		return 0
	case v >= math.MaxUint32:
		return math.MaxUint32
	}
	return int(v)
}

// IsCanonicalError reports whether err is a CanonicalError and returns it.
func IsCanonicalError(err error) (*CanonicalError, bool) {
	var ce *CanonicalError
	ok := errors.As(err, &ce)
	return ce, ok
}
