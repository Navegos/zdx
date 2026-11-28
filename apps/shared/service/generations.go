package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"time"
)

// The engine service on the Go coordinator runs from an install root of
// generations:
//
//	<root>/generations/<id>/{zdx-go,zdx,manifest.json}
//	<root>/current -> generations/<id>
//
// A generation is one build's pair, written whole by Stage and never
// changed afterwards. Use moves `current` by an atomic rename; a rollback
// is Use of the earlier generation. The launchd job stays the stable
// `~/.local/bin/zdx`, which runs `engine launch --generations ROOT`: it
// resolves `current` once and starts that generation's `zdx-go coordinator
// serve` with the same generation's `zdx` as the pinned runner, as its
// child. A running coordinator keeps its generation until it exits; the
// next start takes the generation `current` names then.
//
// The launcher stays the parent on purpose. macOS records privacy (TCC)
// grants of a command-line tool by its path, and charges the whole launchd
// job's process tree to the job's own process: a generation path as the
// job would be a new client for every grant, at every install.

// generationNames are the binaries of a generation and their signing
// identifiers (the `just install`/`just go-install` ones).
var generationNames = []struct{ file, identifier string }{{"zdx-go", "dev.zdx.go"}, {"zdx", "dev.zdx.cli"}}

var generationID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

// DefaultGenerations is the install root the engine's generations go to:
// `~/.local/lib/zdx`.
func (h *Host) DefaultGenerations() string {
	return filepath.Join(h.Home, ".local", "lib", "zdx")
}

// Generation is one staged build pair.
type Generation struct {
	ID   string `json:"id"`
	Path string `json:"path"`
	// Current: `current` names it.
	Current bool `json:"current"`
	// InUse are the processes whose executable is one of its binaries.
	InUse []int `json:"in_use"`
	// Manifest is what Stage recorded; nil when it cannot be read.
	Manifest *Manifest `json:"manifest"`
}

// Manifest is `manifest.json` of a generation.
type Manifest struct {
	ID       string         `json:"id"`
	StagedAt time.Time      `json:"staged_at"`
	Files    []ManifestFile `json:"files"`
	// Check is what `zdx-go coordinator check` printed for the pair.
	Check string `json:"check"`
}

// ManifestFile is one binary of a generation.
type ManifestFile struct {
	Name    string `json:"name"`
	Source  string `json:"source"`
	SHA256  string `json:"sha256"`
	Version string `json:"version"`
	// Requirement is its designated requirement (`codesign -d -r-`), ""
	// when unsigned or not on macOS.
	Requirement string `json:"requirement"`
}

// StageOptions is one Stage.
type StageOptions struct {
	Generations string
	ID          string
	Zdx         string
	ZdxGo       string
	// Sign is the codesign identity (ZDX_CODESIGN_ID); "" keeps each
	// binary's own signature.
	Sign string
}

func generationsDir(root string) string { return filepath.Join(root, "generations") }

