package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/tallesborges/zdx/apps/shared/protocol"
	"github.com/tallesborges/zdx/apps/shared/socket"
)

// Blocked is a restart or stop refused because work would be lost: active
// agent runs, or (when the engine service is a target) its in-memory
// workers, queues, and undelivered results.
type Blocked struct {
	Action     string
	ActiveRuns int
	// Engine is what the engine service would lose; "" when nothing.
	Engine string
}

func (b *Blocked) Error() string {
	var s strings.Builder
	fmt.Fprintf(&s, "%s blocked: ", b.Action)
	if b.ActiveRuns > 0 {
		noun, verb := "runs", "are"
		if b.ActiveRuns == 1 {
			noun, verb = "run", "is"
		}
		fmt.Fprintf(&s, "%d active agent %s %s still running", b.ActiveRuns, noun, verb)
		if b.Engine != "" {
			s.WriteString("; ")
		}
	}
	if b.Engine != "" {
		fmt.Fprintf(&s, "the engine service would lose %s", b.Engine)
	}
	return s.String()
}

// guard is the one check before a restart or stop. Active agent runs count
// everywhere. The engine service also loses what only lives in its memory:
// queued worker prompts, workers still starting, worker results not yet
// delivered, and queued or undelivered engine turns. None of those has an
// agent run yet, so they are asked of the service itself.
func (h *Host) guard(action string, services []Service, force bool) error {
	if force {
		return nil
	}
	b := &Blocked{Action: action, ActiveRuns: len(h.ActiveRuns())}
	if contains(services, Engine) {
		b.Engine, _ = h.engineInFlight()
	}
	if b.ActiveRuns > 0 || b.Engine != "" {
		return b
	}
	return nil
}

func contains(services []Service, s Service) bool {
	for _, x := range services {
		if x == s {
			return true
		}
	}
	return false
}

func (h *Host) engineClient() *socket.Client {
	return socket.NewClient(protocol.SocketPath(h.ZdxHome))
}

type workersReply struct {
	Kind    string                    `json:"reply"`
	Workers []protocol.WorkerSnapshot `json:"workers"`
}

// engineInFlight is what a restart of the running engine service would
// lose; false when it is not running or reports itself settled. A running
// service that does not answer counts as busy: its state is unknown.
func (h *Host) engineInFlight() (string, bool) {
	if _, ok := h.runningPID(Engine); !ok {
		return "", false
	}
	c := h.engineClient()
	ctx := context.Background()
	line, _ := protocol.EncodeLine("status", protocol.Status{})
	out, err := c.Call(ctx, line, 0)
	if err != nil {
		return fmt.Sprintf("unknown work (status unavailable: %v)", err), true
	}
	report, err := decodeStatus(out)
	if errors.Is(err, errNotStatus) {
		return "unknown work (unexpected status reply)", true
	}
	if err != nil {
		return fmt.Sprintf("unknown work (status unavailable: decode reply: %v)", err), true
	}
	if report.Settled {
		return "", false
	}
	// Every worker, not only those listed under a thread of this service run.
	var workers []protocol.WorkerSnapshot
	line, _ = protocol.EncodeLine("workers", struct {
		OwnerThreadID *string `json:"owner_thread_id"`
	}{})
	if out, err := c.Call(ctx, line, 0); err == nil {
		var w workersReply
		if json.Unmarshal(out, &w) == nil && w.Kind == "workers" {
			workers = w.Workers
		}
	}
	return inFlightSummary(report, workers), true
}

var errNotStatus = errors.New("not a status reply")

