//go:build darwin

package devscan

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/netip"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

// The macOS enumerator. There is no /proc, and the supported way to ask
// which process holds which socket is `lsof`, which ships with the OS.
//
// Two read-only commands, both bounded:
//
//	lsof -iTCP -sTCP:LISTEN -P -n -F pctn
//	ps -eo pid=,ppid=,pgid=,comm=
//
// `-F pctn` is lsof's machine-readable form: one field per line, tagged by
// its first byte, `p` opening a process record, `f` opening each file in
// it, `t` giving that file's type (IPv4 or IPv6) and `n` naming the
// socket. `-P` and `-n` turn off port-name and host
// lookups, which is both faster and the difference between a bounded
// command and one that waits on DNS.
//
// The PARSERS are pure functions over that text, so the tests never
// execute either command — the repo's rule about never spawning anything
// in tests applies to the platform's tools as much as to a provider CLI.

// enumerateCommandTimeout bounds each read. Both commands answer in
// milliseconds on an idle machine; the ceiling is what keeps a wedged
// one from holding the scan loop.
const enumerateCommandTimeout = 3 * time.Second

// listener is one LISTEN socket, with what is known about the process
// holding it. Same shape as the Linux half.
type listener struct {
	Port int
	// Addr is the loopback address that reaches this socket: the bound
	// address, or the family's loopback for a wildcard bind.
	Addr netip.Addr
	PID  int
	PPID int
	PGID int
	Comm string
	CWD  string
}

// enumerateListeners returns this machine's loopback/wildcard LISTEN
// sockets and the pid → ppid map attribution walks.
//
// procRoot is unused here and named for the interface the Linux half
// defines: nothing on macOS reads a proc tree.
func enumerateListeners(ctx context.Context, _ string) ([]listener, map[int]int, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	sockets, err := runEnumerator(ctx, true, "lsof", "-iTCP", "-sTCP:LISTEN", "-P", "-n", "-F", "pctn")
	if err != nil {
		return nil, nil, fmt.Errorf("devscan: list listening sockets: %w", err)
	}
	table, err := runEnumerator(ctx, false, "ps", "-eo", "pid=,ppid=,pgid=,comm=")
	if err != nil {
		return nil, nil, fmt.Errorf("devscan: read the process table: %w", err)
	}

	stats, parents := parsePSTable(table)
	listeners := parseLSOF(sockets)
	cwds, err := readListenerCWDs(ctx, listeners)
	if err != nil {
		return nil, nil, fmt.Errorf("devscan: read listener working directories: %w", err)
	}
	for i := range listeners {
		if stat, ok := stats[listeners[i].PID]; ok {
			listeners[i].PPID = stat.ppid
			listeners[i].PGID = stat.pgid
			if listeners[i].Comm == "" {
				listeners[i].Comm = stat.comm
			}
		}
		if cwd, ok := cwds[listeners[i].PID]; ok {
			listeners[i].CWD = cwd
		}
	}
	return listeners, parents, nil
}

// readListenerCWDs reads the current working directory of each distinct
// listening PID in one bounded lsof call. Non-cancellation failures are
// non-fatal (single-owner attribution does not need CWD, and multi-owner
// attribution declines cleanly when CWD is absent), while context cancellation
// or deadline expiration is returned so a timed-out scan never publishes
// partial results.
func readListenerCWDs(ctx context.Context, listeners []listener) (map[int]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(listeners) == 0 {
		return nil, nil
	}
	seen := make(map[int]struct{}, len(listeners))
	pids := make([]string, 0, len(listeners))
	for _, l := range listeners {
		if l.PID <= 0 {
			continue
		}
		if _, ok := seen[l.PID]; ok {
			continue
		}
		seen[l.PID] = struct{}{}
		pids = append(pids, strconv.Itoa(l.PID))
	}
	if len(pids) == 0 {
		return nil, nil
	}
	out, err := runEnumerator(ctx, true, "lsof", "-a", "-p", strings.Join(pids, ","), "-d", "cwd", "-Fn")
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, nil
	}
	return parseLSOFCWDs(out), nil
}

// parseLSOFCWDs parses `lsof -d cwd -Fn` output into a pid -> cwd map.
func parseLSOFCWDs(output string) map[int]string {
	cwds := make(map[int]string)
	pid := 0
	for _, line := range strings.Split(output, "\n") {
		if len(line) < 2 {
			continue
		}
		switch line[0] {
		case 'p':
			parsed, err := strconv.Atoi(line[1:])
			if err != nil || parsed <= 0 {
				pid = 0
				continue
			}
			pid = parsed
		case 'n':
			if pid > 0 && line[1:] != "" {
				cwds[pid] = line[1:]
			}
		}
	}
	return cwds
}

