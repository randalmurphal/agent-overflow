package filepreview

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"agent-overflow/internal/transport"
)

const maxDirectories = 16

type key struct {
	directory string
	// site is the folder of directory at the origin (chooseSite).
	site  string
	local bool
}

type entry struct {
	files
	gateway *transport.PreviewGateway
	port    int
	used    uint64
}

func (e *entry) close() {
	e.gateway.Close()
	_ = e.root.Close()
}

// holds reports whether root is the directory the entry holds open.
func (e *entry) holds(root *os.Root) bool {
	held, err := e.root.Stat(".")
	if err != nil {
		return false
	}
	now, err := root.Stat(".")
	return err == nil && os.SameFile(held, now)
}

// Manager holds at most sixteen independently authorized directories. The
// least recently opened expires when another is opened. Each new entry gets a
// fresh grant book, even if its listener happens to reuse an earlier port.
type Manager struct {
	mu      sync.Mutex
	config  transport.PreviewGatewayConfig
	entries map[key]*entry
	serial  uint64
	closed  bool
}

func New(cfg transport.PreviewGatewayConfig) *Manager {
	return &Manager{config: cfg, entries: make(map[key]*entry)}
}

// Open returns a single-use URL. Local must come from the transport's host
// presence proof, never a wire argument. Even a local paired caller retains
// its principal so revoking that session ends its previews.
func (m *Manager) Open(mode transport.PreviewMode, file, workspace, principal string, local bool) (_ string, err error) {
	directory, target, err := resolve(file, workspace)
	if err != nil {
		return "", err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return "", errors.New("file previews stopped; reconnect to this computer")
	}
	root, err := openDirectory(directory)
	if err != nil {
		return "", err
	}
	keep := false
	defer func() {
		if !keep {
			err = errors.Join(err, root.Close())
		}
	}()
	links, err := files{root: root, dir: "."}.links(target)
	if err != nil {
		return "", err
	}
	site, ok := chooseSite(root, ".", target, filepath.Base(directory) == ".evidence", links)
	if !ok {
		site = "."
	}
	if site != "." {
		target = strings.TrimPrefix(target, site+"/")
	}
	k := key{directory, site, local}
	e := m.entries[k]
	if e != nil && !e.holds(root) {
		// Deleted and written again, as a build does to its folder.
		delete(m.entries, k)
		e.close()
		e = nil
	}
	if e == nil {
		e = &entry{files: files{root: root, dir: site}}
		e.gateway, e.port, err = transport.NewContentPreview(m.config, e.files, k.local)
		if err != nil {
			return "", err
		}
		keep = true
		if len(m.entries) >= maxDirectories {
			var oldest key
			var oldestEntry *entry
			for candidate, existing := range m.entries {
				if oldestEntry == nil || existing.used < oldestEntry.used {
					oldest, oldestEntry = candidate, existing
				}
			}
			delete(m.entries, oldest)
			oldestEntry.close()
		}
		m.entries[k] = e
	}
	m.serial++
	e.used = m.serial
	return e.gateway.MintURL(mode, principal, e.port, previewPath(target))
}

func (m *Manager) Close() {
	m.mu.Lock()
	m.closed = true
	entries := m.entries
	m.entries = nil
	m.mu.Unlock()
	for _, e := range entries {
		e.close()
	}
}

// CloseNetwork ends remote previews when the host changes its sharing policy.
// Local pages remain usable; a later remote open must bind from current sources.
func (m *Manager) CloseNetwork() {
	m.mu.Lock()
	var retired []*entry
	for k, e := range m.entries {
		if !k.local {
			delete(m.entries, k)
			retired = append(retired, e)
		}
	}
	m.mu.Unlock()
	for _, e := range retired {
		e.close()
	}
}
