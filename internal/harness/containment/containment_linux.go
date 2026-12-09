//go:build linux

package containment

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

type linuxGroup struct {
	file *os.File
	path string
	mu   sync.Mutex
	done bool
}

// Prepare creates a private cgroup v2 below the caller's delegated cgroup.
// It fails closed when the host does not delegate a writable memory cgroup.
// The limit is installed before exec via SysProcAttr.UseCgroupFD, avoiding a
// post-Start window where a runaway child could escape the budget.
func Prepare(limit uint64) (Group, error) {
	if limit == 0 {
		return nil, errors.New("harness containment: memory limit must be positive")
	}
	current, err := currentCgroupPath()
	if err != nil {
		return nil, err
	}
	parent, err := launchParent(current)
	if err != nil {
		return nil, err
	}
	if err := pruneOrphanGroups(parent); err != nil {
		return nil, err
	}
	name := fmt.Sprintf("agent-overflow-%d-%d", os.Getpid(), time.Now().UnixNano())
	path := filepath.Join(parent, name)
	if err := os.Mkdir(path, 0o700); err != nil {
		return nil, fmt.Errorf("create cgroup %s: %w", path, err)
	}
	remove := func() { _ = os.Remove(path) }
	if err := writeCgroupValue(filepath.Join(path, "memory.max"), strconv.FormatUint(limit, 10)); err != nil {
		remove()
		return nil, fmt.Errorf("set memory.max: %w", err)
	}
	// Swap is part of the aggregate memory budget. If this controller is not
	// available, keeping swap unlimited defeats the OOM protection promise.
	if err := writeCgroupValue(filepath.Join(path, "memory.swap.max"), "0"); err != nil {
		remove()
		return nil, fmt.Errorf("set memory.swap.max: %w", err)
	}
	if err := writeCgroupValue(filepath.Join(path, "memory.oom.group"), "1"); err != nil {
		remove()
		return nil, fmt.Errorf("set memory.oom.group: %w", err)
	}
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_CLOEXEC, 0)
	if err != nil {
		remove()
		return nil, fmt.Errorf("open cgroup %s: %w", path, err)
	}
	return &linuxGroup{file: file, path: path}, nil
}

// launchParent returns the cgroup a launch group is created in. Inside the
// service's delegated leaf that is the unit root, whose memory controller the
// service owns and enables for its children; the root holds no processes, so
// the kernel accepts it. Anywhere else it is the caller's own cgroup, and a
// host that has not delegated memory there fails at memory.max.
func launchParent(current string) (string, error) {
	if filepath.Base(current) != ServiceSubgroup {
		return current, nil
	}
	root := filepath.Dir(current)
	if err := enableMemoryController(root); err != nil {
		return "", fmt.Errorf("delegate memory below %s: %w", root, err)
	}
	return root, nil
}

func enableMemoryController(cgroup string) error {
	enabled, err := os.ReadFile(filepath.Join(cgroup, "cgroup.subtree_control"))
	if err != nil {
		return err
	}
	if slices.Contains(strings.Fields(string(enabled)), "memory") {
		return nil
	}
	return writeCgroupValue(filepath.Join(cgroup, "cgroup.subtree_control"), "+memory")
}

// PrepareWithFallback retains a hard per-process data-segment limit when a
// host exposes cgroup v2 but does not delegate a writable subtree, as is
// common in developer containers and WSL. RLIMIT_AS prevents Go and Node from
// reserving their normal runtime address space before boot, so the fallback is
// weaker than the aggregate cgroup limit. The caller records the reason and
// keeps the host-floor watchdog armed.
func PrepareWithFallback(limit uint64) (Group, string, error) {
	group, err := Prepare(limit)
	if err == nil {
		return group, "cgroup-v2", nil
	}
	if limit/1024 == 0 {
		return nil, "", err
	}
	return &linuxFallbackGroup{limit: limit}, "rlimit-data-fallback: " + err.Error(), nil
}

type linuxFallbackGroup struct {
	limit      uint64
	configured bool
	// launcherCmdline is the launcher's /proc cmdline. It names the launcher
	// until the launcher execs the configured command.
	launcherCmdline string
}

// launcherExecTimeout bounds Adopt's wait for the exec: the fallback's
// launcher runs two shell builtins before its exec.
var launcherExecTimeout = 10 * time.Second

func (g *linuxFallbackGroup) Configure(cmd *exec.Cmd) error {
	if cmd == nil {
		return errors.New("harness containment: nil command")
	}
	if g == nil || g.limit/1024 == 0 {
		return errors.New("harness containment: invalid fallback memory limit")
	}
	if g.configured {
		return errors.New("harness containment: command already configured")
	}
	if cmd.Path == "" || len(cmd.Args) == 0 {
		return errors.New("harness containment: command has no executable")
	}
	args := append([]string(nil), cmd.Args...)
	limit := strconv.FormatUint(g.limit/1024, 10)
	script := `limit="$1"; shift; ulimit -d "$limit" || { printf '%s\n' 'harness containment: setrlimit(RLIMIT_DATA) failed' >&2; exit 125; }; exec "$@"`
	cmd.Path = "/bin/sh"
	cmd.Args = append([]string{"sh", "-c", script, "agent-overflow-memory-limit", limit}, args...)
	g.launcherCmdline = strings.Join(cmd.Args, "\x00") + "\x00"
	g.configured = true
	return nil
}