// Stage writes generation opts.ID from the two binaries: copied into a
// temporary directory, signed when opts.Sign is set, verified, checked as a
// pair (`zdx-go coordinator check`), made read-only, and only then renamed
// into place. An existing generation is never replaced. Nothing else
// changes: `current` and every running service stay as they are.
func (h *Host) Stage(opts StageOptions) (*Generation, error) {
	if !generationID.MatchString(opts.ID) || opts.ID == "current" {
		return nil, fmt.Errorf("invalid generation id %q (letters, digits, '.', '_', '-')", opts.ID)
	}
	if !filepath.IsAbs(opts.Generations) {
		return nil, fmt.Errorf("the install root %s is not an absolute path", opts.Generations)
	}
	dir := generationsDir(opts.Generations)
	dest := filepath.Join(dir, opts.ID)
	if _, err := os.Lstat(dest); err == nil {
		return nil, fmt.Errorf("generation %s already exists (%s); a generation never changes once staged: stage the build under a new id", opts.ID, dest)
	}
	sources := map[string]string{"zdx": opts.Zdx, "zdx-go": opts.ZdxGo}
	for name, src := range sources {
		if src == "" || !isFile(src) {
			return nil, fmt.Errorf("the %s to stage (%q) is not a file", name, src)
		}
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	tmp, err := os.MkdirTemp(dir, ".stage-"+opts.ID+"-")
	if err != nil {
		return nil, err
	}
	done := false
	defer func() {
		if !done {
			_ = makeWritable(tmp)
			_ = os.RemoveAll(tmp)
		}
	}()
	m := &Manifest{ID: opts.ID, StagedAt: h.now().UTC()}
	for _, g := range generationNames {
		path := filepath.Join(tmp, g.file)
		if err := copyFile(sources[g.file], path); err != nil {
			return nil, err
		}
		if opts.Sign != "" {
			if out, err := exec.Command("codesign", "--force", "--sign", opts.Sign, "--identifier", g.identifier, path).CombinedOutput(); err != nil {
				return nil, fmt.Errorf("codesign %s: %v: %s", g.file, err, strings.TrimSpace(string(out)))
			}
		}
		if runtime.GOOS == "darwin" {
			if out, err := exec.Command("codesign", "--verify", "--strict", path).CombinedOutput(); err != nil {
				return nil, fmt.Errorf("%s has no valid signature: %v: %s", g.file, err, strings.TrimSpace(string(out)))
			}
		}
		sum, err := fileSHA256(path)
		if err != nil {
			return nil, err
		}
		version, err := binaryVersion(g.file, path)
		if err != nil {
			return nil, err
		}
		m.Files = append(m.Files, ManifestFile{Name: g.file, Source: sources[g.file], SHA256: sum, Version: version, Requirement: requirement(path)})
	}
	if m.Check, err = checkPair(tmp); err != nil {
		return nil, err
	}
	b, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(tmp, "manifest.json"), append(b, '\n'), 0o444); err != nil {
		return nil, err
	}
	for _, g := range generationNames {
		if err := os.Chmod(filepath.Join(tmp, g.file), 0o555); err != nil {
			return nil, err
		}
	}
	if err := os.Chmod(tmp, 0o555); err != nil {
		return nil, err
	}
	if err := os.Rename(tmp, dest); err != nil {
		return nil, err
	}
	done = true
	return h.generation(opts.Generations, opts.ID)
}

// Use points `current` at generation id: checked first (CheckGeneration's
// pair check on its final path), then a new link renamed over the old one,
// so a reader sees the old or the new generation, never neither. It
// returns the generation `current` named before ("" when none). A running
// coordinator keeps its own generation until it is restarted.
func (h *Host) Use(root, id string) (previous string, err error) {
	g, err := h.generation(root, id)
	if err != nil {
		return "", err
	}
	if _, err := checkPair(g.Path); err != nil {
		return "", err
	}
	previous, _ = currentID(root)
	link := filepath.Join(root, "current")
	tmp := filepath.Join(root, fmt.Sprintf(".current-%d", os.Getpid()))
	_ = os.Remove(tmp)
	if err := os.Symlink(filepath.Join("generations", id), tmp); err != nil {
		return "", err
	}
	if err := os.Rename(tmp, link); err != nil {
		_ = os.Remove(tmp)
		return "", err
	}
	return previous, nil
}

// CheckGeneration is the generation `current` names, checked as a launch
// would find it: under the root's generations, both binaries present, and
// the pair passing `zdx-go coordinator check`.
func (h *Host) CheckGeneration(root string) (*Generation, error) {
	id, err := currentID(root)
	if err != nil {
		return nil, err
	}
	g, err := h.generation(root, id)
	if err != nil {
		return nil, err
	}
	if _, err := checkPair(g.Path); err != nil {
		return nil, err
	}
	return g, nil
}

