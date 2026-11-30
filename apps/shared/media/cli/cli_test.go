package cli

import (
	"bytes"
	"encoding/json"
	"image"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tallesborges/zdx/apps/shared/sandbox"
)

func TestMain(m *testing.M) { os.Exit(sandbox.Main(m.Run)) }

func pngBytes(t *testing.T, w, h int) []byte {
	t.Helper()
	m := image.NewNRGBA(image.Rect(0, 0, w, h))
	for i := 3; i < len(m.Pix); i += 4 {
		m.Pix[i] = 0xff
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, m); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func call(t *testing.T, req map[string]any) (int, map[string]any) {
	t.Helper()
	line, _ := json.Marshal(req)
	var stdout, stderr bytes.Buffer
	code := run(nil, bytes.NewReader(line), &stdout, &stderr)
	var reply map[string]any
	if err := json.Unmarshal(stdout.Bytes(), &reply); err != nil {
		t.Fatalf("reply %q: %v (stderr %q)", stdout.String(), err, stderr.String())
	}
	if reply["protocol"] != float64(Protocol) {
		t.Fatalf("reply without protocol: %v", reply)
	}
	return code, reply
}

func TestFitRepliesWithTheResizedImageOrDecodability(t *testing.T) {
	code, reply := call(t, map[string]any{"protocol": 1, "op": "fit", "data": pngBytes(t, 300, 30), "max_edge": 100, "max_bytes": 1 << 20})
	resized, _ := reply["resized"].(map[string]any)
	if code != 0 || resized["mime"] != "image/jpeg" || resized["data"] == "" || reply["decodable"] != true {
		t.Fatalf("%d %v", code, reply)
	}
	_, reply = call(t, map[string]any{"protocol": 1, "op": "fit", "data": []byte("nope"), "max_edge": 100, "max_bytes": 100})
	if reply["resized"] != nil || reply["decodable"] != false {
		t.Fatalf("%v", reply)
	}
	_, reply = call(t, map[string]any{"protocol": 1, "op": "decodable", "data": pngBytes(t, 2, 2)})
	if reply["decodable"] != true {
		t.Fatalf("%v", reply)
	}
	_, reply = call(t, map[string]any{"protocol": 1, "op": "probe", "data": pngBytes(t, 7, 3)})
	header, _ := reply["header"].(map[string]any)
	if header["format"] != "png" || header["width"] != float64(7) || header["height"] != float64(3) {
		t.Fatalf("%v", reply)
	}
}

func TestPhotoCanonicalAndMarks(t *testing.T) {
	path := filepath.Join(t.TempDir(), "shot.png")
	if err := os.WriteFile(path, pngBytes(t, 40, 20), 0o600); err != nil {
		t.Fatal(err)
	}
	_, reply := call(t, map[string]any{"protocol": 1, "op": "photo", "path": path, "policy": "telegram"})
	photo, _ := reply["photo"].(map[string]any)
	if photo["changed"] != true || photo["file_name"] != "shot.jpg" || photo["mime_type"] != "image/jpeg" || photo["data"] == nil {
		t.Fatalf("%v", reply)
	}
	_, reply = call(t, map[string]any{"protocol": 1, "op": "photo", "path": path + ".missing", "policy": "telegram"})
	if e, _ := reply["error"].(map[string]any); e["code"] != "not_found" {
		t.Fatalf("%v", reply)
	}
	_, reply = call(t, map[string]any{"protocol": 1, "op": "canonical", "data": pngBytes(t, 40, 20), "max_pixels": 40_000_000, "max_decoded_bytes": 160_000_000})
	c, _ := reply["canonical"].(map[string]any)
	if c["mime"] != "image/jpeg" || c["width"] != float64(40) || c["source_format"] != "PNG" || c["source_orientation"] != float64(1) {
		t.Fatalf("%v", reply)
	}
	_, reply = call(t, map[string]any{"protocol": 1, "op": "canonical", "data": []byte("GIF89a...."), "max_pixels": 1, "max_decoded_bytes": 1})
	if e, _ := reply["error"].(map[string]any); e["code"] != "unsupported" || e["what"] != "GIF" {
		t.Fatalf("%v", reply)
	}
	var data []byte
	_ = json.Unmarshal([]byte(`"`+c["data"].(string)+`"`), &data)
	_, reply = call(t, map[string]any{"protocol": 1, "op": "marks", "data": data, "mime": "image/jpeg", "width": 40, "height": 20,
		"marks": []any{map[string]any{"note": 2, "pin": map[string]any{"x": 0.5, "y": 0.5}}}})
	images, _ := reply["images"].([]any)
	if len(images) != 1 || images[0].(map[string]any)["note"] != float64(0) || images[0].(map[string]any)["ext"] != "jpg" {
		t.Fatalf("%v", reply)
	}
}

func TestInvalidRequestsExitTwo(t *testing.T) {
	for _, req := range []map[string]any{
		{"protocol": 99, "op": "fit"},
		{"protocol": 1, "op": "nope"},
		{"protocol": 1, "op": "fit", "data": []byte("x")},
	} {
		code, reply := call(t, req)
		if e, _ := reply["error"].(map[string]any); code != 2 || e["code"] != "invalid" {
			t.Fatalf("%v: %d %v", req, code, reply)
		}
	}
	var stdout, stderr bytes.Buffer
	if code := run([]string{"extra"}, strings.NewReader(""), &stdout, &stderr); code != 2 {
		t.Fatalf("args: %d", code)
	}
}
