package agy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"agent-overflow/internal/procutil"
	"agent-overflow/internal/provider"
)

const (
	maxUsageOutputBytes  = 512 * 1024
	usageProbeTimeout    = 25 * time.Second
	stderrAuthPollPeriod = 50 * time.Millisecond
)

// ErrAuthRequired reports that `agy -p /usage` asked to sign in instead of
// returning quota data.
var ErrAuthRequired = errors.New("agy: authentication required")

// UsageProbeConfig configures one `agy -p /usage --output-format json` probe.
type UsageProbeConfig struct {
	Binary  string
	WorkDir string
	// Home selects the canonical home or an isolated temporary home holding
	// an inactive account's saved login.
	Home   HomeSource
	Env    provider.EnvInput
	Reaper procutil.Reaper
}

// ProbeUsage runs the official `agy -p /usage --output-format json` command
// and converts its structured `command.data` quota payload into a
// provider.RateLimitsSnapshot. Zero LLM tokens are consumed and AO never reads
// or sends Antigravity's OAuth token over HTTP.
func ProbeUsage(ctx context.Context, cfg UsageProbeConfig) (snap provider.RateLimitsSnapshot, retErr error) {
	probeCtx, cancel := context.WithTimeout(ctx, usageProbeTimeout)
	defer cancel()

	binary := ResolveBinary(cfg.Binary)
	if strings.TrimSpace(binary) == "" {
		return provider.RateLimitsSnapshot{}, errors.New("agy usage probe: binary path is empty")
	}
	workDir := cfg.WorkDir
	if strings.TrimSpace(workDir) == "" {
		workDir = "."
	}
	if cfg.Home == nil {
		return provider.RateLimitsSnapshot{}, errors.New("agy usage probe: launch without a home")
	}
	home, err := cfg.Home(probeCtx)
	if err != nil {
		return provider.RateLimitsSnapshot{}, fmt.Errorf("agy usage probe: %w", err)
	}
	launch, err := home.Launch(cfg.Env)
	if err != nil {
		return provider.RateLimitsSnapshot{}, fmt.Errorf("agy usage probe: %w", err)
	}

	// `agy -p` reads credentials under `$HOME/.gemini/antigravity-cli` and does
	// not accept `--gemini-dir`/`--app-data-dir`. When the launch targets a
	// specific app-data directory (an inactive account's ephemeral home or an
	// isolated boot), stage a minimal temporary HOME whose `.gemini/antigravity-cli`
	// points at that directory and keep file-store isolation enabled.
	env := launch.Env
	if home.appDataDir != "" {
		fakeHome, cleanup, stageErr := stagePrintHome(home.appDataDir)
		if stageErr != nil {
			return provider.RateLimitsSnapshot{}, fmt.Errorf("agy usage probe: %w", stageErr)
		}
		defer func() {
			if cleanupErr := cleanup(); cleanupErr != nil {
				retErr = errors.Join(retErr, fmt.Errorf("agy usage probe: remove temporary HOME: %w", cleanupErr))
			}
		}()
		env = env.Pin(provider.HomeEnv, fakeHome)
	}

	proc, err := provider.Spawn(probeCtx, provider.Watched(cfg.Reaper), provider.SpawnConfig{
		Binary:         binary,
		Args:           []string{"-p", "/usage", "--output-format", "json"},
		Dir:            workDir,
		Env:            env,
		Provider:       string(provider.Agy),
		ThreadID:       "agy-usage-probe",
		GracefulCancel: true,
	})
	if err != nil {
		return provider.RateLimitsSnapshot{}, fmt.Errorf("agy usage probe: start agy: %w", err)
	}
	defer func() {
		if closeErr := proc.Close(); closeErr != nil {
			retErr = errors.Join(retErr, fmt.Errorf("agy usage probe: close agy: %w", closeErr))
		}
	}()

	// Unauthenticated `agy -p /usage` prints an interactive sign-in prompt and
	// waits 60s even with closed stdin. Watch both stdout and stderr so we
	// abort immediately if it asks for authentication.
	var (
		authMu       sync.Mutex
		authRequired bool
		stdoutBuf    bytes.Buffer
		killWG       sync.WaitGroup
	)
	markAuth := func() {
		authMu.Lock()
		already := authRequired
		authRequired = true
		authMu.Unlock()
		if !already {
			killWG.Add(1)
			go func() {
				defer killWG.Done()
				_ = proc.Kill()
			}()
		}
	}

	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		for {
			lineBytes, readErr := proc.ReadLine()
			if len(lineBytes) > 0 {
				if stdoutBuf.Len() < maxUsageOutputBytes {
					if stdoutBuf.Len() > 0 {
						_ = stdoutBuf.WriteByte('\n')
					}
					remaining := maxUsageOutputBytes - stdoutBuf.Len()
					if len(lineBytes) > remaining {
						lineBytes = lineBytes[:remaining]
					}
					_, _ = stdoutBuf.Write(lineBytes)
				}
				if isAuthRequiredLine(string(lineBytes)) {
					markAuth()
				}
			}
			if readErr != nil {
				return
			}
		}
	}()

	// Poll stderr tail while the process runs so an auth prompt written solely
	// to stderr aborts within ~50ms instead of hanging until timeout.
	stderrStop := make(chan struct{})
	stderrDone := make(chan struct{})
	go func() {
		defer close(stderrDone)
		ticker := time.NewTicker(stderrAuthPollPeriod)
		defer ticker.Stop()
		for {
			select {
			case <-stderrStop:
				return
			case <-ticker.C:
				if isAuthRequiredLine(proc.StderrTailSnapshot()) {
					markAuth()
					return
				}
			}
		}
	}()

	<-proc.Done()
	close(stderrStop)
	<-stderrDone
	<-readDone
	killWG.Wait()

	stderrText := proc.StderrTail()

	authMu.Lock()
	sawAuth := authRequired
	authMu.Unlock()
	if sawAuth || isAuthRequiredLine(stderrText) {
		return provider.RateLimitsSnapshot{}, ErrAuthRequired
	}
	if probeCtx.Err() != nil {
		return provider.RateLimitsSnapshot{}, fmt.Errorf("agy usage probe: %w", probeCtx.Err())
	}

	parsed, parseErr := parseCLIUsageJSON(stdoutBuf.Bytes(), time.Now())
	if parseErr != nil {
		if waitErr := proc.Err(); waitErr != nil {
			detail := strings.TrimSpace(provider.SanitizeChildStderr(stderrText))
			if detail == "" {
				detail = strings.TrimSpace(stdoutBuf.String())
			}
			if detail != "" {
				return provider.RateLimitsSnapshot{}, fmt.Errorf("agy usage probe: %w (%s)", waitErr, detail)
			}
			return provider.RateLimitsSnapshot{}, fmt.Errorf("agy usage probe: %w", waitErr)
		}
		return provider.RateLimitsSnapshot{}, parseErr
	}
	return parsed, nil
}

