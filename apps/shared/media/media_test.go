package media

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"image"
	"image/color"
	"image/gif"
	"image/jpeg"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tallesborges/zdx/apps/shared/sandbox"
)

func TestMain(m *testing.M) { os.Exit(sandbox.Main(m.Run)) }

func encodePNGOf(t *testing.T, img image.Image) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func encodeJPEGOf(t *testing.T, img image.Image) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 90}); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func solid(w, h int, c color.NRGBA) *image.NRGBA {
	m := image.NewNRGBA(image.Rect(0, 0, w, h))
	for i := 0; i < len(m.Pix); i += 4 {
		m.Pix[i], m.Pix[i+1], m.Pix[i+2], m.Pix[i+3] = c.R, c.G, c.B, c.A
	}
	return m
}

func opaqueRGB(w, h int) *image.RGBA {
	m := image.NewRGBA(image.Rect(0, 0, w, h))
	for i := 3; i < len(m.Pix); i += 4 {
		m.Pix[i] = 0xff
	}
	return m
}

func noise(w, h int, seed uint32) *image.RGBA {
	m := opaqueRGB(w, h)
	for i := 0; i < len(m.Pix); i += 4 {
		seed = seed*1_664_525 + 1_013_904_223
		m.Pix[i], m.Pix[i+1], m.Pix[i+2] = uint8(seed>>16), uint8(seed>>8), uint8(seed)
	}
	return m
}

// gradient is a photo-like image whose top-left corner is red and
// bottom-left blue, so orientation shows in the pixels.
func gradient(w, h int) *image.RGBA {
	m := opaqueRGB(w, h)
	for y := range h {
		for x := range w {
			i := m.PixOffset(x, y)
			m.Pix[i] = uint8(255 - 255*y/h)
			m.Pix[i+1] = uint8(255 * x / w / 4)
			m.Pix[i+2] = uint8(255 * y / h)
		}
	}
	return m
}

func tiffOrientation(o uint16) []byte {
	t := []byte("II*\x00")
	t = binary.LittleEndian.AppendUint32(t, 8)
	t = binary.LittleEndian.AppendUint16(t, 1)
	t = binary.LittleEndian.AppendUint16(t, 0x112)
	t = binary.LittleEndian.AppendUint16(t, 3)
	t = binary.LittleEndian.AppendUint32(t, 1)
	t = binary.LittleEndian.AppendUint16(t, o)
	t = binary.LittleEndian.AppendUint16(t, 0)
	return binary.LittleEndian.AppendUint32(t, 0)
}

func withJPEGOrientation(jpg []byte, o uint16) []byte {
	app1 := append([]byte("Exif\x00\x00"), tiffOrientation(o)...)
	out := append([]byte{}, jpg[:2]...)
	out = append(out, 0xff, 0xe1)
	out = binary.BigEndian.AppendUint16(out, uint16(len(app1)+2))
	out = append(out, app1...)
	return append(out, jpg[2:]...)
}

func dims(t *testing.T, data []byte) (int, int) {
	t.Helper()
	h, err := ReadHeader(data)
	if err != nil {
		t.Fatalf("read header: %v", err)
	}
	return h.Width, h.Height
}

