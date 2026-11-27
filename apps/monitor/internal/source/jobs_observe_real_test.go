package source_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"testing"

	"github.com/tallesborges/zdx/apps/monitor/internal/source"
)

// TestRealJobsLeaveAStaleSchedulerPIDFile runs the monitor's own Jobs and
// Services reads with a prebuilt zdx and zdx-go (ZDX_MONITOR_TEST_ZDX,
// ZDX_MONITOR_TEST_GO) in the sandbox home, with a scheduler PID file that
// names a dead process. Both report the scheduler as not running, the Jobs
// answer equals the one with no PID file at all, and the file is left as it
// was. Without `--observe`, finding the scheduler deletes that file.
func TestRealJobsLeaveAStaleSchedulerPIDFile(t *testing.T) {
	bin, goBin := os.Getenv("ZDX_MONITOR_TEST_ZDX"), os.Getenv("ZDX_MONITOR_TEST_GO")
	if bin == "" || goBin == "" {
		t.Skip("set ZDX_MONITOR_TEST_ZDX to a prebuilt zdx binary and ZDX_MONITOR_TEST_GO to a prebuilt zdx-go")
	}
	t.Setenv("ZDX_GO", goBin)
	home := os.Getenv("ZDX_HOME")
	if err := os.MkdirAll(filepath.Join(home, "jobs"), 0o700); err != nil {
		t.Fatal(err)
	}
	job := "---\nschedule: \"0 8 * * *\"\n---\nReport.\n"
	if err := os.WriteFile(filepath.Join(home, "jobs", "daily-report.md"), []byte(job), 0o600); err != nil {
		t.Fatal(err)
	}
	s := source.New(source.Config{Root: tempDir(t, "r"), Home: home, Zdx: bin})
	ctx := context.Background()

	healthy, err := s.Jobs(ctx)
	if err != nil {
		t.Fatal(err)
	}

	dead := exec.Command("/usr/bin/true")
	if err := dead.Run(); err != nil {
		t.Fatal(err)
	}
	pidFile := filepath.Join(home, "run", "scheduler.pid")
	stale := strconv.Itoa(dead.Process.Pid)
	if err := os.MkdirAll(filepath.Dir(pidFile), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(pidFile, []byte(stale), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Remove(pidFile) })
	left := func(when string) {
		t.Helper()
		if b, err := os.ReadFile(pidFile); err != nil || string(b) != stale {
			t.Fatalf("%s changed the stale PID file: %q %v", when, b, err)
		}
	}

	got, err := s.Jobs(ctx)
	if err != nil {
		t.Fatal(err)
	}
	left("Jobs")
	if !reflect.DeepEqual(got, healthy) {
		t.Fatalf("a stale PID file changed the answer:\n%+v\n%+v", got, healthy)
	}
	if got.Scheduler.Status != "unavailable" || got.Scheduler.Reason == nil || *got.Scheduler.Reason != "scheduler is not running and no scheduler service is installed" {
		t.Fatalf("scheduler: %+v", got.Scheduler)
	}
	if len(got.Jobs) != 1 || got.Jobs[0].Status != "scheduled" || got.Jobs[0].Settings != nil {
		t.Fatalf("jobs: %+v", got.Jobs)
	}

	svc, err := s.Services(ctx)
	if err != nil {
		t.Fatal(err)
	}
	left("Services")
	found := false
	for _, st := range svc.Services {
		if st.Service != "scheduler" {
			continue
		}
		found = true
		if st.Status != "stopped" || st.PID != nil {
			t.Fatalf("scheduler service: %+v", st)
		}
	}
	if !found {
		t.Fatalf("no scheduler row: %+v", svc)
	}

	// The ordinary CLI keeps its maintenance: it removes the stale file.
	cmd := exec.Command(bin, "jobs", "list", "--scheduler", "--json")
	cmd.Env = append(os.Environ(), "ZDX_HOME="+home)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if _, err := os.Stat(pidFile); !os.IsNotExist(err) {
		t.Fatalf("`zdx jobs list --scheduler` must still clean up a stale PID file: %v", err)
	}
}
