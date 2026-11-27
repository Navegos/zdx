package source

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"

	"github.com/tallesborges/zdx/apps/monitor/internal/data"
)

// JobHistory runs `zdx jobs history NAME --limit N --json`: the job's
// recent runs, newest first, retries grouped into one run.
func (s *Source) JobHistory(ctx context.Context, name string, limit int) ([]data.JobRun, error) {
	if err := checkJobName(name); err != nil {
		return nil, err
	}
	out, err := s.run(ctx, nil, "jobs", "history", name, "--limit", strconv.Itoa(limit), "--json")
	if err != nil {
		return nil, err
	}
	return decode[[]data.JobRun](out, "job history")
}

// JobRunRequest is a run the user confirmed in the Jobs tab.
type JobRunRequest struct {
	Name string
	// Root and Dir are the scheduler's root and working directory, so the
	// run resolves its model and root as the scheduler would.
	Root, Dir string
	// Keep runs a once job as a test (`--keep`): it is not consumed.
	Keep bool
}

// Args are the zdx arguments of the run.
func (r JobRunRequest) Args() []string {
	args := []string{"--root", r.Root, "jobs", "run", r.Name}
	if r.Keep {
		args = append(args, "--keep")
	}
	return args
}

// JobLaunch is a started run.
type JobLaunch struct {
	PID int
	// Log is the file that gets the run's stdout and stderr.
	Log string
	// Done gets one value when the run ends while the monitor runs.
	Done <-chan JobExit
}

// JobExit is how a started run ended.
type JobExit struct {
	// Code is the exit code; -1 for a signal or a failed wait.
	Code int
	// Last is the last line of the log, empty when there is none.
	Last string
}

// StartJobRun starts `zdx --root ROOT jobs run NAME [--keep]` in Dir,
// detached: its own session, stdin closed, stdout and stderr to a new file
// in the temp directory. Quitting the monitor does not stop it. The jobs
// program owns the run: lock, records, retries, and outcome.
func (s *Source) StartJobRun(req JobRunRequest) (JobLaunch, error) {
	if s.cfg.Zdx == "" {
		return JobLaunch{}, errors.New("no zdx binary (pass --zdx or put zdx on PATH)")
	}
	if err := checkJobName(req.Name); err != nil {
		return JobLaunch{}, err
	}
	if req.Root == "" || req.Dir == "" {
		return JobLaunch{}, errors.New("no scheduler root to run the job in")
	}
	log, err := os.CreateTemp("", "zdx-monitor-job-"+req.Name+"-*.log")
	if err != nil {
		return JobLaunch{}, fmt.Errorf("create the run log: %w", err)
	}
	defer log.Close()
	cmd := exec.Command(s.cfg.Zdx, req.Args()...)
	cmd.Dir = req.Dir
	cmd.Env = childEnv(os.Environ(), s.cfg.Home)
	cmd.Stdout, cmd.Stderr = log, log
	detach(cmd)
	if err := cmd.Start(); err != nil {
		_ = os.Remove(log.Name())
		return JobLaunch{}, fmt.Errorf("start zdx jobs run %s: %w", req.Name, err)
	}
	done := make(chan JobExit, 1)
	path := log.Name()
	go func() {
		code := 0
		if err := cmd.Wait(); err != nil {
			code = -1
			var exitErr *exec.ExitError
			if errors.As(err, &exitErr) && exitErr.ExitCode() >= 0 {
				code = exitErr.ExitCode()
			}
		}
		done <- JobExit{Code: code, Last: lastLogLine(path)}
	}()
	return JobLaunch{PID: cmd.Process.Pid, Log: path, Done: done}, nil
}

// checkJobName refuses names the CLI would read as a flag or a path.
func checkJobName(name string) error {
	if name == "" || strings.HasPrefix(name, "-") || strings.ContainsAny(name, "/\\") {
		return fmt.Errorf("invalid job name %q", name)
	}
	return nil
}

// lastLogLine is the last non-empty line of the file's last 4 KiB.
func lastLogLine(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	const tail = 4 << 10
	if st, err := f.Stat(); err == nil && st.Size() > tail {
		if _, err := f.Seek(-tail, io.SeekEnd); err != nil {
			return ""
		}
	}
	b, err := io.ReadAll(f)
	if err != nil {
		return ""
	}
	return lastLine(string(b))
}
