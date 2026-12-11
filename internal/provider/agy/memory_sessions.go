package agy

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"

	"agent-overflow/internal/atomicfile"
)

// The memory sessions index routes agy's PreInvocation hook to a thread's
// memory. The hook input names only agy's conversation id, which is the ACP
// session id, so the hook finds the thread, and through it the thread's
// memory plan, from the index. Each agy process has an index folder of its
// own, made before the process starts and named on its memory hook's
// command line, under the app's config directory and outside every folder
// agy is given as a root. A session's entry lives in the folder of the
// process it runs on, named from a hash of its session id and holding the
// routing ids and nothing else, and the folder goes when the process
// exits: a new process starts with an empty index, so no session of an
// earlier process can be routed.

// memorySessionsFolder holds the index folders under the app's config
// directory.
const memorySessionsFolder = "agy-memory-sessions"

// maxMemorySessionBytes bounds an index file the hook reads.
const maxMemorySessionBytes = 64 << 10

// MemorySessionsRoot is the folder under configDir that holds the index
// folders.
func MemorySessionsRoot(configDir string) string {
	return filepath.Join(configDir, memorySessionsFolder)
}

// CreateMemorySessions makes a new process's empty index folder under
// root.
func CreateMemorySessions(root string) (string, error) {
	if err := os.MkdirAll(root, 0o700); err != nil {
		return "", fmt.Errorf("create the agy memory sessions index: %w", err)
	}
	dir, err := os.MkdirTemp(root, "process-")
	if err != nil {
		return "", fmt.Errorf("create the agy memory sessions index: %w", err)
	}
	return dir, nil
}

// RemoveMemorySessions deletes a process's index folder once the process
// has exited; one that is not there is gone.
func RemoveMemorySessions(dir string) error {
	if err := os.RemoveAll(dir); err != nil {
		return fmt.Errorf("delete the agy memory sessions index %s: %w", dir, err)
	}
	return nil
}

// MemorySession is one index entry: the agy session and the thread whose
// memory it receives.
type MemorySession struct {
	ThreadID  string `json:"threadId"`
	SessionID string `json:"sessionId"`
}

// memorySessionName is the file of sessionID's entry in an index folder.
func memorySessionName(sessionID string) string {
	sum := sha256.Sum256([]byte(sessionID))
	return hex.EncodeToString(sum[:]) + ".json"
}

// ReadMemorySession is sessionID's entry in the index folder dir; ok is
// false when there is none. An entry that cannot be read, or that names
// another session or no thread, is an error.
func ReadMemorySession(dir, sessionID string) (_ MemorySession, ok bool, err error) {
	file, err := os.Open(filepath.Join(dir, memorySessionName(sessionID)))
	if errors.Is(err, fs.ErrNotExist) {
		return MemorySession{}, false, nil
	}
	if err != nil {
		return MemorySession{}, false, fmt.Errorf("open the memory session of agy session %s: %w", sessionID, err)
	}
	defer func() {
		if closeErr := file.Close(); closeErr != nil && err == nil {
			err = fmt.Errorf("close the memory session of agy session %s: %w", sessionID, closeErr)
		}
	}()
	data, err := io.ReadAll(io.LimitReader(file, maxMemorySessionBytes+1))
	if err != nil {
		return MemorySession{}, false, fmt.Errorf("read the memory session of agy session %s: %w", sessionID, err)
	}
	if len(data) > maxMemorySessionBytes {
		return MemorySession{}, false, fmt.Errorf("the memory session of agy session %s is over %d bytes", sessionID, maxMemorySessionBytes)
	}
	var entry MemorySession
	if err := json.Unmarshal(data, &entry); err != nil {
		return MemorySession{}, false, fmt.Errorf("decode the memory session of agy session %s: %w", sessionID, err)
	}
	if entry.SessionID != sessionID || entry.ThreadID == "" {
		return MemorySession{}, false, fmt.Errorf("the memory session of agy session %s names session %q, thread %q", sessionID, entry.SessionID, entry.ThreadID)
	}
	return entry, true, nil
}

// WriteMemorySession indexes entry in the index folder dir of the process
// its session runs on. The app writes it once agy has opened the session,
// before the session takes a send; agy admits one session of a
// conversation per process at a time.
func WriteMemorySession(dir string, entry MemorySession) error {
	if entry.SessionID == "" || entry.ThreadID == "" {
		return fmt.Errorf("index the agy session %q of thread %q for its memory: an id is missing", entry.SessionID, entry.ThreadID)
	}
	if err := atomicfile.WriteJSON(filepath.Join(dir, memorySessionName(entry.SessionID)), entry); err != nil {
		return fmt.Errorf("index the agy session %s for its memory: %w", entry.SessionID, err)
	}
	return nil
}

// RemoveMemorySession deletes sessionID's entry in the index folder dir;
// one that is not there is gone.
func RemoveMemorySession(dir, sessionID string) error {
	if err := os.Remove(filepath.Join(dir, memorySessionName(sessionID))); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("remove the memory index entry of agy session %s: %w", sessionID, err)
	}
	return nil
}

// SweepMemorySessions deletes every index folder under root. It runs at
// boot, before this run opens any agy session, so every folder belongs to
// a process of an earlier run.
func SweepMemorySessions(root string) error {
	if err := os.RemoveAll(root); err != nil {
		return fmt.Errorf("delete the agy memory sessions index: %w", err)
	}
	return nil
}
