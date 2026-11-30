// Package media is zdx's one implementation of local image pixel work:
// reading headers, bounded decoding, EXIF orientation, resizing, cropping,
// drawing marks, and re-encoding. Every surface that changes image pixels
// uses it: Go programs call it directly, and Rust calls it through the
// `zdx-go media` helper (cli), which reads one JSON request on stdin.
//
// The package holds no caller policy of its own beyond the named policies
// in policies.go. Each operation ports a former Rust implementation and
// keeps its rules: Fit (the provider and inline image clamp), PreparePhoto
// (photos sent with a chat's sendPhoto), Canonical (the copy of an image
// artifact that annotation marks refer to), and RenderMarks (those marks
// drawn for the agent). Encoders differ from the Rust ones, so bytes differ;
// dimensions, formats, and decisions are the same.
//
// Formats: PNG, JPEG, GIF (first frame), and WebP (an animated one's first
// frame on its canvas, as the Rust decoder read it). Every
// decode checks the header first and refuses an image whose decoded pixels
// would exceed a byte bound before any pixel is decoded.
package media

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/gif"
	"image/jpeg"
	"image/png"

	"golang.org/x/image/webp"
)

// Format is a raster format this package decodes.
type Format string

const (
	PNG  Format = "png"
	JPEG Format = "jpeg"
	GIF  Format = "gif"
	WebP Format = "webp"
)

// MIME is the format's MIME type.
func (f Format) MIME() string {
	if f == "" {
		return ""
	}
	return "image/" + string(f)
}

// DefaultMaxDecodedBytes bounds a decode when the caller sets no tighter
// limit: the allocation limit of the Rust image crate these operations
// replace (512 MiB).
const DefaultMaxDecodedBytes = 512 << 20

// ErrUnreadable is a file whose header or pixel data cannot be decoded.
var ErrUnreadable = errors.New("the image cannot be decoded")

// ErrTooLarge is an image whose decoded pixels exceed the decode bound.
var ErrTooLarge = errors.New("the image is too large to decode")

// formatOf names the decodable format from magic bytes, as the Rust image
// crate guesses it.
func formatOf(data []byte) Format {
	switch {
	case bytes.HasPrefix(data, []byte("\x89PNG\r\n\x1a\n")):
		return PNG
	case bytes.HasPrefix(data, []byte{0xff, 0xd8, 0xff}):
		return JPEG
	case bytes.HasPrefix(data, []byte("GIF87a")), bytes.HasPrefix(data, []byte("GIF89a")):
		return GIF
	case len(data) >= 12 && string(data[:4]) == "RIFF" && string(data[8:12]) == "WEBP":
		return WebP
	}
	return ""
}

// SniffMIME types data by its content, the way the file-type sniffing the
// Rust callers used does for the types that matter here. "" when unknown.
func SniffMIME(data []byte) string {
	n := len(data)
	switch {
	case n > 3 && data[0] == 0x89 && data[1] == 'P' && data[2] == 'N' && data[3] == 'G':
		return "image/png"
	case n > 2 && data[0] == 0xff && data[1] == 0xd8 && data[2] == 0xff:
		return "image/jpeg"
	case n > 2 && data[0] == 'G' && data[1] == 'I' && data[2] == 'F':
		return "image/gif"
	case n > 11 && string(data[8:12]) == "WEBP":
		return "image/webp"
	case n > 1 && data[0] == 'B' && data[1] == 'M':
		return "image/bmp"
	case n > 3 && (bytes.HasPrefix(data, []byte("II*\x00")) || bytes.HasPrefix(data, []byte("MM\x00*"))):
		return "image/tiff"
	case n > 3 && bytes.HasPrefix(data, []byte{0, 0, 1, 0}):
		return "image/vnd.microsoft.icon"
	case n > 3 && string(data[:4]) == "8BPS":
		return "image/vnd.adobe.photoshop"
	case n > 3 && string(data[:4]) == "%PDF":
		return "application/pdf"
	case n > 5 && string(data[:6]) == "<?xml ":
		return "text/xml"
	}
	if n > 11 && string(data[4:8]) == "ftyp" {
		switch string(data[8:12]) {
		case "avif", "avis":
			return "image/avif"
		case "heic", "heix", "hevc", "hevx", "heim", "heis", "mif1", "msf1":
			return "image/heif"
		}
	}
	if n > 1 && (bytes.HasPrefix(data, []byte{0xff, 0x0a}) || bytes.HasPrefix(data, []byte("\x00\x00\x00\x0cJXL \x0d\x0a\x87\x0a"))) {
		return "image/jxl"
	}
	return ""
}

