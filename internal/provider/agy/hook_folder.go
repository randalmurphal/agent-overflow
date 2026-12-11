package agy

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"unicode/utf8"

	"agent-overflow/internal/atomicfile"
	"agent-overflow/internal/stringsx"
)

// An agy process that runs Agent Overflow hooks gets a hook folder of its
// own, made when it is dialed and gone once it exits: the process's working
// directory, holding .agents/hooks.json built from the process's handlers
// (HooksFile). agy registers the hooks of every folder that becomes a
// session root, so the folder registers the handlers when the process opens
// its first session, which AO opens for that alone before it hands the
// process to a thread.

// hookFoldersFolder holds the hook folders under the app's config directory.
const hookFoldersFolder = "agy-hooks"

// HookFoldersRoot is the folder under configDir that holds the hook folders.
func HookFoldersRoot(configDir string) string {
	return filepath.Join(configDir, hookFoldersFolder)
}

// HookHandler is one command hook in a process's hooks.json: registered
// under Name for Event, it runs Command and agy gives up on it after
// Timeout seconds. Matcher selects the tools of a tool event
// (toolHookEvents); every other event takes none.
type HookHandler struct {
	Name    string
	Event   string
	Matcher string
	Command string
	Timeout int
}

// toolHookEvents are the events whose handlers agy 1.5.28 reads in groups
// under a matcher; it reads every other event's handlers as a flat list,
// and refuses the whole file when one is written the other way.
var toolHookEvents = map[string]bool{"PreToolUse": true, "PostToolUse": true}

// HookCommand is the command line that runs exe with subcommand, as agy
// runs a command hook through a shell from the hooks.json folder. exe must
// be absolute and valid UTF-8, since agy reads it from JSON.
func HookCommand(exe, subcommand string) (string, error) {
	if !filepath.IsAbs(exe) {
		return "", fmt.Errorf("the agy hook executable %q is not an absolute path", exe)
	}
	if !utf8.ValidString(exe) {
		return "", fmt.Errorf("the agy hook executable %q is not valid UTF-8", exe)
	}
	return stringsx.ShellQuote(exe) + " " + subcommand, nil
}

// HooksFile is the hooks.json that registers handlers. It refuses an empty
// list, two handlers with one name, since hooks.json keys handlers by name
// and a second would replace the first, and a matcher on a handler that
// cannot take one or none on one that must.
func HooksFile(handlers []HookHandler) ([]byte, error) {
	if len(handlers) == 0 {
		return nil, errors.New("an agy hooks file needs at least one handler")
	}
	hooks := make(map[string]any, len(handlers))
	for _, h := range handlers {
		if _, dup := hooks[h.Name]; dup {
			return nil, fmt.Errorf("two agy hook handlers are named %q", h.Name)
		}
		var handler any = map[string]any{
			"type":    "command",
			"command": h.Command,
			"timeout": h.Timeout,
		}
		switch {
		case toolHookEvents[h.Event] && h.Matcher != "":
			handler = map[string]any{"matcher": h.Matcher, "hooks": []any{handler}}
		case toolHookEvents[h.Event] || h.Matcher != "":
			return nil, fmt.Errorf("the agy hook handler %q for %s needs a matcher only for a tool event", h.Name, h.Event)
		}
		hooks[h.Name] = map[string]any{h.Event: []any{handler}}
	}
	return json.MarshalIndent(hooks, "", "  ")
}

// CreateHookFolder makes a new hook folder under root whose hooks.json
// registers handlers, and returns it. The hooks file is read-only on disk.
// A failure leaves no folder behind.
func CreateHookFolder(root string, handlers []HookHandler) (string, error) {
	return createHookFolder(root, handlers, atomicfile.Write)
}

// createHookFolder is CreateHookFolder writing hooks.json with write.
func createHookFolder(root string, handlers []HookHandler, write func(path string, data []byte) error) (string, error) {
	hooks, err := HooksFile(handlers)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(root, 0o700); err != nil {
		return "", fmt.Errorf("create the agy hook folder: %w", err)
	}
	dir, err := os.MkdirTemp(root, "process-")
	if err != nil {
		return "", fmt.Errorf("create the agy hook folder: %w", err)
	}
	if err := fillHookFolder(dir, hooks, write); err != nil {
		return "", errors.Join(err, RemoveHookFolder(dir))
	}
	return dir, nil
}

// fillHookFolder writes hooks into the new folder dir.
func fillHookFolder(dir string, hooks []byte, write func(path string, data []byte) error) error {
	agents := filepath.Join(dir, ".agents")
	if err := os.Mkdir(agents, 0o700); err != nil {
		return fmt.Errorf("create the agy hook folder: %w", err)
	}
	file := filepath.Join(agents, "hooks.json")
	if err := write(file, hooks); err != nil {
		return fmt.Errorf("write the agy hooks: %w", err)
	}
	if err := os.Chmod(file, 0o444); err != nil {
		return fmt.Errorf("protect the agy hooks: %w", err)
	}
	return nil
}

// RemoveHookFolder deletes a hook folder; one that is not there is gone.
func RemoveHookFolder(dir string) error {
	if err := os.RemoveAll(dir); err != nil {
		return fmt.Errorf("delete the agy hook folder %s: %w", dir, err)
	}
	return nil
}

// SweepHookFolders deletes every hook folder under root. It runs at boot,
// before this run dials any agy process, so each one belongs to a process
// of an earlier run, which the orphan reaper has ended.
func SweepHookFolders(root string) error {
	entries, err := os.ReadDir(root)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("list the agy hook folders: %w", err)
	}
	var errs []error
	for _, entry := range entries {
		errs = append(errs, RemoveHookFolder(filepath.Join(root, entry.Name())))
	}
	return errors.Join(errs...)
}