// runEnumerator executes one read-only platform tool under ctx and a per-call
// deadline. When allowEmptyExitOne is set (lsof), exit status 1 with empty
// stdout and empty stderr means "no matching records" rather than a failure,
// and partial stdout from a non-timed-out lsof is retained.
func runEnumerator(ctx context.Context, allowEmptyExitOne bool, name string, args ...string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	cmdCtx, cancel := context.WithTimeout(ctx, enumerateCommandTimeout)
	defer cancel()
	out, err := exec.CommandContext(cmdCtx, name, args...).Output()
	return interpretEnumeratorResult(cmdCtx.Err(), out, err, allowEmptyExitOne)
}

func interpretEnumeratorResult(ctxErr error, out []byte, err error, allowEmptyExitOne bool) (string, error) {
	return interpretEnumeratorResultWith(ctxErr, out, err, allowEmptyExitOne, isEmptyLSOFExit)
}

func interpretEnumeratorResultWith(
	ctxErr error,
	out []byte,
	err error,
	allowEmptyExitOne bool,
	isEmptyExit func(error) bool,
) (string, error) {
	if ctxErr != nil {
		return "", ctxErr
	}
	if err == nil {
		return string(out), nil
	}
	if allowEmptyExitOne {
		if len(out) > 0 {
			return string(out), nil
		}
		if isEmptyExit(err) {
			return "", nil
		}
	}
	return "", err
}

// isEmptyLSOFExit reports whether err is lsof's exit status 1 with empty
// stderr, which lsof uses to report "no matching files or sockets".
func isEmptyLSOFExit(err error) bool {
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		return false
	}
	return exitErr.ExitCode() == 1 && len(bytes.TrimSpace(exitErr.Stderr)) == 0
}

type procStat struct {
	comm string
	ppid int
	pgid int
}

// parseLSOF reads `-F pctn` output. A `p` line opens a process record and
// resets the command; every `n` line inside it is one socket, of the
// family the preceding `t` line of the same `f` record named.
func parseLSOF(output string) []listener {
	var listeners []listener
	pid, comm := 0, ""
	ipv6 := false
	for _, line := range strings.Split(output, "\n") {
		if len(line) < 2 {
			continue
		}
		value := line[1:]
		switch line[0] {
		case 'p':
			parsed, err := strconv.Atoi(value)
			if err != nil {
				pid, comm = 0, ""
				continue
			}
			pid, comm = parsed, ""
		case 'c':
			comm = value
		case 'f':
			ipv6 = false
		case 't':
			ipv6 = value == "IPv6"
		case 'n':
			addr, port, ok := parseLSOFAddress(value, ipv6)
			if !ok || pid == 0 {
				continue
			}
			listeners = append(listeners, listener{Port: port, Addr: addr, PID: pid, Comm: comm})
		}
	}
	return listeners
}

// parseLSOFAddress accepts the loopback and wildcard spellings lsof
// prints for a listening socket and refuses everything else, which is the
// same filter the Linux half applies to the socket table: a listener
// already bound to a routable address is somebody else's service. The
// address returned is the one that reaches the socket (see dialAddr).
func parseLSOFAddress(name string, ipv6 bool) (netip.Addr, int, bool) {
	// `->` marks a connected socket. LISTEN rows never carry one, but the
	// check costs nothing and a stray row must not parse as a port.
	if strings.Contains(name, "->") {
		return netip.Addr{}, 0, false
	}
	colon := strings.LastIndexByte(name, ':')
	if colon < 0 {
		return netip.Addr{}, 0, false
	}
	port, err := strconv.Atoi(name[colon+1:])
	if err != nil || port <= 0 || port > 65535 {
		return netip.Addr{}, 0, false
	}
	host := strings.TrimSuffix(strings.TrimPrefix(name[:colon], "["), "]")
	if host == "*" {
		// lsof prints both wildcards as `*:port`; only the file's type
		// says which family it is.
		if ipv6 {
			return dialAddr(netip.IPv6Unspecified()), port, true
		}
		return dialAddr(netip.IPv4Unspecified()), port, true
	}
	addr, err := netip.ParseAddr(host)
	if err != nil || (!addr.IsLoopback() && !addr.IsUnspecified()) {
		return netip.Addr{}, 0, false
	}
	return dialAddr(addr), port, true
}

// parsePSTable reads `pid ppid pgid comm` rows. The command is last so it
// may contain spaces, which is why the split is bounded to four fields.
func parsePSTable(output string) (map[int]procStat, map[int]int) {
	stats := map[int]procStat{}
	parents := map[int]int{}
	for _, line := range strings.Split(output, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 4 {
			continue
		}
		pid, err := strconv.Atoi(fields[0])
		if err != nil {
			continue
		}
		ppid, err := strconv.Atoi(fields[1])
		if err != nil {
			continue
		}
		pgid, err := strconv.Atoi(fields[2])
		if err != nil {
			continue
		}
		stats[pid] = procStat{comm: strings.Join(fields[3:], " "), ppid: ppid, pgid: pgid}
		parents[pid] = ppid
	}
	return stats, parents
}