func stagePrintHome(appDataDir string) (string, func() error, error) {
	fakeHome, err := os.MkdirTemp("", "ao-agy-usage-home-")
	if err != nil {
		return "", nil, fmt.Errorf("create temporary HOME: %w", err)
	}
	cleanup := func() error { return os.RemoveAll(fakeHome) }
	geminiDir := filepath.Join(fakeHome, ".gemini")
	if err := os.MkdirAll(geminiDir, 0o700); err != nil {
		return "", nil, errors.Join(fmt.Errorf("prepare temporary .gemini directory: %w", err), cleanup())
	}
	linkPath := filepath.Join(geminiDir, "antigravity-cli")
	if err := os.Symlink(appDataDir, linkPath); err != nil {
		return "", nil, errors.Join(fmt.Errorf("link temporary app-data directory: %w", err), cleanup())
	}
	return fakeHome, cleanup, nil
}

func isAuthRequiredLine(text string) bool {
	lower := strings.ToLower(strings.TrimSpace(text))
	return strings.Contains(lower, "authentication required") ||
		strings.Contains(lower, "please visit the url to log in")
}

type cliUsageBucket struct {
	ID                string   `json:"id"`
	BucketID          string   `json:"bucketId"`
	Name              string   `json:"name"`
	DisplayName       string   `json:"displayName"`
	Description       string   `json:"description"`
	Window            string   `json:"window"`
	Disabled          bool     `json:"disabled"`
	RemainingFraction *float64 `json:"remaining_fraction"`
	RemainingCamel    *float64 `json:"remainingFraction"`
	ResetTime         string   `json:"reset_time"`
	ResetTimeCamel    string   `json:"resetTime"`
}