// decodeStatus reads a status reply line with the fields the Rust client
// requires (zdx_engine::orchestration::protocol::StatusReport): a report
// with `settled` and a `threads` array whose threads each have an id, a
// known state, `queued_inputs`, `settled`, and `workers`. A reply Rust
// cannot decode is not trusted as settled. errNotStatus: another reply
// kind (an error reply included).
func decodeStatus(line []byte) (*protocol.StatusReport, error) {
	o, err := object(bytes.TrimSpace(line))
	if err != nil {
		return nil, err
	}
	var kind string
	if err := field(o, "reply", &kind, true); err != nil {
		return nil, err
	}
	if kind != protocol.ReplyStatus {
		return nil, errNotStatus
	}
	var raw json.RawMessage
	if err := field(o, "report", &raw, true); err != nil {
		return nil, err
	}
	ro, err := object(raw)
	if err != nil {
		return nil, fmt.Errorf("report: %w", err)
	}
	r := &protocol.StatusReport{}
	var threads []json.RawMessage
	if err := field(ro, "settled", &r.Settled, true); err != nil {
		return nil, err
	}
	if err := field(ro, "threads", &threads, true); err != nil {
		return nil, err
	}
	for _, t := range threads {
		to, err := object(t)
		if err != nil {
			return nil, fmt.Errorf("thread: %w", err)
		}
		var ts protocol.ThreadStatus
		var settled bool
		var workers []json.RawMessage
		for _, f := range []struct {
			key string
			v   any
		}{{"thread_id", &ts.ThreadID}, {"state", &ts.State}, {"queued_inputs", &ts.QueuedInputs}, {"settled", &settled}, {"workers", &workers}} {
			if err := field(to, f.key, f.v, true); err != nil {
				return nil, fmt.Errorf("thread: %w", err)
			}
		}
		switch ts.State {
		case "idle", "queued", "running", "delivering":
		default:
			return nil, fmt.Errorf("thread %s: unknown state %q", ts.ThreadID, ts.State)
		}
		if ts.QueuedInputs < 0 {
			return nil, fmt.Errorf("thread %s: negative queued_inputs", ts.ThreadID)
		}
		r.Threads = append(r.Threads, ts)
	}
	return r, nil
}

// inFlightSummary names the busy threads and workers of an unsettled
// service.
func inFlightSummary(report *protocol.StatusReport, workers []protocol.WorkerSnapshot) string {
	var parts []string
	for _, t := range report.Threads {
		if t.State != "idle" || t.QueuedInputs > 0 {
			parts = append(parts, fmt.Sprintf("thread %s (%s, %d queued)", t.ThreadID, t.State, t.QueuedInputs))
		}
	}
	for _, w := range workers {
		if w.Status != "running" && w.QueueDepth == 0 {
			continue
		}
		parts = append(parts, fmt.Sprintf("worker %s (%s, %d queued)", w.ThreadID, w.Status, w.QueueDepth))
	}
	if len(parts) == 0 {
		parts = append(parts, "a worker result not yet delivered")
	}
	return strings.Join(parts, ", ")
}

