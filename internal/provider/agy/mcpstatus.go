package agy

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"strings"
	"time"

	"agent-overflow/internal/mcpstatus"
	"agent-overflow/internal/procutil"
	"agent-overflow/internal/provider"
)

// DefaultMCPStatusTimeout bounds one `agy mcp list` invocation.
const DefaultMCPStatusTimeout = 15 * time.Second

// mcpStatusOutputLimit caps each of stdout and stderr kept from one probe.
const mcpStatusOutputLimit = 256 << 10

// mcpStatusStopGrace is how long the probe's process group has to exit
// after the deadline's SIGTERM before it is killed.
const mcpStatusStopGrace = 2 * time.Second

// MCPStatusFetcher runs `agy mcp list` and projects the configured server
// statuses into AO's shared mcpstatus cache.
type MCPStatusFetcher struct {
	Binary string
	// Home decides the canonical home, whose MCP configuration Agent
	// Overflow writes. It runs inside the fetch's time limit.
	Home    HomeSource
	Env     provider.EnvInput
	Cwd     string
	Timeout time.Duration
}

// Fetch satisfies mcpstatus.Fetcher.
func (f *MCPStatusFetcher) Fetch(ctx context.Context, _ mcpstatus.Provider) ([]mcpstatus.ServerStatus, error) {
	bin := ResolveBinary(f.Binary)
	if strings.TrimSpace(bin) == "" {
		return nil, fmt.Errorf("agy mcp status: binary path required")
	}
	timeout := f.Timeout
	if timeout <= 0 {
		timeout = DefaultMCPStatusTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	if f.Home == nil {
		return nil, fmt.Errorf("agy mcp status: launch without a home")
	}
	home, err := f.Home(ctx)
	if err != nil {
		return nil, err
	}
	launch, err := home.Launch(f.Env)
	if err != nil {
		return nil, err
	}
	if err := launch.OnDefaultHome("mcp list"); err != nil {
		return nil, err
	}
	cmd := exec.CommandContext(ctx, bin, "mcp", "list")
	if strings.TrimSpace(f.Cwd) != "" {
		cmd.Dir = f.Cwd
	}
	cmd.Env = provider.BuildEnvironment(launch.Env)
	// Its own process group, so the deadline stops whatever the CLI started
	// along with it.
	procutil.ConfigureGroup(cmd)
	cmd.Cancel = func() error { return procutil.StopConfiguredGroup(cmd, mcpStatusStopGrace) }
	cmd.WaitDelay = mcpStatusStopGrace

	stdout := procutil.NewTailBuffer(mcpStatusOutputLimit)
	stderr := procutil.NewTailBuffer(mcpStatusOutputLimit)
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	runErr := cmd.Run()
	// A process the CLI left running when it exited is stopped the same way.
	if err := procutil.StopConfiguredGroup(cmd, mcpStatusStopGrace); err != nil && !errors.Is(err, os.ErrProcessDone) {
		log.Printf("agy mcp list: stop leftover processes: %v", err)
	}
	if err := runErr; err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = strings.TrimSpace(stdout.String())
		}
		if msg != "" {
			return nil, fmt.Errorf("agy mcp list: %s", msg)
		}
		return nil, fmt.Errorf("agy mcp list: %w", err)
	}
	return ParseMCPListOutput(stdout.String(), time.Now()), nil
}

// ParseMCPListOutput parses `agy mcp list` tabular output:
//
//	NAME  TYPE  STATUS   COMMAND/URL
//	demo  http  enabled  https://example.com/mcp
//
// or "No MCP servers configured." into normalized mcpstatus entries.
func ParseMCPListOutput(raw string, now time.Time) []mcpstatus.ServerStatus {
	var out []mcpstatus.ServerStatus
	for _, line := range strings.Split(raw, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "No MCP servers") {
			continue
		}
		fields := strings.Fields(trimmed)
		if len(fields) < 3 {
			continue
		}
		if strings.EqualFold(fields[0], "NAME") && strings.EqualFold(fields[1], "TYPE") {
			continue
		}
		name := fields[0]
		status := mcpstatus.StatusUnknown
		switch strings.ToLower(fields[2]) {
		case "enabled", "active", "ready":
			status = mcpstatus.StatusNotStarted
		case "connected":
			status = mcpstatus.StatusConnected
		case "disabled":
			status = mcpstatus.StatusDisabled
		case "failed", "error":
			status = mcpstatus.StatusFailed
		case "needs-auth", "unauthenticated":
			status = mcpstatus.StatusNeedsAuth
		}
		out = append(out, mcpstatus.ServerStatus{
			Key:       mcpstatus.Key{Provider: mcpstatus.ProviderAgy, Name: name},
			Status:    status,
			Source:    mcpstatus.SourceEphemeralFetch,
			CheckedAt: now,
		})
	}
	return out
}