func testdata(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestFitLeavesImagesWithinTheLimitUntouched(t *testing.T) {
	t.Parallel()
	for _, size := range [][2]int{{150, 100}, {edge, edge}} {
		if _, ok := Fit(encodePNGOf(t, opaqueRGB(size[0], size[1])), edge, budget); ok {
			t.Errorf("%v: re-encoded an image that fits", size)
		}
	}
}

// The other Fit tests use small limits: the rules do not depend on size,
// and these pixel loops are slow under the race detector.
const edge, budget = 200, 1 << 20

func TestFitClampsATallScreenshotAndKeepsTheAspectRatio(t *testing.T) {
	t.Parallel()
	fit, ok := Fit(encodePNGOf(t, opaqueRGB(60, 600)), edge, budget)
	if !ok || fit.MIME != "image/jpeg" {
		t.Fatalf("got %v %q", ok, fit.MIME)
	}
	if w, h := dims(t, fit.Data); w != 20 || h != 200 {
		t.Fatalf("got %dx%d, want 20x200", w, h)
	}
	fit, _ = Fit(encodePNGOf(t, opaqueRGB(300, 100)), edge, budget)
	if w, h := dims(t, fit.Data); w != 200 || h != 67 {
		t.Fatalf("wide: got %dx%d, want 200x67", w, h)
	}
}

func TestFitKeepsIncompressibleContentUnderTheByteBudget(t *testing.T) {
	t.Parallel()
	const small = 30_000
	fit, ok := Fit(encodePNGOf(t, noise(220, 220, 12_345)), edge, small)
	if !ok || fit.MIME != "image/jpeg" || len(fit.Data) > small {
		t.Fatalf("got %v %q %d bytes", ok, fit.MIME, len(fit.Data))
	}
}

func TestFitKeepsAlphaLosslessWhenItFits(t *testing.T) {
	t.Parallel()
	fit, ok := Fit(encodePNGOf(t, solid(300, 50, color.NRGBA{})), edge, budget)
	if !ok || fit.MIME != "image/png" {
		t.Fatalf("got %v %q", ok, fit.MIME)
	}
	if w, _ := dims(t, fit.Data); w != edge {
		t.Fatalf("width %d", w)
	}
}

func TestFitShrinksBelowTheEdgeWhenQualityAloneCannotFit(t *testing.T) {
	t.Parallel()
	out, mime, err := encodeWithin(toNRGBA(noise(200, 200, 99)), false, 200, 3_000)
	if err != nil || mime != "image/jpeg" || len(out) > 3_000 {
		t.Fatalf("got %v %q %d bytes", err, mime, len(out))
	}
	if w, h := dims(t, out); w >= 200 || h >= 200 {
		t.Fatalf("got %dx%d, want a shrink below 200", w, h)
	}
}

func TestFitReEncodesAnImageWithinTheEdgeButOverTheBudget(t *testing.T) {
	t.Parallel()
	source := encodePNGOf(t, noise(80, 80, 7))
	const small = 12_000
	if len(source) <= small {
		t.Fatal("fixture too small")
	}
	fit, ok := Fit(source, 100, small)
	if !ok || fit.MIME != "image/jpeg" || len(fit.Data) > small {
		t.Fatalf("got %v %q %d bytes", ok, fit.MIME, len(fit.Data))
	}
}

func TestFitAppliesEXIFOrientation(t *testing.T) {
	t.Parallel()
	jpg := withJPEGOrientation(encodeJPEGOf(t, gradient(300, 100)), 6)
	fit, ok := Fit(jpg, edge, budget)
	if !ok {
		t.Fatal("not re-encoded")
	}
	if w, h := dims(t, fit.Data); w != 67 || h != 200 {
		t.Fatalf("got %dx%d, want 67x200 (turned upright)", w, h)
	}
	// Orientation 6 turns the red top edge to the right.
	img, _ := jpeg.Decode(bytes.NewReader(fit.Data))
	r, _, b, _ := img.At(64, 100).RGBA()
	if r>>8 < 200 || b>>8 > 60 {
		t.Fatalf("right edge is %d,%d (want red)", r>>8, b>>8)
	}
}

func TestDecodableRequiresAFullPixelDecode(t *testing.T) {
	t.Parallel()
	small := encodePNGOf(t, opaqueRGB(4, 4))
	if !Decodable(small) {
		t.Fatal("a valid PNG must decode")
	}
	if Decodable([]byte("not an image at all")) {
		t.Fatal("garbage decodes")
	}
	if Decodable(small[:33]) {
		t.Fatal("a header without pixel data decodes")
	}
	jpg := encodeJPEGOf(t, noise(64, 64, 1))
	if Decodable(jpg[:len(jpg)/2]) {
		t.Fatal("a truncated JPEG decodes")
	}
	if _, ok := Fit([]byte("not an image at all"), edge, budget); ok {
		t.Fatal("garbage was re-encoded")
	}
}

func TestDecodeRefusesPixelsOverTheBoundFromTheHeader(t *testing.T) {
	t.Parallel()
	data := encodePNGOf(t, opaqueRGB(100, 100))
	if _, err := decode(data, 100*100*3-1); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("got %v, want ErrTooLarge", err)
	}
}