// Header is what an image's header says, read without decoding pixels.
type Header struct {
	Format Format
	// Width and Height are the size as stored, before EXIF orientation.
	Width, Height int
	// Alpha: the decoded color type has an alpha channel (not whether any
	// pixel is transparent).
	Alpha bool
	// DecodedBytes is the size of the decoded pixel buffer.
	DecodedBytes uint64
}

// ReadHeader reads the format and size of data. ErrUnreadable when it is
// not a decodable format or its header cannot be read.
func ReadHeader(data []byte) (Header, error) {
	h := Header{Format: formatOf(data)}
	var cfg image.Config
	var err error
	switch h.Format {
	case PNG:
		cfg, err = png.DecodeConfig(bytes.NewReader(data))
		if err == nil && !pngHasImageData(data) {
			err = ErrUnreadable
		}
		if err == nil {
			h.Alpha, h.DecodedBytes = pngLayout(data, cfg)
		}
	case JPEG:
		cfg, err = jpeg.DecodeConfig(bytes.NewReader(data))
		if err == nil && !jpegHasScan(data) {
			err = ErrUnreadable
		}
		if err == nil {
			channels := uint64(3)
			if cfg.ColorModel == color.GrayModel {
				channels = 1
			}
			h.DecodedBytes = channels
		}
	case GIF:
		cfg, err = gif.DecodeConfig(bytes.NewReader(data))
		h.Alpha, h.DecodedBytes = true, 4
	case WebP:
		cfg, err = webp.DecodeConfig(bytes.NewReader(data))
		if err == nil {
			h.Alpha = webpAlpha(data)
			h.DecodedBytes = 3
			if h.Alpha {
				h.DecodedBytes = 4
			}
		}
	default:
		return Header{}, ErrUnreadable
	}
	if err != nil || cfg.Width <= 0 || cfg.Height <= 0 {
		return Header{}, ErrUnreadable
	}
	h.Width, h.Height = cfg.Width, cfg.Height
	if h.Format != PNG {
		h.DecodedBytes *= uint64(cfg.Width) * uint64(cfg.Height)
	}
	return h, nil
}

// pngLayout is whether a PNG decodes with alpha (an alpha color type, or a
// tRNS chunk, which decoders expand to alpha) and its decoded size.
func pngLayout(data []byte, cfg image.Config) (bool, uint64) {
	colorType := byte(6)
	depth := byte(8)
	if len(data) >= 29 {
		depth, colorType = data[24], data[25]
	}
	trns := false
	forEachPNGChunk(data, func(kind string, _ []byte) bool {
		if kind == "tRNS" {
			trns = true
		}
		return kind != "IDAT"
	})
	alpha := colorType == 4 || colorType == 6 || trns
	channels := map[byte]uint64{0: 1, 2: 3, 3: 3, 4: 2, 6: 4}[colorType]
	if trns && (colorType == 0 || colorType == 2 || colorType == 3) {
		channels++
	}
	if channels == 0 {
		channels = 4
	}
	perChannel := uint64(1)
	if depth == 16 && colorType != 3 {
		perChannel = 2
	}
	return alpha, channels * perChannel * uint64(cfg.Width) * uint64(cfg.Height)
}

// pngHasImageData: an IDAT chunk starts within data. The Rust decoder reads
// the metadata chunks up to it before it reports a size, so a file cut
// before its pixel data has no readable header there either.
func pngHasImageData(data []byte) bool {
	at := 8
	for at+8 <= len(data) {
		size := int(binary.BigEndian.Uint32(data[at:]))
		if string(data[at+4:at+8]) == "IDAT" {
			return true
		}
		if size < 0 || at+12+size > len(data) {
			return false
		}
		at += 12 + size
	}
	return false
}

// jpegHasScan: a start-of-scan marker follows the headers, which the Rust
// decoder needs before it reports a size.
func jpegHasScan(data []byte) bool {
	found := false
	walkJPEG(data, func(marker byte, _ []byte) bool {
		if marker == 0xda {
			found = true
		}
		return !found
	})
	return found
}

