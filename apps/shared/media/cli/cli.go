// Package cli is `zdx-go media`, the helper Rust runs for local image work
// (crates/zdx-tools/src/media.rs is its one client). It reads one JSON
// request on stdin and writes one JSON reply on stdout; bytes travel as
// base64. It needs no root, home, network, or service.
//
// Every reply carries "protocol"; a failed operation replies
// {"protocol":1,"error":{"code":...,"message":...}} and exits 0. A request
// that cannot be read exits 2 with an `invalid` error reply.
package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/tallesborges/zdx/apps/shared/media"
)

// Protocol is the request and reply version. Rust refuses a reply of
// another version, so a helper from another build fails clearly.
const Protocol = 1

const usage = `usage: zdx-go media < REQUEST.json

Local image work for zdx (fit, decodable, probe, photo, canonical, marks).
Run by zdx; one JSON request on stdin, one JSON reply on stdout.`

// Main runs one request.
func Main(args []string) int {
	return run(args, os.Stdin, os.Stdout, os.Stderr)
}

type request struct {
	Protocol int    `json:"protocol"`
	Op       string `json:"op"`
	Data     []byte `json:"data"`
	// fit
	MaxEdge  int `json:"max_edge"`
	MaxBytes int `json:"max_bytes"`
	// photo
	Path   string `json:"path"`
	Policy string `json:"policy"`
	// canonical
	MaxPixels       uint64 `json:"max_pixels"`
	MaxDecodedBytes uint64 `json:"max_decoded_bytes"`
	// marks
	MIME   string `json:"mime"`
	Width  int    `json:"width"`
	Height int    `json:"height"`
	Marks  []mark `json:"marks"`
}

type point struct {
	X float64 `json:"x"`
	Y float64 `json:"y"`
}

type mark struct {
	Note    int       `json:"note"`
	Pin     *point    `json:"pin"`
	Strokes [][]point `json:"strokes"`
}

type replyError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	What    string `json:"what,omitempty"`
	Width   int    `json:"width,omitempty"`
	Height  int    `json:"height,omitempty"`
	Note    int    `json:"note,omitempty"`
}

func run(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) > 0 {
		if args[0] == "-h" || args[0] == "--help" {
			fmt.Fprintln(stdout, usage)
			return 0
		}
		fmt.Fprintf(stderr, "zdx-go media: takes no arguments\n%s\n", usage)
		return 2
	}
	var req request
	if err := json.NewDecoder(stdin).Decode(&req); err != nil {
		return invalid(stdout, fmt.Sprintf("read the request: %v", err))
	}
	if req.Protocol != Protocol {
		return invalid(stdout, fmt.Sprintf("protocol %d is not this helper's (%d)", req.Protocol, Protocol))
	}
	reply, rerr := answer(req)
	out := map[string]any{"protocol": Protocol}
	if rerr != nil {
		out["error"] = rerr
	} else {
		for k, v := range reply {
			out[k] = v
		}
	}
	if err := json.NewEncoder(stdout).Encode(out); err != nil {
		fmt.Fprintf(stderr, "zdx-go media: write the reply: %v\n", err)
		return 1
	}
	if rerr != nil && rerr.Code == "invalid" {
		return 2
	}
	return 0
}

func invalid(stdout io.Writer, message string) int {
	_ = json.NewEncoder(stdout).Encode(map[string]any{"protocol": Protocol, "error": replyError{Code: "invalid", Message: message}})
	return 2
}

func answer(req request) (map[string]any, *replyError) {
	switch req.Op {
	case "fit":
		if req.MaxEdge <= 0 || req.MaxBytes <= 0 {
			return nil, &replyError{Code: "invalid", Message: "fit needs max_edge and max_bytes"}
		}
		fit, ok := media.Fit(req.Data, req.MaxEdge, req.MaxBytes)
		if ok {
			return map[string]any{"resized": map[string]any{"data": fit.Data, "mime": fit.MIME}, "decodable": true}, nil
		}
		return map[string]any{"resized": nil, "decodable": media.Decodable(req.Data)}, nil
	case "decodable":
		return map[string]any{"decodable": media.Decodable(req.Data)}, nil
	case "probe":
		h, err := media.ReadHeader(req.Data)
		if err != nil {
			return map[string]any{"header": nil}, nil
		}
		return map[string]any{"header": map[string]any{"format": h.Format, "width": h.Width, "height": h.Height}}, nil
	case "photo":
		policy, ok := media.PhotoPolicies[req.Policy]
		if !ok || req.Path == "" {
			return nil, &replyError{Code: "invalid", Message: fmt.Sprintf("photo needs a path and a known policy (got %q)", req.Policy)}
		}
		photo, err := media.PreparePhotoFile(req.Path, policy)
		if err != nil {
			code := "failed"
			if errors.Is(err, os.ErrNotExist) {
				code = "not_found"
			}
			return nil, &replyError{Code: code, Message: err.Error()}
		}
		out := map[string]any{"changed": photo.Changed, "file_name": photo.FileName, "mime_type": photo.MIME}
		if photo.Changed {
			out["data"] = photo.Data
		}
		return map[string]any{"photo": out}, nil
	case "canonical":
		if req.MaxPixels == 0 || req.MaxDecodedBytes == 0 {
			return nil, &replyError{Code: "invalid", Message: "canonical needs max_pixels and max_decoded_bytes"}
		}
		c, err := media.Canonical(req.Data, media.CanonicalLimits{MaxPixels: req.MaxPixels, MaxDecodedBytes: req.MaxDecodedBytes})
		if err != nil {
			ce, _ := media.IsCanonicalError(err)
			if ce == nil {
				return nil, &replyError{Code: "failed", Message: err.Error()}
			}
			return nil, &replyError{Code: ce.Code, Message: err.Error(), What: ce.What, Width: ce.Width, Height: ce.Height}
		}
		return map[string]any{"canonical": map[string]any{
			"data": c.Data, "mime": c.MIME, "width": c.Width, "height": c.Height,
			"source_format": c.SourceFormat, "source_width": c.SourceWidth, "source_height": c.SourceHeight,
			"source_orientation": c.SourceOrientation,
		}}, nil
	case "marks":
		if req.Width <= 0 || req.Height <= 0 {
			return nil, &replyError{Code: "invalid", Message: "marks needs the copy's width and height"}
		}
		marks := make([]media.Mark, 0, len(req.Marks))
		for _, m := range req.Marks {
			mk := media.Mark{Note: m.Note}
			if m.Pin != nil {
				mk.Pin = &media.Point{X: m.Pin.X, Y: m.Pin.Y}
			}
			for _, s := range m.Strokes {
				stroke := make([]media.Point, len(s))
				for i, p := range s {
					stroke[i] = media.Point{X: p.X, Y: p.Y}
				}
				mk.Strokes = append(mk.Strokes, stroke)
			}
			marks = append(marks, mk)
		}
		images, err := media.RenderMarks(req.Data, req.MIME, req.Width, req.Height, marks)
		if err != nil {
			if tl, ok := media.AsTooLong(err); ok {
				return nil, &replyError{Code: "too_long", Message: err.Error(), Note: tl.Note}
			}
			return nil, &replyError{Code: "failed", Message: err.Error()}
		}
		out := make([]map[string]any, len(images))
		for i, img := range images {
			out[i] = map[string]any{"note": img.Note, "ext": img.Ext, "data": img.Data}
		}
		return map[string]any{"images": out}, nil
	}
	return nil, &replyError{Code: "invalid", Message: fmt.Sprintf("unknown op %q", req.Op)}
}
