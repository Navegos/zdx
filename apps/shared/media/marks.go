package media

import (
	"errors"
	"fmt"
	"image"
	"math"
	"strconv"
)

// Marks drawn on a canonical copy for the agent: a numbered pin or area per
// note, on the very pixels the user marked, plus a close-up of each mark
// small enough to gain from one. A port of the Rust renderer
// (core/artifact_feedback/image_marks.rs); the caller words the labels.

// maxDrawOps bounds pixel writes for every mark on every rendered image:
// point limits alone do not, since a few points can make long lines, each
// stamped with discs.
const maxDrawOps = 80_000_000.0

// MarkedMaxBytes is the marked copy's budget: the inline image limit, so
// the model gets these exact bytes.
const MarkedMaxBytes = 1024 * 1024

const (
	closeupMaxEdge     = 1024
	closeupMinEdge     = 512
	closeupMaxUpscale  = 4.0
	closeupMinSide     = 192.0
	closeupMaxCoverage = 0.6
	closeupQuality     = 90
	strokeHalo         = 2.6
	strokeInk          = 1.6
)

var markedQualities = []int{90, 80, 70, 60}

var (
	red   = [4]uint8{229, 50, 45, 255}
	white = [4]uint8{255, 255, 255, 255}
)

// Point is a position as fractions of the image's width and height.
type Point struct{ X, Y float64 }

// Mark is one note's mark: a pin, or an area of strokes.
type Mark struct {
	// Note is the note's number, from 1.
	Note    int
	Pin     *Point
	Strokes [][]Point
}

// Rendered is one image for the agent.
type Rendered struct {
	// Note is the close-up's note; 0 for the marked copy.
	Note int
	// Ext is png or jpg.
	Ext  string
	Data []byte
}

// ErrTooLong is a drawing that would take too long to draw.
type ErrTooLong struct{ Note int }

func (e *ErrTooLong) Error() string {
	return fmt.Sprintf("drawing %d is too long to draw", e.Note)
}

type xy struct{ x, y float64 }

type pixelMark struct {
	n       int
	pin     *xy
	strokes [][]xy
}

type canvas struct {
	// closeup is the close-up's note (0 for the overview) and region.
	note   int
	region [4]int
	scale  float64
	size   [2]int
}

func (c canvas) origin() xy {
	if c.note == 0 {
		return xy{}
	}
	return xy{float64(c.region[0]), float64(c.region[1])}
}

func (c canvas) unit() float64      { return unitFor(c.size[0], c.size[1]) }
func (c canvas) draws(n int) bool   { return c.note == 0 || c.note == n }
func unitFor(w, h int) float64      { return math.Max(float64(max(w, h))/400, 2) }
func toPixels(p Point, w, h int) xy { return xy{p.X * float64(w), p.Y * float64(h)} }

// RenderMarks draws marks on the canonical copy data (mime, width×height as
// the copy's meta says): first the marked copy at the copy's size (always,
// even without marks), then one close-up per mark that gains from one.
func RenderMarks(data []byte, mime string, width, height int, marks []Mark) ([]Rendered, error) {
	pms := make([]pixelMark, 0, len(marks))
	for _, m := range marks {
		pm := pixelMark{n: m.Note}
		switch {
		case m.Pin != nil:
			p := toPixels(*m.Pin, width, height)
			pm.pin = &p
		default:
			for _, stroke := range m.Strokes {
				var s []xy
				for _, p := range stroke {
					s = append(s, toPixels(p, width, height))
				}
				pm.strokes = append(pm.strokes, s)
			}
		}
		pms = append(pms, pm)
	}
	canvases := plan(width, height, pms)
	if err := checkCost(canvases, pms); err != nil {
		return nil, err
	}
	d, err := decode(data, 0)
	if err != nil {
		return nil, fmt.Errorf("decode canonical image: %w", err)
	}
	source := toNRGBA(d.img)
	out := make([]Rendered, 0, len(canvases))
	for _, c := range canvases {
		var pixels *image.NRGBA
		if c.note == 0 {
			pixels = clone(source)
		} else {
			pixels = scaled(cropClamped(source, c.region), c.scale)
		}
		for _, m := range pms {
			if c.draws(m.n) {
				drawMark(pixels, m, c.origin(), c.scale, c.unit())
			}
		}
		if c.note == 0 {
			bytes, ext, err := encodeMarked(pixels, mime)
			if err != nil {
				return nil, fmt.Errorf("encode image: %w", err)
			}
			out = append(out, Rendered{Ext: ext, Data: bytes})
			continue
		}
		bytes, err := encodeJPEG(flatten(pixels), closeupQuality)
		if err != nil {
			return nil, fmt.Errorf("encode image: %w", err)
		}
		out = append(out, Rendered{Note: c.note, Ext: "jpg", Data: bytes})
	}
	return out, nil
}