// forEachPNGChunk calls fn for each chunk after the signature until fn
// returns false or the data ends.
func forEachPNGChunk(data []byte, fn func(kind string, body []byte) bool) {
	at := 8
	for at+8 <= len(data) {
		size := int(binary.BigEndian.Uint32(data[at:]))
		kind := string(data[at+4 : at+8])
		start := at + 8
		if size < 0 || start+size > len(data) {
			return
		}
		if !fn(kind, data[start:start+size]) {
			return
		}
		at = start + size + 4
	}
}

// webpChunks returns the RIFF chunks of a WebP file in order.
type webpChunk struct {
	kind string
	body []byte
	// truncated: the chunk claims more bytes than the file has.
	truncated bool
}

func webpChunks(data []byte) []webpChunk {
	var chunks []webpChunk
	at := 12
	for at+8 <= len(data) {
		kind := string(data[at : at+4])
		size := int(binary.LittleEndian.Uint32(data[at+4:]))
		start := at + 8
		if size < 0 || start+size > len(data) {
			chunks = append(chunks, webpChunk{kind: kind, body: data[start:], truncated: true})
			return chunks
		}
		chunks = append(chunks, webpChunk{kind: kind, body: data[start : start+size]})
		at = start + size + size%2
	}
	return chunks
}

// webpAlpha is the WebP decoder's alpha flag: the VP8X alpha bit, or the
// VP8L header's alpha-is-used bit; a simple lossy file has none.
func webpAlpha(data []byte) bool {
	chunks := webpChunks(data)
	if len(chunks) == 0 {
		return false
	}
	first := chunks[0]
	switch first.kind {
	case "VP8X":
		return len(first.body) > 0 && first.body[0]&0x10 != 0
	case "VP8L":
		if len(first.body) >= 5 {
			header := binary.LittleEndian.Uint32(first.body[1:5])
			return (header>>28)&1 != 0
		}
	}
	return false
}

// decoded is an image decoded within bounds.
type decoded struct {
	Header
	img image.Image
}

// decode decodes data after checking its header against maxDecodedBytes
// (DefaultMaxDecodedBytes when 0). GIF gives its first frame on the logical
// screen.
func decode(data []byte, maxDecodedBytes uint64) (decoded, error) {
	h, err := ReadHeader(data)
	if err != nil {
		return decoded{}, err
	}
	if maxDecodedBytes == 0 {
		maxDecodedBytes = DefaultMaxDecodedBytes
	}
	if h.DecodedBytes > maxDecodedBytes {
		return decoded{}, ErrTooLarge
	}
	var img image.Image
	switch h.Format {
	case PNG:
		img, err = png.Decode(bytes.NewReader(data))
	case JPEG:
		img, err = jpeg.Decode(bytes.NewReader(data))
	case GIF:
		img, err = decodeGIF(data, h)
	case WebP:
		img, err = decodeWebP(data, h)
	}
	if err != nil {
		return decoded{}, fmt.Errorf("%w: %v", ErrUnreadable, err)
	}
	if b := img.Bounds(); b.Dx() != h.Width || b.Dy() != h.Height {
		return decoded{}, fmt.Errorf("%w: decoded size %dx%d differs from the header's %dx%d", ErrUnreadable, b.Dx(), b.Dy(), h.Width, h.Height)
	}
	return decoded{Header: h, img: img}, nil
}

func decodeGIF(data []byte, h Header) (image.Image, error) {
	frame, err := gif.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	if frame.Bounds() == image.Rect(0, 0, h.Width, h.Height) {
		return frame, nil
	}
	screen := image.NewNRGBA(image.Rect(0, 0, h.Width, h.Height))
	b := frame.Bounds().Intersect(screen.Bounds())
	for y := b.Min.Y; y < b.Max.Y; y++ {
		for x := b.Min.X; x < b.Max.X; x++ {
			screen.Set(x, y, frame.At(x, y))
		}
	}
	return screen, nil
}

// Decodable reports whether data fully decodes to pixels within
// DefaultMaxDecodedBytes. A valid header and magic bytes are not enough: a
// strict provider decoder rejects pixel data of the wrong size, which fails
// a whole turn.
func Decodable(data []byte) bool {
	_, err := decode(data, 0)
	return err == nil
}
