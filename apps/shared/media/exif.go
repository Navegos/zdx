package media

import (
	"bytes"
	"encoding/binary"
	"errors"
)

// errExifUnreadable is an EXIF block the file names but does not contain.
var errExifUnreadable = errors.New("the EXIF data cannot be read")

// exifChunk returns the raw EXIF block of data as the Rust decoders hand it
// over: the TIFF data after a JPEG APP1 `Exif\0\0` header (the last one
// before the scan), a PNG eXIf chunk before the image data, or a WebP EXIF
// chunk of an extended file as stored (some writers keep the `Exif\0\0`
// header there). nil when there is none.
func exifChunk(data []byte, format Format) ([]byte, error) {
	switch format {
	case JPEG:
		return jpegExif(data), nil
	case PNG:
		var exif []byte
		forEachPNGChunk(data, func(kind string, body []byte) bool {
			if kind == "eXIf" && exif == nil {
				exif = body
			}
			return kind != "IDAT"
		})
		return exif, nil
	case WebP:
		chunks := webpChunks(data)
		if len(chunks) == 0 || chunks[0].kind != "VP8X" {
			return nil, nil
		}
		for _, c := range chunks[1:] {
			if c.kind == "EXIF" {
				if c.truncated {
					return nil, errExifUnreadable
				}
				return c.body, nil
			}
		}
	}
	return nil, nil
}

func jpegExif(data []byte) []byte {
	var exif []byte
	walkJPEG(data, func(marker byte, body []byte) bool {
		if marker == 0xe1 && len(body) > 6 && bytes.HasPrefix(body, []byte("Exif\x00\x00")) {
			exif = body[6:]
		}
		return marker != 0xda
	})
	return exif
}

// walkJPEG calls fn with each marker segment from the start of data until
// fn returns false, the start of scan (passed with no body), the end, or a
// malformed segment.
func walkJPEG(data []byte, fn func(marker byte, body []byte) bool) {
	at := 2
	for at+2 <= len(data) {
		if data[at] != 0xff {
			return
		}
		marker := data[at+1]
		if marker == 0xff {
			at++
			continue
		}
		if marker == 0xd8 || marker == 0x01 || (marker >= 0xd0 && marker <= 0xd7) {
			at += 2
			continue
		}
		if marker == 0xda {
			fn(marker, nil)
			return
		}
		if marker == 0xd9 || at+4 > len(data) {
			return
		}
		length := int(binary.BigEndian.Uint16(data[at+2:]))
		if length < 2 || at+2+length > len(data) {
			return
		}
		if !fn(marker, data[at+4:at+2+length]) {
			return
		}
		at += 2 + length
	}
}

// orientationOf reads the EXIF orientation tag (1 to 8) from a TIFF block,
// exactly as the Rust image crate does: IFD0 only, a SHORT of count 1.
// 0 when absent or invalid.
func orientationOf(tiff []byte) int {
	if len(tiff) < 8 {
		return 0
	}
	var order binary.ByteOrder
	switch {
	case bytes.HasPrefix(tiff, []byte{'I', 'I', 42, 0}):
		order = binary.LittleEndian
	case bytes.HasPrefix(tiff, []byte{'M', 'M', 0, 42}):
		order = binary.BigEndian
	default:
		return 0
	}
	at := int(order.Uint32(tiff[4:]))
	if at < 0 || at+2 > len(tiff) {
		return 0
	}
	entries := int(order.Uint16(tiff[at:]))
	at += 2
	for range entries {
		if at+12 > len(tiff) {
			return 0
		}
		tag := order.Uint16(tiff[at:])
		kind := order.Uint16(tiff[at+2:])
		count := order.Uint32(tiff[at+4:])
		value := order.Uint16(tiff[at+8:])
		at += 12
		if tag == 0x112 && kind == 3 && count == 1 {
			if value >= 1 && value <= 8 {
				return int(value)
			}
			return 0
		}
	}
	return 0
}

// orientation is the EXIF orientation of data (1 when none). strict is the
// canonical copy's reading: a WebP block may carry the `Exif\0\0` header,
// and an EXIF block the file names but does not hold is an error. Without
// it, a block that cannot be read means no orientation, and a WebP block
// with the header is not understood, as in the Rust provider clamp.
func orientation(data []byte, format Format, strict bool) (int, error) {
	exif, err := exifChunk(data, format)
	if err != nil {
		if strict {
			return 0, err
		}
		return 1, nil
	}
	if strict && format == WebP {
		exif = bytes.TrimPrefix(exif, []byte("Exif\x00\x00"))
	}
	if o := orientationOf(exif); o != 0 {
		return o, nil
	}
	return 1, nil
}