// cropClamped is the region inside the image (Rust's crop_imm).
func cropClamped(src *image.NRGBA, r [4]int) *image.NRGBA {
	w, h := src.Rect.Dx(), src.Rect.Dy()
	x, y := min(r[0], w), min(r[1], h)
	return crop(src, x, y, min(r[2], w-x), min(r[3], h-y))
}

func encodeMarked(pixels *image.NRGBA, mime string) ([]byte, string, error) {
	if mime == "image/png" {
		png, err := encodePNG(pixels)
		if err != nil {
			return nil, "", err
		}
		if len(png) <= MarkedMaxBytes {
			return png, "png", nil
		}
	}
	flat := flatten(pixels)
	var smallest []byte
	for _, q := range markedQualities {
		jpg, err := encodeJPEG(flat, q)
		if err != nil {
			return nil, "", err
		}
		smallest = jpg
		if len(jpg) <= MarkedMaxBytes {
			break
		}
	}
	return smallest, "jpg", nil
}

func bounds(m pixelMark) (float64, float64, float64, float64) {
	if m.pin != nil {
		return m.pin.x, m.pin.y, m.pin.x, m.pin.y
	}
	x0, y0, x1, y1 := math.MaxFloat64, math.MaxFloat64, -math.MaxFloat64, -math.MaxFloat64
	for _, s := range m.strokes {
		for _, p := range s {
			x0, y0, x1, y1 = math.Min(x0, p.x), math.Min(y0, p.y), math.Max(x1, p.x), math.Max(y1, p.y)
		}
	}
	return x0, y0, x1, y1
}

func plan(width, height int, marks []pixelMark) []canvas {
	canvases := []canvas{{scale: 1, size: [2]int{width, height}}}
	for _, m := range marks {
		x0, y0, x1, y1 := bounds(m)
		region, ok := closeupRegion(x0, y0, x1, y1, width, height)
		if !ok {
			continue
		}
		long := max(region[2], region[3], 1)
		target := min(max(long, closeupMinEdge), closeupMaxEdge)
		scale := math.Min(float64(target)/float64(long), closeupMaxUpscale)
		w, h := scaledSize(region[2], region[3], scale)
		canvases = append(canvases, canvas{note: m.n, region: region, scale: scale, size: [2]int{w, h}})
	}
	return canvases
}

func checkCost(canvases []canvas, marks []pixelMark) error {
	total := 0.0
	worstCost, worst := 0.0, 0
	for _, m := range marks {
		if m.pin != nil {
			continue
		}
		cost := 0.0
		for _, c := range canvases {
			if !c.draws(m.n) {
				continue
			}
			unit := c.unit()
			for _, stroke := range m.strokes {
				length := 0.0
				for i := 1; i < len(stroke); i++ {
					length += math.Hypot(stroke[i].x-stroke[i-1].x, stroke[i].y-stroke[i-1].y)
				}
				length *= c.scale
				for _, radius := range []float64{strokeHalo * unit, strokeInk * unit} {
					step := math.Max(radius*0.5, 0.5)
					stamps := length/step + float64(len(stroke)) + 1
					cost += stamps * math.Pow(2*radius+2, 2)
				}
			}
		}
		total += cost
		if cost > worstCost {
			worstCost, worst = cost, m.n
		}
	}
	if total > maxDrawOps {
		return &ErrTooLong{Note: worst}
	}
	return nil
}