// Adopt returns once the launcher has exec'd the configured command, so a
// process identity recorded afterwards names that command rather than the
// shell. A launcher that exits instead, because the limit was refused or the
// command could not run, also ends the wait; the caller observes that exit.
func (g *linuxFallbackGroup) Adopt(cmd *exec.Cmd) error {
	if cmd == nil || cmd.Process == nil {
		return errors.New("harness containment: cannot adopt nil process")
	}
	if g == nil || !g.configured {
		return errors.New("harness containment: command was not configured")
	}
	return awaitExec(cmd.Process.Pid, g.launcherDone)
}

// awaitExec polls the process's /proc directory until done reports true,
// bounded by launcherExecTimeout.
func awaitExec(pid int, done func(proc string) (bool, error)) error {
	proc := filepath.Join("/proc", strconv.Itoa(pid))
	deadline := time.Now().Add(launcherExecTimeout)
	for {
		ok, err := done(proc)
		if err != nil {
			return fmt.Errorf("harness containment: inspect process %d: %w", pid, err)
		}
		if ok {
			return nil
		}
		if !time.Now().Before(deadline) {
			return fmt.Errorf("harness containment: process %d did not exec the command within %s", pid, launcherExecTimeout)
		}
		time.Sleep(time.Millisecond)
	}
}

// launcherDone reports whether the process has left the launcher, by exec or
// by exit. cmd.Start can return while /proc still shows the forked child
// before its exec of the launcher, with the parent's cmdline; the kernel
// clears PF_FORKNOEXEC only after the exec replaces the address space, so
// the flag is read before the cmdline. An exec installs the new executable
// before it publishes the new arguments, so an empty cmdline is an exec in
// progress while the process still has an executable, and an exit once it
// has none.
func (g *linuxFallbackGroup) launcherDone(proc string) (bool, error) {
	waiting, err := awaitingExec(proc)
	if err != nil || waiting {
		return false, err
	}
	cmdline, err := os.ReadFile(filepath.Join(proc, "cmdline"))
	if err != nil {
		return false, err
	}
	if len(cmdline) > 0 {
		return string(cmdline) != g.launcherCmdline, nil
	}
	if _, err := os.Readlink(filepath.Join(proc, "exe")); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return true, nil
		}
		return false, err
	}
	return false, nil
}

// pfForkNoExec is the kernel's PF_FORKNOEXEC task flag: forked, not yet
// exec'd.
const pfForkNoExec = 0x40

// awaitingExec reports whether the process at proc is alive and has not
// exec'd since its fork. A child that exited before its exec keeps
// PF_FORKNOEXEC as a zombie; it is not awaiting anything, and the caller's
// wait reports its exit. The command name in stat is parenthesized and may
// hold spaces, so fields are counted from the last ")": the state is the
// first and the flags the seventh.
func awaitingExec(proc string) (bool, error) {
	stat, err := os.ReadFile(filepath.Join(proc, "stat"))
	if err != nil {
		return false, err
	}
	end := bytes.LastIndexByte(stat, ')')
	if end < 0 {
		return false, fmt.Errorf("malformed %s", filepath.Join(proc, "stat"))
	}
	fields := strings.Fields(string(stat[end+1:]))
	if len(fields) < 7 {
		return false, fmt.Errorf("malformed %s", filepath.Join(proc, "stat"))
	}
	switch fields[0] {
	case "Z", "X", "x":
		return false, nil
	}
	flags, err := strconv.ParseUint(fields[6], 10, 64)
	if err != nil {
		return false, fmt.Errorf("parse flags in %s: %w", filepath.Join(proc, "stat"), err)
	}
	return flags&pfForkNoExec != 0, nil
}

func (g *linuxFallbackGroup) Close() error { return nil }

func pruneOrphanGroups(parent string) error {
	entries, err := os.ReadDir(parent)
	if err != nil {
		return fmt.Errorf("scan harness cgroups: %w", err)
	}
	for _, entry := range entries {
		if !strings.HasPrefix(entry.Name(), "agent-overflow-") || !entry.IsDir() {
			continue
		}
		if creatorAlive(entry.Name()) {
			continue
		}
		path := filepath.Join(parent, entry.Name())
		procs, err := os.ReadFile(filepath.Join(path, "cgroup.procs"))
		if errors.Is(err, os.ErrNotExist) {
			// Another launch's sweep removed it first.
			continue
		}
		if err != nil {
			return fmt.Errorf("inspect orphan cgroup %s: %w", path, err)
		}
		if strings.TrimSpace(string(procs)) != "" {
			continue
		}
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("remove orphan cgroup %s: %w", path, err)
		}
	}
	return nil
}

