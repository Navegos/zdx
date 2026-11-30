//go:build !unix

package coordinator

import (
	"errors"
	"os"
	"os/exec"
)

var errBusy = errors.New("another run holds this thread's run lease")

func lockLease(string, string) (*os.File, error) {
	return nil, errors.New("the coordinator needs Unix")
}

func releaseLease(f *os.File) { f.Close() }

func alive(int) bool { return true }

func prepare(*exec.Cmd)   {}
func interrupt(*exec.Cmd) {}
func kill(cmd *exec.Cmd)  { _ = cmd.Process.Kill() }

func nothingWritten(int, error) bool { return false }