func (b cliUsageBucket) id() string {
	if s := strings.TrimSpace(b.ID); s != "" {
		return s
	}
	return strings.TrimSpace(b.BucketID)
}

func (b cliUsageBucket) label() string {
	if s := strings.TrimSpace(b.Name); s != "" {
		return s
	}
	return strings.TrimSpace(b.DisplayName)
}

func (b cliUsageBucket) remaining() *float64 {
	if b.RemainingFraction != nil {
		return b.RemainingFraction
	}
	return b.RemainingCamel
}

func (b cliUsageBucket) resetTime() string {
	if s := strings.TrimSpace(b.ResetTime); s != "" {
		return s
	}
	return strings.TrimSpace(b.ResetTimeCamel)
}

type cliUsageGroup struct {
	Name        string           `json:"name"`
	DisplayName string           `json:"displayName"`
	Buckets     []cliUsageBucket `json:"buckets"`
}

func (g cliUsageGroup) label() string {
	if s := strings.TrimSpace(g.Name); s != "" {
		return s
	}
	return strings.TrimSpace(g.DisplayName)
}

// parseCLIUsageJSON decodes the JSON envelope emitted by
// `agy -p /usage --output-format json` into an account-scoped rate-limit snapshot.
func parseCLIUsageJSON(raw []byte, now time.Time) (provider.RateLimitsSnapshot, error) {
	payload := extractJSONObject(raw)
	if len(payload) == 0 {
		return provider.RateLimitsSnapshot{}, errors.New("agy usage probe: empty JSON output")
	}

	var envelope struct {
		Status  string `json:"status"`
		Error   string `json:"error"`
		Command *struct {
			Name string `json:"name"`
			Data struct {
				Groups  []cliUsageGroup  `json:"groups"`
				Buckets []cliUsageBucket `json:"buckets"`
			} `json:"data"`
		} `json:"command"`
	}
	if err := json.Unmarshal(payload, &envelope); err != nil {
		return provider.RateLimitsSnapshot{}, fmt.Errorf("agy usage probe: decode JSON: %w", err)
	}

	if status := strings.TrimSpace(envelope.Status); status != "" && !strings.EqualFold(status, "SUCCESS") {
		msg := strings.TrimSpace(envelope.Error)
		if isAuthRequiredLine(msg) {
			return provider.RateLimitsSnapshot{}, ErrAuthRequired
		}
		if msg == "" {
			msg = "status " + status
		}
		return provider.RateLimitsSnapshot{}, fmt.Errorf("agy usage probe: %s", msg)
	}
	if envelope.Command == nil {
		return provider.RateLimitsSnapshot{}, errors.New("agy usage probe: response missing command.data")
	}

	groups := envelope.Command.Data.Groups
	if len(groups) == 0 && len(envelope.Command.Data.Buckets) > 0 {
		groups = []cliUsageGroup{{Buckets: envelope.Command.Data.Buckets}}
	}

	byID := make(map[string]provider.RateLimitEntry)
	var order []string
	for _, g := range groups {
		groupName := g.label()
		for _, b := range g.Buckets {
			id := b.id()
			remPtr := b.remaining()
			if b.Disabled || id == "" || remPtr == nil || math.IsNaN(*remPtr) || math.IsInf(*remPtr, 0) {
				continue
			}
			family := bucketFamilyName(id, groupName)
			windowMins := 0
			windowLabel := b.label()
			switch strings.ToLower(strings.TrimSpace(b.Window)) {
			case "5h":
				windowMins = 5 * 60
				windowLabel = "5-hour"
			case "weekly":
				windowMins = 7 * 24 * 60
				windowLabel = "Weekly"
			default:
				if windowLabel == "" {
					windowLabel = "Quota"
				}
			}

			rem := math.Max(0, math.Min(1, *remPtr))
			usedPct := math.Round((1-rem)*1000) / 10

			var resetsAt int64
			if ts, ok := parseResetTimestamp(b.resetTime()); ok {
				// Untouched windows report either epoch 0 (`1970-01-01T00:00:00Z`)
				// or a rolling `now + windowMins` placeholder with no description.
				untouched := rem == 1 && strings.TrimSpace(b.Description) == "" && windowMins > 0 &&
					math.Abs(ts.Sub(now).Seconds()-float64(windowMins*60)) <= 60
				if !untouched {
					resetsAt = ts.Unix()
				}
			}

			entry := provider.RateLimitEntry{
				LimitID:     id,
				LimitName:   family + " · " + windowLabel,
				UsedPercent: usedPct,
				WindowMins:  windowMins,
				ResetsAt:    resetsAt,
			}
			if _, exists := byID[entry.LimitID]; !exists {
				order = append(order, entry.LimitID)
			}
			byID[entry.LimitID] = entry
		}
	}

	if len(order) == 0 {
		return provider.RateLimitsSnapshot{}, errors.New("agy usage probe: command returned no usage buckets")
	}

	limits := make([]provider.RateLimitEntry, 0, len(order))
	for _, id := range order {
		limits = append(limits, byID[id])
	}
	// Keep shorter windows first within the same family for consistent display.
	sort.SliceStable(limits, func(i, j int) bool {
		if limits[i].WindowMins != limits[j].WindowMins {
			if limits[i].WindowMins == 0 {
				return false
			}
			if limits[j].WindowMins == 0 {
				return true
			}
			return limits[i].WindowMins < limits[j].WindowMins
		}
		return false
	})

	return provider.RateLimitsSnapshot{
		Provider:  string(provider.Agy),
		Limits:    limits,
		UpdatedAt: now.UnixMilli(),
		Complete:  true,
	}, nil
}