func TestDecodesTheWebPFormats(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		alpha bool
	}{{"tiny_180x90.webp", false}, {"tiny_alpha_240x120.webp", true}, {"tiny_exif_o8_180x90.webp", false}} {
		data := testdata(t, tc.name)
		h, err := ReadHeader(data)
		if err != nil || h.Format != WebP || h.Alpha != tc.alpha {
			t.Errorf("%s: %+v %v", tc.name, h, err)
		}
		if !Decodable(data) {
			t.Errorf("%s does not decode", tc.name)
		}
	}
}

func TestGIFDecodesItsFirstFrameWithAlpha(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	frame := image.NewPaletted(image.Rect(0, 0, 30, 20), []color.Color{color.Black, color.White})
	if err := gif.Encode(&buf, frame, nil); err != nil {
		t.Fatal(err)
	}
	h, err := ReadHeader(buf.Bytes())
	if err != nil || h.Format != GIF || !h.Alpha || !Decodable(buf.Bytes()) {
		t.Fatalf("%+v %v", h, err)
	}
}

func TestPreparePhotoKeepsAFittingJPEGAndReEncodesTheRest(t *testing.T) {
	t.Parallel()
	small := encodeJPEGOf(t, opaqueRGB(64, 32))
	kept, err := PreparePhoto(small, "a.jpg", "image/jpeg", TelegramPhoto)
	if err != nil || kept.Changed || !bytes.Equal(kept.Data, small) {
		t.Fatalf("kept: %+v %v", kept.Changed, err)
	}
	// TelegramPhoto with a 192 px edge: the rules do not depend on size.
	policy := TelegramPhoto
	policy.MaxLongEdge = 192
	fitted, err := PreparePhoto(encodePNGOf(t, opaqueRGB(400, 100)), "wide.png", "image/png", policy)
	if err != nil || !fitted.Changed || fitted.MIME != "image/jpeg" || fitted.FileName != "wide.jpg" {
		t.Fatalf("fitted: %+v %v", fitted, err)
	}
	if w, h := dims(t, fitted.Data); w != 192 || h != 48 {
		t.Fatalf("got %dx%d, want 192x48", w, h)
	}
	// Past 20:1 it is center-cropped first: 420x10 -> 200x10 -> 192x9.
	pano, err := PreparePhoto(encodePNGOf(t, opaqueRGB(420, 10)), "pano.png", "image/png", policy)
	if err != nil {
		t.Fatal(err)
	}
	if w, h := dims(t, pano.Data); w != 192 || h != 9 {
		t.Fatalf("panorama: got %dx%d, want 192x9", w, h)
	}
	// A photo that fits but is not a JPEG is re-encoded at its size.
	png, err := PreparePhoto(encodePNGOf(t, opaqueRGB(64, 32)), "a.png", "image/png", TelegramPhoto)
	if err != nil || !png.Changed || png.MIME != "image/jpeg" {
		t.Fatalf("png: %+v %v", png, err)
	}
	unreadable, err := PreparePhoto([]byte("text"), "notes.txt", "text/plain", TelegramPhoto)
	if err != nil || unreadable.Changed || unreadable.MIME != "text/plain" {
		t.Fatalf("unreadable: %+v %v", unreadable, err)
	}
}

func TestPreparePhotoFileTypesByContentAndNamesTheFile(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "shot.jpeg")
	if err := os.WriteFile(path, encodePNGOf(t, opaqueRGB(10, 10)), 0o600); err != nil {
		t.Fatal(err)
	}
	photo, err := PreparePhotoFile(path, TelegramPhoto)
	if err != nil || !photo.Changed || photo.FileName != "shot.jpg" {
		t.Fatalf("%+v %v", photo, err)
	}
	if _, err := PreparePhotoFile(filepath.Join(dir, "missing.png"), TelegramPhoto); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("got %v", err)
	}
	if name := jpegName("archive.tar.png"); name != "archive.tar.jpg" {
		t.Fatal(name)
	}
	if name := jpegName(".."); name != "photo.jpg" {
		t.Fatal(name)
	}
}

var canonicalLimits = CanonicalLimits{MaxPixels: 40_000_000, MaxDecodedBytes: 160_000_000}

