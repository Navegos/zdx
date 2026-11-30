package media

import (
	"errors"
	"image"
)

// FitResult is an image made to fit an edge and byte limit.
type FitResult struct {
	// Data and MIME are set when the image was re-encoded.
	Data []byte
	MIME string
}

// Fit re-encodes data when either edge exceeds maxEdge or it is larger than
// maxBytes; ok is false when it already fits or cannot be decoded (the
// caller checks Decodable on the bytes it ends up sending).
//
// EXIF orientation is applied before re-encoding, since the new bytes
// carry no EXIF. The result is resized to fit maxEdge×maxEdge preserving
// aspect ratio; like the Rust clamp it replaces, an image within the edge
// but over the byte budget is scaled to the edge limit, which can enlarge
// it. A color type with alpha tries PNG first; otherwise, or when the PNG is
// over budget, JPEG at qualities 90, 75, then 60 (alpha dropped, not
// flattened). When nothing fits, the edge is halved and the ladder tried
// again, so both bounds are hard.
func Fit(data []byte, maxEdge, maxBytes int) (FitResult, bool) {
	h, err := ReadHeader(data)
	if err != nil {
		return FitResult{}, false
	}
	if h.Width <= maxEdge && h.Height <= maxEdge && len(data) <= maxBytes {
		return FitResult{}, false
	}
	d, err := decode(data, 0)
	if err != nil {
		return FitResult{}, false
	}
	o, _ := orientation(data, h.Format, false)
	pixels := orient(toNRGBA(d.img), o)
	out, mime, err := encodeWithin(pixels, h.Alpha, maxEdge, maxBytes)
	if err != nil {
		return FitResult{}, false
	}
	return FitResult{Data: out, MIME: mime}, true
}

// fitQualities is the JPEG ladder of Fit. 90 keeps screenshot text
// legible; the lower rungs only engage for near-incompressible content.
var fitQualities = []int{90, 75, 60}

var errNoFit = errors.New("the image cannot be encoded within the budget")

func encodeWithin(pixels *image.NRGBA, alpha bool, maxEdge, maxBytes int) ([]byte, string, error) {
	edge := maxEdge
	w, h := pixels.Rect.Dx(), pixels.Rect.Dy()
	for {
		resized := pixels
		if nw, nh := fitDimensions(w, h, edge, edge); nw != w || nh != h {
			resized = resizeExact(pixels, nw, nh, triangle)
		}
		if alpha {
			png, err := encodePNG(resized)
			if err != nil {
				return nil, "", err
			}
			if len(png) <= maxBytes {
				return png, "image/png", nil
			}
		}
		for _, q := range fitQualities {
			jpg, err := encodeJPEG(resized, q)
			if err != nil {
				return nil, "", err
			}
			if len(jpg) <= maxBytes {
				return jpg, "image/jpeg", nil
			}
		}
		if edge == 1 {
			return nil, "", errNoFit
		}
		edge = max(edge/2, 1)
	}
}
