//go:build unix

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tallesborges/zdx/apps/shared/sandbox"
)

func TestMain(m *testing.M) { os.Exit(sandbox.Main(m.Run)) }

// The command's contract: a missing runner exits 3 with the kept input
// named on stderr and as the outcome; `inputs` lists it; a retry through a
// runner that saves the turn exits 0 and keeps nothing; an invalid request
// exits 2 and keeps nothing.
func TestTurnExitCodesAndKeptInputs(t *testing.T) {
	base, err := os.MkdirTemp("", "cc")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(base)
	home, root := filepath.Join(base, "h"), filepath.Join(base, "r")
	for _, d := range []string{home, root} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	env := map[string]string{"ZDX_HOME": home}
	lookup := func(k string) (string, bool) { v, ok := env[k]; return v, ok }
	call := func(args ...string) (int, string, string) {
		var out, errOut bytes.Buffer
		code := run(context.Background(), args, &out, &errOut, lookup)
		return code, out.String(), errOut.String()
	}

	code, out, errOut := call("--root", root, "turn", "--thread", "t1", "--runner", filepath.Join(base, "absent"), "-p", "hello")
	if code != 3 || !strings.Contains(errOut, "--retry") {
		t.Fatalf("missing runner: %d %q %q", code, out, errOut)
	}
	var line struct {
		Outcome struct{ Result, Input string } `json:"outcome"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &line); err != nil || line.Outcome.Result != "not_started" || line.Outcome.Input == "" {
		t.Fatalf("outcome line %q (%v)", out, err)
	}
	code, out, _ = call("inputs")
	if code != 0 || !strings.Contains(out, line.Outcome.Input) || !strings.Contains(out, `"text":"hello"`) {
		t.Fatalf("inputs: %d %q", code, out)
	}

	runner := filepath.Join(base, "zdx")
	script := `#!/bin/sh
printf '%s\n' '{"hello":{"protocol":2}}'
IFS= read -r go
printf '%s\n' '{"event":{"type":"turn_finished","status":{"status":"completed"},"final_text":"OK","messages":[],"prior_message_count":0}}' '"persisted"'
`
	if err := os.WriteFile(runner, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	env["ZDX_COORDINATOR_RUNNER"] = runner
	code, out, errOut = call("turn", "--retry", line.Outcome.Input)
	if code != 0 || !strings.Contains(out, `"event":{"type":"turn_finished"`) || !strings.Contains(out, `"result":"saved"`) {
		t.Fatalf("retry: %d %q %q", code, out, errOut)
	}
	if code, out, _ = call("inputs"); code != 0 || out != "" {
		t.Fatalf("inputs after the retry: %d %q", code, out)
	}
	if code, _, _ = call("--root", root, "turn", "--thread", "../t", "-p", "x"); code != 2 {
		t.Fatalf("invalid thread: %d", code)
	}
	if code, out, _ = call("inputs"); out != "" {
		t.Fatalf("an invalid request kept %q", out)
	}
}
