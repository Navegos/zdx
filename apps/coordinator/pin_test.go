//go:build unix

package coordinator

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tallesborges/zdx/apps/shared/chat"
)

// flip points link at target atomically, as an installer flips `current`.
func flip(t *testing.T, link, target string) {
	t.Helper()
	tmp := link + ".next"
	_ = os.Remove(tmp)
	if err := os.Symlink(target, tmp); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, link); err != nil {
		t.Fatal(err)
	}
}

// generation writes a fake runner in dir/name that records its calls in
// dir/name.calls.
func (f *fixture) generation(t *testing.T, name, body string) string {
	t.Helper()
	dir := filepath.Join(f.dir, "generations", name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "zdx")
	script := "#!/bin/sh\nDIR='" + f.dir + "'\necho \"$*\" >> '" + dir + "/calls'\n" + body
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return dir
}

// A server resolves its runner once, through the `current` link of an
// install root, and keeps that file: after `current` points at another
// generation, every process this server starts is still the first one's.
// A server started afterwards gets the new one. A missing runner, and one
// that does not answer the worker request, are refused before anything is
// served or written.
func TestServerPinsItsRunnerAcrossAnInstall(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	body := mirrorsCase + "printf '%s\\n' \"$@\" > \"$DIR/args\"\n" + echoRunner
	a := f.generation(t, "A", body)
	b := f.generation(t, "B", body)
	current := filepath.Join(f.dir, "current")
	flip(t, current, a)
	s, c := served(t, f, filepath.Join(current, "zdx"), []string{"PATH=/usr/bin:/bin"})
	if want, _ := filepath.EvalSymlinks(filepath.Join(a, "zdx")); s.Runner != want {
		t.Fatalf("pinned %q, want %q", s.Runner, want)
	}
	flip(t, current, b)
	ctx := context.Background()
	sub, err := c.Subscribe(ctx, "thread-1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Submit(ctx, chat.SubmitRequest{ThreadID: "thread-1", Text: "after the flip"}); err != nil {
		t.Fatal(err)
	}
	collect(t, sub, 1)
	calls := func(dir string) string {
		data, _ := os.ReadFile(filepath.Join(dir, "calls"))
		return string(data)
	}
	if !strings.Contains(calls(a), " chat-turn ") || calls(b) != "" {
		t.Fatalf("the turn after the flip ran on A:\nA: %s\nB: %s", calls(a), calls(b))
	}

	// A new server (another home) gets B.
	g := newFixture(t)
	s2 := &Server{Home: g.home, Runner: filepath.Join(current, "zdx"), Root: g.root, Env: []string{"PATH=/usr/bin:/bin"}}
	if err := s2.Prepare(ctx); err != nil {
		t.Fatal(err)
	}
	if want, _ := filepath.EvalSymlinks(filepath.Join(b, "zdx")); s2.Runner != want {
		t.Fatalf("a new server pinned %q, want %q", s2.Runner, want)
	}

	// Refused before anything is served or written.
	broken := f.generation(t, "C", "echo \"error: unexpected argument '--worker-exec' found\" >&2\nexit 2\n")
	missing := filepath.Join(f.dir, "generations", "D")
	if err := os.MkdirAll(missing, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, gen := range []string{broken, missing} {
		flip(t, current, gen)
		h := newFixture(t)
		s3 := &Server{Home: h.home, Runner: filepath.Join(current, "zdx"), Root: h.root, Env: []string{"PATH=/usr/bin:/bin"}}
		err := s3.Prepare(ctx)
		if err == nil || (!strings.Contains(err.Error(), "cannot serve this coordinator") && !strings.Contains(err.Error(), "cannot be resolved")) {
			t.Fatalf("%s: %v", gen, err)
		}
		if entries, _ := os.ReadDir(h.home); len(entries) != 0 {
			t.Fatalf("%s: a refused start wrote in the home: %v", gen, entries)
		}
		t.Logf("%s: %v", filepath.Base(gen), err)
	}
}