func TestCanonicalTurnsACameraPhotoUprightAndShrinksIt(t *testing.T) {
	t.Parallel()
	// A 157 px edge instead of 1568: the rules do not depend on size.
	jpg := withJPEGOrientation(encodeJPEGOf(t, gradient(400, 300)), 6)
	c, err := canonical(jpg, canonicalLimits, 157, CanonicalMaxBytes)
	if err != nil {
		t.Fatal(err)
	}
	if c.Width != 118 || c.Height != 157 || c.SourceOrientation != 6 || c.SourceWidth != 400 || c.SourceHeight != 300 || c.SourceFormat != "JPEG" || c.MIME != "image/jpeg" {
		t.Fatalf("%+v", c)
	}
	// Orientation 6 turns the red top edge to the right.
	img, _ := jpeg.Decode(bytes.NewReader(c.Data))
	if r, _, b, _ := img.At(115, 78).RGBA(); r>>8 < 200 || b>>8 > 60 {
		t.Fatalf("right edge %d,%d", r>>8, b>>8)
	}
	// Within the edge, the copy keeps the original's size.
	c, err = Canonical(encodeJPEGOf(t, gradient(300, 200)), canonicalLimits)
	if err != nil || c.Width != 300 || c.Height != 200 || len(c.Data) > CanonicalMaxBytes {
		t.Fatalf("%+v %v", c, err)
	}
}

func TestCanonicalReadsWebPOrientationWithOrWithoutTheExifHeader(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"tiny_exif_o8_180x90.webp", "tiny_exif_prefixed_o8_180x90.webp"} {
		c, err := Canonical(testdata(t, name), canonicalLimits)
		if err != nil || c.SourceOrientation != 8 || c.Width != 90 || c.Height != 180 || c.SourceFormat != "WebP" {
			t.Errorf("%s: %+v %v", name, c, err)
		}
	}
	// The provider clamp reads the WebP block as the Rust decoder did: the
	// header hides the orientation there.
	if o, _ := orientation(testdata(t, "tiny_exif_prefixed_o8_180x90.webp"), WebP, false); o != 1 {
		t.Fatalf("lenient orientation %d", o)
	}
}

func TestCanonicalKeepsTransparencyOnlyWhenUsed(t *testing.T) {
	t.Parallel()
	transparent := solid(300, 200, color.NRGBA{})
	for x := range 100 {
		transparent.SetNRGBA(x, 10, color.NRGBA{20, 120, 20, 255})
	}
	c, err := Canonical(encodePNGOf(t, transparent), canonicalLimits)
	if err != nil || c.MIME != "image/png" {
		t.Fatalf("%q %v", c.MIME, err)
	}
	c, err = Canonical(encodePNGOf(t, opaqueRGB(300, 200)), canonicalLimits)
	if err != nil || c.MIME != "image/jpeg" || c.Width != 300 {
		t.Fatalf("opaque: %+v %v", c, err)
	}
}

func TestCanonicalRefusesWhatItCannotAnnotate(t *testing.T) {
	t.Parallel()
	var gifBuf bytes.Buffer
	_ = gif.Encode(&gifBuf, image.NewPaletted(image.Rect(0, 0, 4, 4), []color.Color{color.Black}), nil)
	svg := []byte(`<?xml version="1.0"?><svg xmlns="http://www.w3.org/2000/svg"/>`)
	header := encodePNGOf(t, opaqueRGB(1, 1))
	binary.BigEndian.PutUint32(header[16:], 10000)
	binary.BigEndian.PutUint32(header[20:], 10000)
	binary.BigEndian.PutUint32(header[29:], crc32.ChecksumIEEE(header[12:29]))
	for _, tc := range []struct {
		name string
		data []byte
		code string
		what string
	}{
		{"gif", gifBuf.Bytes(), CodeUnsupported, "GIF"},
		{"svg", svg, CodeUnsupported, "SVG"},
		{"text", []byte("plain"), CodeUnsupported, "this kind of"},
		{"header only", encodePNGOf(t, opaqueRGB(4, 4))[:33], CodeUnreadable, ""},
		{"100 MP", header, CodeTooManyPixels, ""},
	} {
		_, err := Canonical(tc.data, canonicalLimits)
		ce, ok := IsCanonicalError(err)
		if !ok || ce.Code != tc.code || ce.What != tc.what {
			t.Errorf("%s: got %v", tc.name, err)
		}
	}
	_, err := Canonical(encodePNGOf(t, opaqueRGB(100, 100)), CanonicalLimits{MaxPixels: 40_000_000, MaxDecodedBytes: 100})
	if ce, _ := IsCanonicalError(err); ce == nil || ce.Code != CodeTooMuchMemory {
		t.Fatalf("got %v", err)
	}
}

