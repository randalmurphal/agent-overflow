package codex

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"

	"agent-overflow/internal/provider"
	"agent-overflow/internal/provider/contextpolicy"
)

// model/list supplies the available slugs. Only use the same home's model
// metadata to fill in missing limits, never to add an unavailable model.
type WindowCatalog struct {
	mu      sync.Mutex
	path    string
	info    os.FileInfo
	entries map[string][]provider.ContextWindowOption
}

func (c *WindowCatalog) Load(home provider.Home) (map[string][]provider.ContextWindowOption, error) {
	dir, err := home.CodexDir()
	if err != nil {
		return nil, err
	}
	path := filepath.Join(dir, "models_cache.json")
	c.mu.Lock()
	defer c.mu.Unlock()
	info, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if path == c.path && os.SameFile(info, c.info) && info.ModTime().Equal(c.info.ModTime()) && info.Size() == c.info.Size() {
		return c.entries, nil
	}
	if !info.Mode().IsRegular() || info.Size() > 16<<20 {
		return nil, errors.New("invalid Codex model cache")
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	var data struct {
		Models []struct {
			Slug   string `json:"slug"`
			Base   int    `json:"context_window"`
			Max    int    `json:"max_context_window"`
			Usable int    `json:"effective_context_window_percent"`
		}
	}
	err = json.NewDecoder(io.LimitReader(f, 16<<20)).Decode(&data)
	if err = errors.Join(err, f.Close()); err != nil {
		return nil, fmt.Errorf("read Codex model cache: %w", err)
	}
	entries := make(map[string][]provider.ContextWindowOption)
	for _, m := range data.Models {
		if m.Slug != "" && m.Base > 0 && m.Base <= 2147483647 && m.Max <= 2147483647 && m.Usable >= 0 && m.Usable <= 100 {
			entries[m.Slug] = provider.CodexWindowOptions(m.Base, m.Max, m.Usable)
		}
	}
	c.path, c.info, c.entries = path, info, entries
	return entries, nil
}

func readContext(ctx context.Context, call rpcCaller, cwd string) (contextpolicy.Native, error) {
	params := map[string]any{"includeLayers": true}
	if cwd != "" {
		params["cwd"] = cwd
	}
	raw, err := call(ctx, "config/read", params)
	if err != nil {
		return contextpolicy.Native{}, fmt.Errorf("read Codex context settings: %w", err)
	}
	var data struct {
		Config *struct {
			Window int `json:"model_context_window"`
			Tokens int `json:"model_auto_compact_token_limit"`
		}
		Origins map[string]struct{ Name struct{ Type, File string } }
	}
	if err := json.Unmarshal(raw, &data); err != nil {
		return contextpolicy.Native{}, err
	}
	if data.Config == nil {
		return contextpolicy.Native{}, errors.New("missing configuration in Codex response")
	}
	source := func(key string) string {
		n := data.Origins[key].Name
		if n.File != "" {
			return filepath.Base(n.File)
		}
		if n.Type != "" {
			return n.Type
		}
		return "Codex config"
	}
	n := contextpolicy.Native{Window: data.Config.Window, Tokens: data.Config.Tokens}
	if n.Window > 0 {
		n.WindowSource = source("model_context_window")
	}
	if n.Tokens > 0 {
		n.CompactSource = source("model_auto_compact_token_limit")
	}
	return n, nil
}

func (s *Session) ContextSettings(ctx context.Context) (contextpolicy.Native, error) {
	return readContext(ctx, s.sendRequest, s.workDir)
}

func ProbeContext(ctx context.Context, cfg ModelListConfig, home provider.Home) (contextpolicy.Native, error) {
	env, err := sessionEnvironment(home, cfg.Env)
	if err != nil {
		return contextpolicy.Native{}, err
	}
	c, err := startOneshotClient(ctx, provider.Bounded(cfg.Reaper), oneshotSpec{
		Binary: cfg.Binary, WorkDir: cfg.WorkDir, Env: env, ClientName: provider.CodexClientOrigin, Label: "config/read"})
	if err != nil {
		return contextpolicy.Native{}, err
	}
	defer c.close()
	return readContext(ctx, c.request, cfg.WorkDir)
}

func (s *Session) LaunchContext() (contextpolicy.Native, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.nativeContext, s.contextRead
}