// creatorAlive reports whether the process that prepared a group still runs.
// Its group is empty from Prepare until its command starts, and launches in
// the same parent (every harness launch under the delegated service) must
// not sweep it in that window. A reused PID only delays a sweep.
func creatorAlive(name string) bool {
	fields := strings.Split(strings.TrimPrefix(name, "agent-overflow-"), "-")
	pid, err := strconv.Atoi(fields[0])
	if err != nil || pid <= 0 {
		return false
	}
	return syscall.Kill(pid, 0) != syscall.ESRCH
}

func (g *linuxGroup) Configure(cmd *exec.Cmd) error {
	if cmd == nil {
		return errors.New("harness containment: nil command")
	}
	if g == nil || g.file == nil {
		return errors.New("harness containment: cgroup is closed")
	}
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.UseCgroupFD = true
	cmd.SysProcAttr.CgroupFD = int(g.file.Fd())
	return nil
}

// Adopt returns once the process has exec'd the command. The cgroup applies
// from the clone, but cmd.Start can return while /proc still shows the forked
// child, whose identity is the parent's.
func (g *linuxGroup) Adopt(cmd *exec.Cmd) error {
	if cmd == nil || cmd.Process == nil {
		return errors.New("harness containment: cannot adopt nil process")
	}
	return awaitExec(cmd.Process.Pid, execed)
}

// execed reports whether the process at proc has exec'd since its fork or
// exited.
func execed(proc string) (bool, error) {
	waiting, err := awaitingExec(proc)
	return err == nil && !waiting, err
}

func (g *linuxGroup) Close() error {
	if g == nil {
		return nil
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.done {
		return nil
	}
	g.done = true
	var errs []error
	if g.file != nil {
		if err := g.file.Close(); err != nil {
			errs = append(errs, fmt.Errorf("close cgroup: %w", err))
		}
	}
	// A leader can exit while a provider or browser descendant remains. The
	// group is private to this launch, so cgroup.kill is the only safe cleanup
	// that cannot strand a descendant outside the supervisor's ownership.
	if err := writeCgroupValue(filepath.Join(g.path, "cgroup.kill"), "1"); err != nil && !errors.Is(err, os.ErrNotExist) {
		errs = append(errs, fmt.Errorf("kill cgroup descendants: %w", err))
	}
	var removeErr error
	for attempt := 0; attempt < 20; attempt++ {
		removeErr = os.Remove(g.path)
		if removeErr == nil || errors.Is(removeErr, os.ErrNotExist) {
			removeErr = nil
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if removeErr != nil {
		errs = append(errs, fmt.Errorf("remove cgroup %s: %w", g.path, removeErr))
	}
	return errors.Join(errs...)
}

func writeCgroupValue(path, value string) error {
	if err := os.WriteFile(path, []byte(value), 0); err != nil {
		return err
	}
	return nil
}

func currentCgroupPath() (string, error) {
	data, err := os.ReadFile("/proc/self/cgroup")
	if err != nil {
		return "", fmt.Errorf("read /proc/self/cgroup: %w", err)
	}
	var rel string
	for _, line := range strings.Split(string(data), "\n") {
		parts := strings.SplitN(line, ":", 3)
		if len(parts) == 3 && parts[0] == "0" && parts[1] == "" {
			rel = parts[2]
			break
		}
	}
	if rel == "" {
		return "", errors.New("harness containment: cgroup v2 is not active")
	}
	// The unified hierarchy is mounted at /sys/fs/cgroup on supported Linux
	// systems. Resolve the mount instead of accepting a caller-selected path.
	mount, err := unifiedMountpoint()
	if err != nil {
		return "", err
	}
	return filepath.Join(mount, filepath.FromSlash(strings.TrimPrefix(rel, "/"))), nil
}

func unifiedMountpoint() (string, error) {
	data, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		return "", fmt.Errorf("read /proc/self/mountinfo: %w", err)
	}
	for _, line := range strings.Split(string(data), "\n") {
		parts := strings.SplitN(line, " - ", 2)
		if len(parts) != 2 || !strings.HasPrefix(parts[1], "cgroup2 ") {
			continue
		}
		left := strings.Fields(parts[0])
		if len(left) < 5 {
			continue
		}
		return filepath.FromSlash(unescapeMountField(left[4])), nil
	}
	return "", errors.New("harness containment: cgroup v2 mount not found")
}

func unescapeMountField(value string) string {
	return strings.NewReplacer(`\040`, " ", `\011`, "\t", `\134`, "\\").Replace(value)
}