// closeupRegion is the source region (x, y, w, h) of a close-up, kept
// inside the image; false when it would cover most of the image anyway.
func closeupRegion(x0, y0, x1, y1 float64, width, height int) ([4]int, bool) {
	iw, ih := float64(width), float64(height)
	bw, bh := x1-x0, y1-y0
	pad := math.Max(math.Max(bw, bh)*0.25, 32)
	floor := math.Max(closeupMinSide, math.Min(iw, ih)*0.3)
	w := math.Min(math.Max(bw+2*pad, floor), iw)
	h := math.Min(math.Max(bh+2*pad, floor), ih)
	if w*h >= closeupMaxCoverage*iw*ih {
		return [4]int{}, false
	}
	cx := midpoint(x0, x1)
	cy := midpoint(y0, y1)
	left := clampF(cx-w/2, 0, iw-w)
	top := clampF(cy-h/2, 0, ih-h)
	w, h = math.Max(math.Round(w), 1), math.Max(math.Round(h), 1)
	return [4]int{
		min(clampInt(math.Round(left)), max(width-1, 0)),
		min(clampInt(math.Round(top)), max(height-1, 0)),
		min(clampInt(w), width),
		min(clampInt(h), height),
	}, true
}

// midpoint is Rust's f64::midpoint for normal values: exact when the sum
// cannot overflow.
func midpoint(a, b float64) float64 {
	const hi = math.MaxFloat64 / 2
	if math.Abs(a) <= hi && math.Abs(b) <= hi {
		return (a + b) / 2
	}
	return a/2 + b/2
}

func clampF(v, lo, hi float64) float64 { return math.Min(math.Max(v, lo), hi) }

func scaledSize(w, h int, scale float64) (int, int) {
	return max(clampInt(math.Round(float64(w)*scale)), 1), max(clampInt(math.Round(float64(h)*scale)), 1)
}

// scaled resizes by scale, nearest neighbour when enlarging so pixels stay
// honest, with transparency flattened onto white (close-ups are JPEG).
func scaled(m *image.NRGBA, scale float64) *image.NRGBA {
	w, h := scaledSize(m.Rect.Dx(), m.Rect.Dy(), scale)
	resized := m
	if w != m.Rect.Dx() || h != m.Rect.Dy() {
		f := triangle
		if scale > 1 {
			f = nearest
		}
		resized = resizeExact(m, w, h, f)
	}
	return flatten(resized)
}

func drawMark(c *image.NRGBA, m pixelMark, origin xy, scale, unit float64) {
	mapped := func(p xy) xy { return xy{(p.x - origin.x) * scale, (p.y - origin.y) * scale} }
	if m.pin != nil {
		p := mapped(*m.pin)
		ring(c, p, 8*unit, 3.5*unit, white)
		ring(c, p, 7*unit, 4.5*unit, red)
		badge(c, xy{p.x + 12*unit, p.y - 12*unit}, m.n, unit)
		return
	}
	strokes := make([][]xy, len(m.strokes))
	for i, s := range m.strokes {
		strokes[i] = make([]xy, len(s))
		for j, p := range s {
			strokes[i][j] = mapped(p)
		}
	}
	for _, s := range strokes {
		polyline(c, s, strokeHalo*unit, white)
	}
	for _, s := range strokes {
		polyline(c, s, strokeInk*unit, red)
	}
	x0, y0, _, _ := bounds(pixelMark{strokes: strokes})
	badge(c, xy{x0 - 9*unit, y0 - 9*unit}, m.n, unit)
}

func plot(c *image.NRGBA, x, y int64, color [4]uint8) {
	if x < 0 || y < 0 || x >= int64(c.Rect.Dx()) || y >= int64(c.Rect.Dy()) {
		return
	}
	copy(c.Pix[int(y)*c.Stride+int(x)*4:][:4], color[:])
}

