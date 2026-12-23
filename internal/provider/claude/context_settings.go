package claude

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"

	"agent-overflow/internal/provider"
	"agent-overflow/internal/provider/contextpolicy"
)

type ContextSettings struct {
	defaults contextpolicy.Native
	models   map[string]contextpolicy.Native
}

func (s ContextSettings) ForModel(model string) contextpolicy.Native {
	n := s.defaults
	if m, ok := s.models[model]; ok {
		n.Window, n.WindowSource = m.Window, m.WindowSource
	}
	return n
}

func ReadContextSettings(home provider.Home, cwd string) (ContextSettings, error) {
	dir, err := home.ClaudeConfigDir()
	if err != nil {
		return ContextSettings{}, err
	}
	result := ContextSettings{models: make(map[string]contextpolicy.Native)}
	var env contextpolicy.Native
	for i, path := range settingsPaths(dir, cwd) {
		data, err := os.ReadFile(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return ContextSettings{}, err
		}
		type window struct{ AutoCompactWindow int }
		var layer struct {
			AutoCompactWindow int
			ModelSettings     map[string]window
			Env               map[string]json.RawMessage
		}
		if err := json.Unmarshal(data, &layer); err != nil {
			return ContextSettings{}, fmt.Errorf("decode %s: %w", filepath.Base(path), err)
		}
		source := filepath.Base(path)
		if i > 0 {
			source = "Project " + source
		}
		if layer.AutoCompactWindow > 0 {
			result.defaults.Window, result.defaults.WindowSource = layer.AutoCompactWindow, source
		}
		for model, v := range layer.ModelSettings {
			if v.AutoCompactWindow > 0 {
				result.models[model] = contextpolicy.Native{Window: v.AutoCompactWindow, WindowSource: source}
			}
		}
		for _, key := range []string{claudeAutoCompactWindowEnv, claudeAutoCompactPctEnv} {
			raw, ok := layer.Env[key]
			if !ok {
				continue
			}
			var value string
			if err := json.Unmarshal(raw, &value); err != nil {
				return ContextSettings{}, fmt.Errorf("invalid %s in %s", key, source)
			}
			n, err := strconv.Atoi(value)
			if err != nil || n < 1 {
				return ContextSettings{}, fmt.Errorf("invalid %s in %s", key, source)
			}
			if key == claudeAutoCompactWindowEnv {
				env.Window, env.WindowSource = n, source
			} else {
				env.Percent, env.CompactSource = min(n, 100), source
			}
		}
	}
	if env.Window != 0 {
		result.defaults.Window, result.defaults.WindowSource = env.Window, env.WindowSource
		result.models = nil
	}
	result.defaults.Percent, result.defaults.CompactSource = env.Percent, env.CompactSource
	return result, nil
}
