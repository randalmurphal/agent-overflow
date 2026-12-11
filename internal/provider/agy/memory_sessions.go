package agy

import (
	"crypto/rand"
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
// memory plan, from the index. Each live app session of an agy conversation
// publishes an entry file of its own, named from a hash of the session id
// and an owner id the publisher draws, holding the routing ids and nothing
// else, and removes only that file when it closes: a resumed session's
// entry survives the late cleanup of the session it replaced. The folder is
// under the app's config directory, outside every folder agy is given as a
// root.

// memorySessionsFolder holds the index under the app's config directory.
const memorySessionsFolder = "agy-memory-sessions"

// maxMemorySessionBytes bounds an index file the hook reads.
const maxMemorySessionBytes = 64 << 10

// MemorySessionsRoot is the folder under configDir that holds the index.
func MemorySessionsRoot(configDir string) string {
	return filepath.Join(configDir, memorySessionsFolder)
}

// MemorySession is one index entry: the agy session and the thread whose
// memory it receives.
type MemorySession struct {
	ThreadID  string `json:"threadId"`
	SessionID string `json:"sessionId"`
}

// memorySessionPrefix opens the file name of every entry of sessionID.
func memorySessionPrefix(sessionID string) string {
	sum := sha256.Sum256([]byte(sessionID))
	return hex.EncodeToString(sum[:]) + "-"
}

// memorySessionName is the file of owner's entry of sessionID.
func memorySessionName(sessionID, owner string) string {
	return memorySessionPrefix(sessionID) + owner + ".json"
}

// ReadMemorySession is sessionID's entry in the index under root; ok is
// false when there is none. An entry that names another session or no
// thread, or entries of the session that name different threads, are an
// error.
func ReadMemorySession(root, sessionID string) (_ MemorySession, ok bool, err error) {
	files, err := filepath.Glob(filepath.Join(root, memorySessionPrefix(sessionID)+"*.json"))
	if err != nil {
		return MemorySession{}, false, fmt.Errorf("list the memory sessions of agy session %s: %w", sessionID, err)
	}
	var found MemorySession
	for _, path := range files {
		entry, there, err := readMemorySessionFile(path, sessionID)
		if err != nil {
			return MemorySession{}, false, err
		}
		if !there {
			continue
		}
		if ok && entry != found {
			return MemorySession{}, false, fmt.Errorf("the memory sessions of agy session %s name threads %q and %q", sessionID, found.ThreadID, entry.ThreadID)
		}
		found, ok = entry, true
	}
	return found, ok, nil
}

// readMemorySessionFile is the entry of sessionID in the file at path; ok
// is false when the file is gone.
func readMemorySessionFile(path, sessionID string) (_ MemorySession, ok bool, err error) {
	file, err := os.Open(path)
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

// WriteMemorySession publishes entry under root as a file of its own and
// returns the owner id that names it, for RemoveMemorySession. The app
// writes it once agy has opened the session, before the session takes a
// send.
func WriteMemorySession(root string, entry MemorySession) (string, error) {
	if entry.SessionID == "" || entry.ThreadID == "" {
		return "", fmt.Errorf("index the agy session %q of thread %q for its memory: an id is missing", entry.SessionID, entry.ThreadID)
	}
	if err := os.MkdirAll(root, 0o700); err != nil {
		return "", fmt.Errorf("index the agy session %s for its memory: %w", entry.SessionID, err)
	}
	var id [8]byte
	if _, err := rand.Read(id[:]); err != nil {
		return "", fmt.Errorf("index the agy session %s for its memory: %w", entry.SessionID, err)
	}
	owner := hex.EncodeToString(id[:])
	if err := atomicfile.WriteJSON(filepath.Join(root, memorySessionName(entry.SessionID, owner)), entry); err != nil {
		return "", fmt.Errorf("index the agy session %s for its memory: %w", entry.SessionID, err)
	}
	return owner, nil
}

// RemoveMemorySession deletes owner's entry of sessionID under root, and
// no other; one that is not there is gone.
func RemoveMemorySession(root, sessionID, owner string) error {
	if err := os.Remove(filepath.Join(root, memorySessionName(sessionID, owner))); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("remove the memory index entry of agy session %s: %w", sessionID, err)
	}
	return nil
}

// SweepMemorySessions deletes the index under root. It runs at boot, before
// this run opens any agy session, so every entry belongs to a session of an
// earlier run.
func SweepMemorySessions(root string) error {
	if err := os.RemoveAll(root); err != nil {
		return fmt.Errorf("delete the agy memory sessions index: %w", err)
	}
	return nil
}