// waitForEngine waits until an engine process other than oldPID answers a
// status request on its socket; false after timeout.
func (h *Host) waitForEngine(oldPID int, hadOld bool, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	c := h.engineClient()
	for {
		pid, ok := h.runningPID(Engine)
		if ok && (!hadOld || pid != oldPID) {
			ctx, cancel := context.WithDeadline(context.Background(), deadline)
			line, _ := protocol.EncodeLine("status", protocol.Status{})
			out, err := c.Call(ctx, line, 0)
			cancel()
			if err == nil {
				if _, err := decodeStatus(out); err == nil {
					return true
				}
			}
		}
		if !time.Now().Before(deadline) {
			return false
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// CheckProgram checks that program can run s before anything changes: it
// must exist, and the bot runs `zdx-go gateway`, never `zdx` (which has no
// bot of its own).
func CheckProgram(s Service, program string) error {
	if s == Bot && filepath.Base(program) == "zdx" {
		return fmt.Errorf("the bot service runs the Go gateway, not zdx (%s); install zdx-go with `just go-install` or pass --program <zdx-go>", program)
	}
	if !isFile(program) {
		step := "just install"
		if s == Bot {
			step = "just go-install"
		}
		return fmt.Errorf("%s not found — run `%s` first", program, step)
	}
	return nil
}

// Install writes the plist of s and bootstraps it into the GUI domain. For
// the engine it is InstallEngine on the Rust engine service, without force.
func (h *Host) Install(s Service, program, root string) (string, error) {
	if s == Engine {
		return h.InstallEngine(program, root, "", false)
	}
	if err := CheckProgram(s, program); err != nil {
		return "", err
	}
	// launchd has no useful notion of the caller's cwd, so a relative root
	// has to be resolved before it reaches the plist.
	root, err := canonicalRoot(root)
	if err != nil {
		return "", err
	}
	if s == Bot {
		warnings, err := h.preflight(program, root)
		if err != nil {
			return "", err
		}
		for _, w := range warnings {
			if h.Warn != nil {
				fmt.Fprintf(h.Warn, "warning: %s preflight: %s\n", program, w)
			}
		}
	}
	if err := h.writeAndBootstrap(s, h.RenderPlist(s, program, root)); err != nil {
		return "", err
	}
	return fmt.Sprintf("Installed and started %s (%s)", s, h.PlistPath(s)), nil
}

// InstallCoordinator is InstallEngine on the Go coordinator of the install
// root generations.
func (h *Host) InstallCoordinator(program, root, generations string, force bool) (string, error) {
	if generations == "" {
		return "", errors.New("the Go coordinator needs an install root of generations")
	}
	return h.InstallEngine(program, root, generations, force)
}

// InstallEngine installs the engine service: the Rust `zdx engine serve`
// when generations is "", else the Go coordinator through `zdx engine
// launch --generations GENERATIONS` (program stays the launchd job; see
// Generation). Everything is checked before anything changes: the
// program, and for the coordinator the program's launcher and the
// generation `current` names (CheckGeneration). A reinstall over an
// installed engine (a switch between the two, or the same mode with another
// root) has the guard of a restart unless force: the running service's
// queues, workers, and holds live in its memory only. It then waits until
// the new engine answers on its socket.
func (h *Host) InstallEngine(program, root, generations string, force bool) (string, error) {
	if err := CheckProgram(Engine, program); err != nil {
		return "", err
	}
	root, err := canonicalRoot(root)
	if err != nil {
		return "", err
	}
	var gen *Generation
	if generations != "" {
		if !filepath.IsAbs(generations) {
			return "", fmt.Errorf("the install root %s is not an absolute path", generations)
		}
		if err := h.checkLauncher(program); err != nil {
			return "", err
		}
		if gen, err = h.CheckGeneration(generations); err != nil {
			return "", fmt.Errorf("%w; the engine service was not changed", err)
		}
	}
	installed, err := h.InstalledLaunch(Engine)
	if err != nil {
		return "", err
	}
	// Any reinstall over an installed engine replaces its process: a mode
	// switch, or the same mode with another root or program. Both have the
	// guard and wait for the new engine.
	replacing := installed != nil
	if replacing {
		action := "reinstall engine"
		if installed.Generations != generations {
			action = "switch engine"
		}
		if err := h.guard(action, []Service{Engine}, force); err != nil {
			return "", err
		}
	}
	oldPID, hadOld := h.runningPID(Engine)
	plist := h.RenderPlist(Engine, program, root)
	if gen != nil {
		plist = h.RenderCoordinatorPlist(program, root, generations)
	}
	if err := h.writeAndBootstrap(Engine, plist); err != nil {
		return "", err
	}
	msg := fmt.Sprintf("Installed and started %s (%s)", Engine, h.PlistPath(Engine))
	if gen != nil {
		msg = fmt.Sprintf("Installed and started %s on the Go coordinator, generation %s (%s)", Engine, gen.ID, h.PlistPath(Engine))
	}
	if replacing && !h.waitForEngine(oldPID, hadOld, h.Timing.EngineReady) {
		return "", fmt.Errorf("%s; it did not answer on its socket within %ds: see `zdx service logs engine --err`", msg, int(h.Timing.EngineReady/time.Second))
	}
	return msg, nil
}

// writeAndBootstrap replaces the plist of s with plist and bootstraps it.
func (h *Host) writeAndBootstrap(s Service, plist string) error {
	path := h.PlistPath(s)
	if pid, ok := h.runningPID(s); ok && !isFile(path) {
		return fmt.Errorf("%s is already running (PID %d) outside launchd — stop it first, then re-run install", s, pid)
	}
	if err := os.MkdirAll(h.logsDir(), 0o777); err != nil {
		return fmt.Errorf("create log dir %s: %w", h.logsDir(), err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o777); err != nil {
		return fmt.Errorf("create LaunchAgents dir %s: %w", filepath.Dir(path), err)
	}
	// Installing over a loaded agent leaves launchd holding the old plist.
	if isFile(path) {
		_ = h.Launchd.Run("bootout", h.serviceTarget(s))
		h.waitUntilUnloaded(s)
	}
	if err := os.WriteFile(path, []byte(plist), 0o666); err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	return h.Launchd.Run("bootstrap", h.domainTarget(), path)
}

// preflightOutputCap is how much preflight output is kept.
const preflightOutputCap = 64 * 1024

type preflightReport struct {
	Service  *string
	Ready    *bool
	Problems []string
	Warnings []string
}

// parsePreflight reads the report as Rust did: exact keys, `ready`
// required, `problems` and `warnings` arrays when present.
func parsePreflight(b []byte) (preflightReport, error) {
	var r preflightReport
	o, err := object(bytes.TrimSpace(b))
	if err != nil {
		return r, err
	}
	var ready bool
	if err := field(o, "ready", &ready, true); err != nil {
		return r, err
	}
	r.Ready = &ready
	for key, v := range map[string]*[]string{"problems": &r.Problems, "warnings": &r.Warnings} {
		if raw, ok := o[key]; ok && isNull(raw) {
			return r, fmt.Errorf("field `%s`: null", key)
		}
		if err := field(o, key, v, false); err != nil {
			return r, err
		}
	}
	return r, field(o, "service", &r.Service, false)
}

// lookPathIn finds a bare program name on path, as a shell would.
func lookPathIn(name, path string) (string, error) {
	for _, dir := range filepath.SplitList(path) {
		p := filepath.Join(dir, name)
		if info, err := os.Stat(p); err == nil && info.Mode().IsRegular() && info.Mode()&0o111 != 0 {
			return p, nil
		}
	}
	return "", fmt.Errorf("%s not found on the service PATH", name)
}

type capped struct {
	buf []byte
	max int
}

func (c *capped) Write(p []byte) (int, error) {
	if room := c.max - len(c.buf); room > 0 {
		c.buf = append(c.buf, p[:min(room, len(p))]...)
	}
	return len(p), nil
}

func exitText(state *os.ProcessState) string {
	if state.Exited() {
		return fmt.Sprintf("exit status: %d", state.ExitCode())
	}
	return state.String()
}

// preflight runs `<program> gateway preflight --root ROOT --json`, read-only
// by contract, before the bot service is replaced. It goes on only when the
// program exits 0 and reports `"ready": true`; it returns the warnings.
// Nothing changed when it fails.
func (h *Host) preflight(program, root string) ([]string, error) {
	timeout := h.Timing.Preflight
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, program, "gateway", "preflight", "--root", root, "--json")
	// The engine path and PATH launchd will give it (RenderPlist). A bare
	// name is looked up on that PATH, as launchd will run it.
	cmd.Env = append(os.Environ(), "ZDX_BIN="+h.DefaultProgram(), "PATH="+h.agentPath())
	if !strings.Contains(program, "/") {
		cmd.Path, cmd.Err = lookPathIn(program, h.agentPath())
	}
	out := &capped{max: preflightOutputCap}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = nil, out, io.Discard
	// A child the program left holding stdout must not keep this waiting.
	cmd.WaitDelay = time.Second
	err := cmd.Run()
	if ctx.Err() == context.DeadlineExceeded {
		return nil, fmt.Errorf("%s preflight did not finish in %ds; the bot service was not changed", program, int(timeout/time.Second))
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return nil, fmt.Errorf("%s preflight failed (%s); the bot service was not changed", program, exitText(exit.ProcessState))
	}
	if err != nil {
		return nil, fmt.Errorf("run %s preflight: %w", program, err)
	}
	report, err := parsePreflight(out.buf)
	if err != nil {
		return nil, fmt.Errorf("%s preflight printed no valid report; the bot service was not changed: %v", program, err)
	}
	if report.Service != nil && *report.Service != "bot" {
		return nil, fmt.Errorf("%s preflight reports service Some(%q), not bot; the bot service was not changed", program, *report.Service)
	}
	if !*report.Ready {
		reason := "no reason given"
		if len(report.Problems) > 0 {
			reason = strings.Join(report.Problems, "\n- ")
		}
		return nil, fmt.Errorf("%s is not ready to run the bot service; nothing was changed:\n- %s", program, reason)
	}
	return report.Warnings, nil
}

// Uninstall boots the agent out and removes its plist.
func (h *Host) Uninstall(s Service) (string, error) {
	plist := h.PlistPath(s)
	if !isFile(plist) {
		return fmt.Sprintf("%s is not installed", s), nil
	}
	_ = h.Launchd.Run("bootout", h.serviceTarget(s))
	if err := os.Remove(plist); err != nil {
		return "", fmt.Errorf("remove %s: %w", plist, err)
	}
	return fmt.Sprintf("Uninstalled %s", s), nil
}

// Start bootstraps an installed agent (`RunAtLoad` starts it).
func (h *Host) Start(s Service) (string, error) {
	if err := h.requireInstalled(s); err != nil {
		return "", err
	}
	if pid, ok := h.runningPID(s); ok {
		return fmt.Sprintf("%s is already running (PID %d)", s, pid), nil
	}
	var err error
	if h.Launchd.Loaded(h.serviceTarget(s)) {
		err = h.Launchd.Run("kickstart", h.serviceTarget(s))
	} else {
		err = h.Launchd.Run("bootstrap", h.domainTarget(), h.PlistPath(s))
	}
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("Started %s", s), nil
}

// Stop boots the agent out so it stays stopped until an explicit start. It
// has the guard of a restart unless force.
func (h *Host) Stop(s Service, force bool) (string, error) {
	if err := h.requireInstalled(s); err != nil {
		return "", err
	}
	if err := h.guard("stop", []Service{s}, force); err != nil {
		return "", err
	}
	if err := h.Launchd.Run("bootout", h.serviceTarget(s)); err != nil {
		return "", err
	}
	return fmt.Sprintf("Stopped %s", s), nil
}

// restartOrder: the engine first, the bot last, because the bot needs the
// engine socket for every message.
func restartOrder(services []Service) []Service {
	var out []Service
	for _, s := range []Service{Engine, Scheduler, Bot} {
		if contains(services, s) {
			out = append(out, s)
		}
	}
	return out
}

// Restart restarts services after one shared check: every service is
// installed, and (unless force) nothing would be lost. A restarted engine
// service is waited for until it answers on its socket, before the next
// service restarts. A refusal changes no service.
func (h *Host) Restart(services []Service, force bool) ([]string, error) {
	if err := h.guard("restart", services, force); err != nil {
		return nil, err
	}
	// Fail before any restart: restarting the bot onto a build that needs a
	// missing service would leave it half deployed.
	for _, s := range services {
		if err := h.requireInstalled(s); err != nil {
			return nil, err
		}
	}
	var messages []string
	for _, s := range restartOrder(services) {
		oldPID, hadOld := h.runningPID(s)
		message, err := h.restartUnchecked(s)
		if err != nil {
			return nil, err
		}
		// The new process writes its PID file before it binds the socket,
		// so without this wait the bot would find no engine service.
		if s == Engine && !h.waitForEngine(oldPID, hadOld, h.Timing.EngineReady) {
			message = fmt.Sprintf("%s; it did not answer on its socket within %ds", message, int(h.Timing.EngineReady/time.Second))
		}
		messages = append(messages, message)
	}
	return messages, nil
}

// RestartPeers restarts what the bot restarts before it exits itself
// (Telegram `/restart`): the scheduler, plus the engine service when it is
// installed. Guarded like Restart unless force.
func (h *Host) RestartPeers(force bool) ([]string, error) {
	services := []Service{Scheduler}
	if h.Installed(Engine) {
		services = append(services, Engine)
	}
	return h.Restart(services, force)
}

func (h *Host) restartUnchecked(s Service) (string, error) {
	if err := h.requireInstalled(s); err != nil {
		return "", err
	}
	root, outdated, err := h.OutdatedRoot(s)
	if err != nil {
		return "", err
	}
	if outdated {
		return h.reinstall(s, root)
	}
	// A stale or missing PID file does not mean launchd dropped the job, and
	// bootstrapping a job the domain still holds fails with
	// `5: Input/output error`.
	if !h.Launchd.Loaded(h.serviceTarget(s)) {
		if err := h.Launchd.Run("bootstrap", h.domainTarget(), h.PlistPath(s)); err != nil {
			return "", err
		}
		return fmt.Sprintf("Started %s", s), nil
	}
	oldPID, hadOld := h.runningPID(s)
	if err := h.Launchd.Run("kickstart", "-k", h.serviceTarget(s)); err != nil {
		return "", err
	}
	if !hadOld {
		return fmt.Sprintf("Started %s", s), nil
	}
	if pid, ok := h.waitForNewPID(s, oldPID); ok {
		return fmt.Sprintf("Restarted %s (PID %d → %d)", s, oldPID, pid), nil
	}
	return fmt.Sprintf("Restarted %s", s), nil
}

// reinstall installs s again with its default program and installed root,
// for an outdated definition. The caller has checked that nothing would be
// lost.
func (h *Host) reinstall(s Service, root string) (string, error) {
	if l, err := h.InstalledLaunch(s); err == nil && l != nil && l.ZdxHome != nil &&
		!samePath(*l.ZdxHome, h.ZdxHome) {
		return "", fmt.Errorf("%s runs with ZDX_HOME %s, not %s; restart it from that home", s, *l.ZdxHome, h.ZdxHome)
	}
	if l, err := h.InstalledLaunch(s); err == nil && l != nil && s == Engine && l.Generations != "" {
		if _, err := h.InstallCoordinator(h.DefaultProgram(), root, l.Generations, true); err != nil {
			return "", err
		}
		return fmt.Sprintf("Restarted %s with its updated service definition", s), nil
	}
	if _, err := h.Install(s, h.DefaultProgramFor(s), root); err != nil {
		return "", err
	}
	return fmt.Sprintf("Restarted %s with its updated service definition", s), nil
}

// samePath compares paths as Rust's `Path` equality does: by components,
// so repeated separators, a trailing separator, and `.` components do not
// count, but `..` does (it is not resolved).
func samePath(a, b string) bool {
	parts := func(p string) []string {
		var out []string
		for i, c := range strings.Split(p, "/") {
			if c == "" || (c == "." && i > 0) {
				continue
			}
			out = append(out, c)
		}
		return out
	}
	pa, pb := parts(a), parts(b)
	if strings.HasPrefix(a, "/") != strings.HasPrefix(b, "/") || len(pa) != len(pb) {
		return false
	}
	for i := range pa {
		if pa[i] != pb[i] {
			return false
		}
	}
	return true
}

// waitForNewPID polls the PID file briefly so a restart can report the
// replacement PID.
func (h *Host) waitForNewPID(s Service, old int) (int, bool) {
	for range h.Timing.Polls {
		if pid, ok := h.runningPID(s); ok && pid != old {
			return pid, true
		}
		time.Sleep(h.Timing.Poll)
	}
	return 0, false
}

// waitUntilUnloaded waits for a booted-out job to leave the domain:
// `bootout` returns before launchd finishes tearing the job down, and
// bootstrapping into a domain that still holds it fails with
// `Bootstrap failed: 5: Input/output error`.
func (h *Host) waitUntilUnloaded(s Service) {
	for range h.Timing.Polls {
		if !h.Launchd.Loaded(h.serviceTarget(s)) {
			return
		}
		time.Sleep(h.Timing.Poll)
	}
}
