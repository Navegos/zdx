package service

import (
	"bytes"
	"errors"
	"fmt"
	"os/exec"
	"runtime"
	"strings"
)

// Launchd is the launchd control the lifecycle uses.
type Launchd interface {
	// Run runs `launchctl ARGS`; a failure carries launchctl's stderr.
	Run(args ...string) error
	// Loaded reports whether the domain holds target (`launchctl print`).
	Loaded(target string) bool
}

// Launchctl runs the launchctl program.
type Launchctl struct{ Program string }

func (l Launchctl) Run(args ...string) error {
	if runtime.GOOS != "darwin" {
		return errors.New("`zdx service` control is macOS-only (launchd)")
	}
	cmd := exec.Command(l.Program, args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	err := cmd.Run()
	if err == nil {
		return nil
	}
	var exit *exec.ExitError
	if !errors.As(err, &exit) {
		return fmt.Errorf("run launchctl: %w", err)
	}
	detail := strings.TrimSpace(stderr.String())
	if detail == "" {
		detail = fmt.Sprintf("exit status: %d", exit.ExitCode())
	}
	return fmt.Errorf("launchctl %s failed: %s", strings.Join(args, " "), detail)
}

func (l Launchctl) Loaded(target string) bool {
	return exec.Command(l.Program, "print", target).Run() == nil
}
