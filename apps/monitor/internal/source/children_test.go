package source

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// A child the OS does not reap after it is killed (simulated: wait blocks
// until released) costs its fetch reapGrace, then an honest error; it keeps
// its slot until it is reaped, and once maxChildren slots are held no new
// child starts.
func TestUnreapedChildrenAreReportedAndCapped(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "zdx")
	marker := filepath.Join(dir, "started")
	script := "#!/bin/sh\necho x >> " + marker + "\nexec sleep 30\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	release := make(chan struct{})
	s := New(Config{Root: dir, Home: dir, Zdx: bin})
	s.wait = func(cmd *exec.Cmd) error {
		<-release
		return cmd.Wait()
	}

	var wg sync.WaitGroup
	errs := make([]error, maxChildren)
	started := time.Now()
	for i := range maxChildren {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
			defer cancel()
			_, errs[i] = s.Services(ctx)
		}()
	}
	wg.Wait()
	if d := time.Since(started); d > reapGrace+2*time.Second {
		t.Fatalf("fetches took %v", d)
	}
	for _, err := range errs {
		if err == nil || !strings.Contains(err.Error(), "was killed and has not exited yet") {
			t.Fatalf("got %v", err)
		}
	}

	before, _ := os.ReadFile(marker)
	_, err := s.Services(context.Background())
	if err == nil || !strings.Contains(err.Error(), "not started") || !strings.Contains(err.Error(), "10 killed and still running") {
		t.Fatalf("over the cap: %v", err)
	}
	if after, _ := os.ReadFile(marker); len(after) != len(before) {
		t.Fatal("a child started over the cap")
	}

	close(release)
	for deadline := time.Now().Add(5 * time.Second); ; {
		s.mu.Lock()
		children, stuck := s.children, s.stuck
		s.mu.Unlock()
		if children == 0 && stuck == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("children %d stuck %d after release", children, stuck)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