func TestCanonicalRefusesAnExifBlockTheFileDoesNotHold(t *testing.T) {
	t.Parallel()
	data := append([]byte{}, testdata(t, "tiny_exif_o8_180x90.webp")...)
	at := bytes.LastIndex(data, []byte("EXIF"))
	binary.LittleEndian.PutUint32(data[at+4:], 1<<20)
	_, err := Canonical(data, canonicalLimits)
	if ce, _ := IsCanonicalError(err); ce == nil || ce.Code != CodeExifUnreadable {
		t.Fatalf("got %v", err)
	}
}

func TestCanonicalKeepsIncompressibleCopiesUnderBudget(t *testing.T) {
	t.Parallel()
	const small = 8_000
	c, err := canonical(encodeJPEGOf(t, noise(240, 180, 5)), canonicalLimits, 157, small)
	if err != nil || len(c.Data) > small || max(c.Width, c.Height) > 157 {
		t.Fatalf("%d bytes %dx%d %v", len(c.Data), c.Width, c.Height, err)
	}
}

func TestMarksAreDrawnWhereTheFractionsPoint(t *testing.T) {
	t.Parallel()
	copyBytes := encodeJPEGOf(t, opaqueRGB(400, 200))
	images, err := RenderMarks(copyBytes, "image/jpeg", 400, 200, []Mark{{Note: 1, Pin: &Point{X: 0.25, Y: 0.5}}})
	if err != nil {
		t.Fatal(err)
	}
	if len(images) != 2 || images[0].Note != 0 || images[0].Ext != "jpg" || images[1].Note != 1 || images[1].Ext != "jpg" {
		t.Fatalf("%+v", images)
	}
	overview, err := jpeg.Decode(bytes.NewReader(images[0].Data))
	if err != nil {
		t.Fatal(err)
	}
	if b := overview.Bounds(); b.Dx() != 400 || b.Dy() != 200 {
		t.Fatalf("overview %v", b)
	}
	// 10.5 px left of the pin is inside the red ring (4.5 to 7 units of
	// 2 px); the pin's own pixel stays visible.
	r, g, _, _ := overview.At(100-11, 100).RGBA()
	if r>>8 < 150 || g>>8 > 120 {
		t.Fatalf("ring pixel %d,%d", r>>8, g>>8)
	}
	if r, _, _, _ := overview.At(100, 100).RGBA(); r>>8 > 60 {
		t.Fatalf("centre %d", r>>8)
	}
}

func TestMarksKeepThePNGCopysFormat(t *testing.T) {
	t.Parallel()
	copyBytes := encodePNGOf(t, solid(300, 200, color.NRGBA{0, 0, 0, 0}))
	images, err := RenderMarks(copyBytes, "image/png", 300, 200, nil)
	if err != nil || len(images) != 1 || images[0].Ext != "png" {
		t.Fatalf("%+v %v", images, err)
	}
}

func TestCloseupsStayInsideTheImageAndSkipLargeAreas(t *testing.T) {
	t.Parallel()
	r, ok := closeupRegion(1999, 999, 1999, 999, 2000, 1000)
	if !ok || r[0]+r[2] != 2000 || r[1]+r[3] != 1000 {
		t.Fatalf("bottom right %v", r)
	}
	r, ok = closeupRegion(0, 0, 0, 0, 2000, 1000)
	if !ok || r[0] != 0 || r[1] != 0 {
		t.Fatalf("top left %v", r)
	}
	if _, ok := closeupRegion(10, 10, 1990, 990, 2000, 1000); ok {
		t.Fatal("a large area got a close-up")
	}
	if _, ok := closeupRegion(5, 5, 5, 5, 40, 30); ok {
		t.Fatal("a tiny image got a close-up")
	}
}