// extractJSONObject locates the trailing JSON object line emitted by `agy -p`,
// ignoring any diagnostic text printed before it.
func extractJSONObject(raw []byte) []byte {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil
	}
	if trimmed[0] == '{' {
		return trimmed
	}
	lines := bytes.Split(trimmed, []byte("\n"))
	for i := len(lines) - 1; i >= 0; i-- {
		line := bytes.TrimSpace(lines[i])
		if len(line) > 0 && line[0] == '{' {
			return line
		}
	}
	return nil
}

func bucketFamilyName(bucketID, groupDisplayName string) string {
	switch {
	case strings.HasPrefix(bucketID, "gemini-argon-"):
		if groupDisplayName != "" {
			return groupDisplayName
		}
		return "Gemini Argon"
	case strings.HasPrefix(bucketID, "gemini-carbon-"):
		if groupDisplayName != "" {
			return groupDisplayName
		}
		return "Gemini Carbon"
	case strings.HasPrefix(bucketID, "gemini-"):
		return "Gemini"
	case strings.HasPrefix(bucketID, "3p-"):
		return "Claude & GPT (shared)"
	default:
		if groupDisplayName != "" {
			return groupDisplayName
		}
		return bucketID
	}
}

func parseResetTimestamp(raw string) (time.Time, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}, false
	}
	var ts time.Time
	var err error
	if ts, err = time.Parse(time.RFC3339Nano, raw); err != nil {
		if ts, err = time.Parse(time.RFC3339, raw); err != nil {
			return time.Time{}, false
		}
	}
	// Epoch zero (`1970-01-01T00:00:00Z`) means the window has not started yet.
	if ts.Unix() <= 0 {
		return time.Time{}, false
	}
	return ts, true
}