// Generations lists the generations of root, oldest id first.
func (h *Host) Generations(root string) ([]Generation, error) {
	entries, err := os.ReadDir(generationsDir(root))
	if errors.Is(err, fs.ErrNotExist) {
		return []Generation{}, nil
	}
	if err != nil {
		return nil, err
	}
	out := []Generation{}
	for _, e := range entries {
		if !e.IsDir() || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		g, err := h.generation(root, e.Name())
		if err != nil {
			g = &Generation{ID: e.Name(), Path: filepath.Join(generationsDir(root), e.Name()), InUse: []int{}}
		}
		out = append(out, *g)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

// Prune removes generation id: never the current one, never one a process
// runs from. Nothing removes a generation but this.
func (h *Host) Prune(root, id string) error {
	g, err := h.generation(root, id)
	if err != nil {
		return err
	}
	if g.Current {
		return fmt.Errorf("generation %s is current; use another one first", id)
	}
	if len(g.InUse) > 0 {
		return fmt.Errorf("generation %s is in use by PID %v; prune it once they exit", id, g.InUse)
	}
	if err := makeWritable(g.Path); err != nil {
		return err
	}
	return os.RemoveAll(g.Path)
}

// RunningGeneration is the generation the running engine service's process
// runs from, "" when it runs none (stopped, or the Rust engine service).
func (h *Host) RunningGeneration(root string) string {
	pid, ok := h.runningPID(Engine)
	if !ok {
		return ""
	}
	exe, ok := executableOf(pid)
	if !ok {
		return ""
	}
	return generationOf(root, exe)
}

func generationOf(root, exe string) string {
	dir := generationsDir(root)
	if r, err := filepath.EvalSymlinks(dir); err == nil {
		dir = r
	}
	if r, err := filepath.EvalSymlinks(exe); err == nil {
		exe = r
	}
	rel, err := filepath.Rel(dir, exe)
	if err != nil || strings.HasPrefix(rel, "..") {
		return ""
	}
	id, _, ok := strings.Cut(rel, string(filepath.Separator))
	if !ok {
		return ""
	}
	return id
}

func (h *Host) generation(root, id string) (*Generation, error) {
	if !generationID.MatchString(id) {
		return nil, fmt.Errorf("invalid generation id %q", id)
	}
	path := filepath.Join(generationsDir(root), id)
	info, err := os.Stat(path)
	if err != nil || !info.IsDir() {
		return nil, fmt.Errorf("no generation %s under %s", id, root)
	}
	for _, g := range generationNames {
		if err := executable(filepath.Join(path, g.file)); err != nil {
			return nil, fmt.Errorf("generation %s is incomplete: %w", id, err)
		}
	}
	g := &Generation{ID: id, Path: path, InUse: []int{}}
	if cur, err := currentID(root); err == nil && cur == id {
		g.Current = true
	}
	if b, err := os.ReadFile(filepath.Join(path, "manifest.json")); err == nil {
		var m Manifest
		if json.Unmarshal(b, &m) == nil {
			g.Manifest = &m
		}
	}
	if exes, err := processExecutables(); err == nil {
		for pid, exe := range exes {
			if generationOf(root, exe) == id {
				g.InUse = append(g.InUse, pid)
			}
		}
		sort.Ints(g.InUse)
	}
	return g, nil
}

// currentID is the generation `current` links to.
func currentID(root string) (string, error) {
	link := filepath.Join(root, "current")
	target, err := os.Readlink(link)
	if err != nil {
		return "", fmt.Errorf("%s is not a link to a generation: %w", link, err)
	}
	dir, id := filepath.Split(filepath.Clean(target))
	if filepath.Clean(dir) != "generations" || !generationID.MatchString(id) {
		return "", fmt.Errorf("%s links to %s, not generations/<id>", link, target)
	}
	return id, nil
}

func executable(path string) error {
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() || info.Mode()&0o111 == 0 {
		return fmt.Errorf("%s is missing or not executable", path)
	}
	return nil
}

// checkLauncher checks that program has `engine launch` before a plist
// that runs it is written: an older zdx would exit at every start.
func (h *Host) checkLauncher(program string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, program, "engine", "launch", "--help")
	cmd.Env = append(os.Environ(), "PATH="+h.agentPath())
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("%s has no `engine launch` (%v: %s); install this build's zdx first", program, err, firstLine(out))
	}
	return nil
}

// checkPair runs the pair's `zdx-go coordinator check --runner zdx`.
func checkPair(dir string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, filepath.Join(dir, "zdx-go"), "coordinator", "check", "--runner", filepath.Join(dir, "zdx"))
	cmd.Env = os.Environ()
	var stdout, stderr strings.Builder
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	cmd.WaitDelay = time.Second
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("the pair in %s fails `zdx-go coordinator check`: %v: %s", dir, err, strings.TrimSpace(stderr.String()))
	}
	return strings.TrimSpace(stdout.String()), nil
}

func binaryVersion(name, path string) (string, error) {
	arg := "--version"
	if name == "zdx-go" {
		arg = "version"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, path, arg).Output()
	if err != nil {
		return "", fmt.Errorf("%s %s: %w", path, arg, err)
	}
	return strings.TrimSpace(string(out)), nil
}

func requirement(path string) string {
	if runtime.GOOS != "darwin" {
		return ""
	}
	out, err := exec.Command("codesign", "-d", "-r-", path).CombinedOutput()
	if err != nil {
		return ""
	}
	for _, l := range strings.Split(string(out), "\n") {
		if v, ok := strings.CutPrefix(l, "designated => "); ok {
			return v
		}
	}
	return ""
}

func firstLine(b []byte) string {
	l, _, _ := strings.Cut(strings.TrimSpace(string(b)), "\n")
	return l
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o755)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

func fileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// makeWritable gives the owner write access again under dir, so a pruned
// or failed stage can be removed.
func makeWritable(dir string) error {
	return filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		return os.Chmod(path, info.Mode().Perm()|0o200)
	})
}