func TestMarksRefuseADrawingTooLongToDraw(t *testing.T) {
	t.Parallel()
	var stroke []Point
	for i := range 4000 {
		stroke = append(stroke, Point{X: float64(i%2) * 0.95, Y: float64(i) / 4000})
	}
	// Refused from the plan, before anything is decoded or drawn.
	_, err := RenderMarks([]byte("not decoded"), "image/jpeg", 1568, 1000, []Mark{
		{Note: 1, Pin: &Point{X: 0.5, Y: 0.5}},
		{Note: 2, Strokes: [][]Point{stroke}},
	})
	tl, ok := AsTooLong(err)
	if !ok || tl.Note != 2 {
		t.Fatalf("got %v", err)
	}
}

func TestOrientMapsEveryEXIFOrientation(t *testing.T) {
	t.Parallel()
	// A 3x2 image whose pixels are numbered row by row.
	src := image.NewNRGBA(image.Rect(0, 0, 3, 2))
	for i := range 6 {
		src.Pix[4*i] = uint8(i + 1)
	}
	at := func(m *image.NRGBA) [][]uint8 {
		var rows [][]uint8
		for y := range m.Rect.Dy() {
			var row []uint8
			for x := range m.Rect.Dx() {
				row = append(row, m.Pix[m.PixOffset(x, y)])
			}
			rows = append(rows, row)
		}
		return rows
	}
	want := map[int][][]uint8{
		1: {{1, 2, 3}, {4, 5, 6}},
		2: {{3, 2, 1}, {6, 5, 4}},
		3: {{6, 5, 4}, {3, 2, 1}},
		4: {{4, 5, 6}, {1, 2, 3}},
		5: {{1, 4}, {2, 5}, {3, 6}},
		6: {{4, 1}, {5, 2}, {6, 3}},
		7: {{6, 3}, {5, 2}, {4, 1}},
		8: {{3, 6}, {2, 5}, {1, 4}},
	}
	for o, rows := range want {
		if got := at(orient(src, o)); fmt.Sprint(got) != fmt.Sprint(rows) {
			t.Errorf("orientation %d: got %v, want %v", o, got, rows)
		}
	}
}

func TestTheCanonicalShrinkAveragesInsteadOfAliasing(t *testing.T) {
	t.Parallel()
	// One-pixel stripes above, solid red below: the box filter averages the
	// stripes to grey and keeps the solid colour.
	stripes := opaqueRGB(314, 40)
	for y := range 40 {
		for x := range 314 {
			i := stripes.PixOffset(x, y)
			switch {
			case y >= 20:
				stripes.Pix[i], stripes.Pix[i+1], stripes.Pix[i+2] = 200, 30, 30
			case x%2 == 1:
				stripes.Pix[i], stripes.Pix[i+1], stripes.Pix[i+2] = 255, 255, 255
			}
		}
	}
	c, err := canonical(encodePNGOf(t, stripes), canonicalLimits, 157, CanonicalMaxBytes)
	if err != nil || c.Width != 157 || c.Height != 20 {
		t.Fatalf("%+v %v", c, err)
	}
	img, _ := jpeg.Decode(bytes.NewReader(c.Data))
	for x := 5; x < 150; x += 13 {
		if r, _, _, _ := img.At(x, 4).RGBA(); r>>8 < 100 || r>>8 > 155 {
			t.Fatalf("x %d: %d is not grey", x, r>>8)
		}
		if r, g, _, _ := img.At(x, 16).RGBA(); r>>8 < 170 || g>>8 > 60 {
			t.Fatalf("x %d: %d,%d is not red", x, r>>8, g>>8)
		}
	}
}

func TestMarksLeaveTheRestOfTheCopyAndItsTransparency(t *testing.T) {
	t.Parallel()
	copyImg := solid(300, 200, color.NRGBA{})
	for y := range 200 {
		for x := 150; x < 300; x++ {
			copyImg.SetNRGBA(x, y, color.NRGBA{20, 120, 20, 255})
		}
	}
	images, err := RenderMarks(encodePNGOf(t, copyImg), "image/png", 300, 200, []Mark{{Note: 1, Pin: &Point{X: 0.75, Y: 0.5}}})
	if err != nil || images[0].Ext != "png" {
		t.Fatalf("%+v %v", images, err)
	}
	marked, err := png.Decode(bytes.NewReader(images[0].Data))
	if err != nil {
		t.Fatal(err)
	}
	if _, _, _, a := marked.At(20, 20).RGBA(); a != 0 {
		t.Fatalf("alpha %d, want transparent", a)
	}
	if r, g, b, a := marked.At(280, 20).RGBA(); a>>8 != 255 || r>>8 != 20 || g>>8 != 120 || b>>8 != 20 {
		t.Fatalf("away from the mark: %d,%d,%d,%d", r>>8, g>>8, b>>8, a>>8)
	}
}