// ring sets the pixels between inner and outer radius (inner 0 fills a
// disc).
func ring(c *image.NRGBA, at xy, outer, inner float64, color [4]uint8) {
	for y := int64(math.Floor(at.y - outer)); y <= int64(math.Ceil(at.y+outer)); y++ {
		for x := int64(math.Floor(at.x - outer)); x <= int64(math.Ceil(at.x+outer)); x++ {
			d := math.Sqrt(math.Pow(float64(x)+0.5-at.x, 2) + math.Pow(float64(y)+0.5-at.y, 2))
			if d <= outer && d >= inner {
				plot(c, x, y, color)
			}
		}
	}
}

func polyline(c *image.NRGBA, points []xy, radius float64, color [4]uint8) {
	if len(points) == 0 {
		return
	}
	ring(c, points[0], radius, 0, color)
	for i := 1; i < len(points); i++ {
		a, b := points[i-1], points[i]
		length := math.Hypot(b.x-a.x, b.y-a.y)
		steps := math.Max(math.Ceil(length/math.Max(radius*0.5, 0.5)), 1)
		count := uint32(steps)
		for step := uint32(1); step <= count; step++ {
			t := float64(step) / steps
			ring(c, xy{a.x + (b.x-a.x)*t, a.y + (b.y-a.y)*t}, radius, 0, color)
		}
	}
}

// digits are 3×5 bitmap digits, one row per byte, high bit on the left.
var digits = [10][5]uint8{
	{0b111, 0b101, 0b101, 0b101, 0b111},
	{0b010, 0b110, 0b010, 0b010, 0b111},
	{0b111, 0b001, 0b111, 0b100, 0b111},
	{0b111, 0b001, 0b111, 0b001, 0b111},
	{0b101, 0b101, 0b111, 0b001, 0b001},
	{0b111, 0b100, 0b111, 0b001, 0b111},
	{0b111, 0b100, 0b111, 0b101, 0b111},
	{0b111, 0b001, 0b001, 0b001, 0b001},
	{0b111, 0b101, 0b111, 0b101, 0b111},
	{0b111, 0b101, 0b111, 0b001, 0b111},
}

// badge is a red disc with the note number in white, kept inside the
// canvas.
func badge(c *image.NRGBA, at xy, n int, unit float64) {
	text := strconv.Itoa(n)
	cell := math.Max(math.Round(unit*1.8), 2)
	count := float64(len(text))
	textW := (count*3 + (count - 1)) * cell
	textH := 5 * cell
	radius := math.Max(textW, textH)/2 + 1.5*cell
	halo := radius + 0.8*unit
	maxX := math.Max(float64(c.Rect.Dx())-halo, halo)
	maxY := math.Max(float64(c.Rect.Dy())-halo, halo)
	at = xy{clampF(at.x, halo, maxX), clampF(at.y, halo, maxY)}
	ring(c, at, halo, 0, white)
	ring(c, at, radius, 0, red)
	left := at.x - textW/2
	top := at.y - textH/2
	for index, ch := range text {
		x0 := left + float64(index)*4*cell
		for row, bits := range digits[ch-'0'] {
			for col := range 3 {
				if bits&(0b100>>col) == 0 {
					continue
				}
				fillRect(c, x0+float64(col)*cell, top+float64(row)*cell, cell, white)
			}
		}
	}
}

func fillRect(c *image.NRGBA, x, y, size float64, color [4]uint8) {
	x0, y0 := int64(math.Round(x)), int64(math.Round(y))
	extent := int64(math.Round(size))
	for yy := y0; yy < y0+extent; yy++ {
		for xx := x0; xx < x0+extent; xx++ {
			plot(c, xx, yy, color)
		}
	}
}

// AsTooLong reports whether err is ErrTooLong.
func AsTooLong(err error) (*ErrTooLong, bool) {
	var e *ErrTooLong
	ok := errors.As(err, &e)
	return e, ok
}