func TestYCbCrRowsMatchTheStandardConversion(t *testing.T) {
	t.Parallel()
	for _, ratio := range []image.YCbCrSubsampleRatio{image.YCbCrSubsampleRatio444, image.YCbCrSubsampleRatio422, image.YCbCrSubsampleRatio420, image.YCbCrSubsampleRatio440, image.YCbCrSubsampleRatio411} {
		m := image.NewYCbCr(image.Rect(1, 1, 8, 6), ratio)
		for i := range m.Y {
			m.Y[i] = uint8(i * 37)
		}
		for i := range m.Cb {
			m.Cb[i], m.Cr[i] = uint8(i*53), uint8(255-i*29)
		}
		row := make([]uint8, 4*7)
		for y := range 5 {
			readRow(m, y, row)
			for x := range 7 {
				want := color.NRGBAModel.Convert(m.At(1+x, 1+y)).(color.NRGBA)
				if got := (color.NRGBA{row[4*x], row[4*x+1], row[4*x+2], row[4*x+3]}); got != want {
					t.Fatalf("%v at %d,%d: %v, want %v", ratio, x, y, got, want)
				}
			}
		}
	}
}

// Lossy WebP is BT.601 limited-range YUV with fancy chroma upsampling;
// the decoded pixels equal libwebp's (`dwebp`, which wrote the PNGs).
func TestLossyWebPDecodesToLibwebpPixels(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"lossy_37x23", "lossy_alpha_41x21"} {
		d, err := decode(testdata(t, name+".webp"), 0)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		want, err := png.Decode(bytes.NewReader(testdata(t, name+".libwebp.png")))
		if err != nil {
			t.Fatal(err)
		}
		got, ref := toNRGBA(d.img), toNRGBA(want)
		if !bytes.Equal(got.Pix, ref.Pix) {
			t.Errorf("%s: pixels differ from libwebp", name)
		}
	}
}

// An animated WebP decodes to its first frame on the canvas, as the Rust
// decoder read it: the frame at its offset, the rest of an opaque canvas
// black. It is decodable, so it passes through when it fits, and every
// operation that changes pixels uses that frame.
func TestAnimatedWebPDecodesItsFirstFrame(t *testing.T) {
	t.Parallel()
	data := testdata(t, "anim_firstoffset_320x160.webp")
	d, err := decode(data, 0)
	if err != nil {
		t.Fatal(err)
	}
	m := toNRGBA(d.img)
	if m.Rect.Dx() != 320 || m.Rect.Dy() != 160 || d.Alpha {
		t.Fatalf("%v alpha %v", m.Rect, d.Alpha)
	}
	// Frame 1: the red left 200x100 of the source, at (60, 30).
	if p := m.NRGBAAt(70, 40); p != (color.NRGBA{220, 20, 20, 255}) {
		t.Fatalf("inside the frame: %v", p)
	}
	if p := m.NRGBAAt(10, 10); p != (color.NRGBA{0, 0, 0, 255}) {
		t.Fatalf("outside the frame: %v", p)
	}
	if !Decodable(data) {
		t.Fatal("not decodable")
	}
	if _, ok := Fit(data, edge, budget); !ok {
		t.Fatal("an animated WebP over the edge is not shrunk")
	}
	for _, name := range []string{"anim_alpha_240x120.webp", "anim_lossy_320x160.webp"} {
		c, err := Canonical(testdata(t, name), canonicalLimits)
		if err != nil || c.SourceFormat != "WebP" {
			t.Fatalf("%s: %+v %v", name, c, err)
		}
		if strings.Contains(name, "alpha") != (c.MIME == "image/png") {
			t.Fatalf("%s: %s", name, c.MIME)
		}
		if _, err := PreparePhoto(testdata(t, name), name, "image/webp", TelegramPhoto); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}
}
