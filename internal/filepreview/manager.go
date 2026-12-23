package filepreview

import (
	"errors"
	"sync"

	"agent-overflow/internal/transport"
)

const maxDirectories = 16

type key struct {
	directory string
	local     bool
}

type entry struct {
	files
	gateway *transport.PreviewGateway
	port    int
	used    uint64
}

func (e *entry) close() { e.gateway.Close() }

// Manager holds independently authorized directories, at most limit of them
// when limit is set: the least recently opened expires when another is
// opened. Each new entry gets a fresh grant book, even if its listener happens
// to reuse an earlier port.
type Manager struct {
	limit   int
	mu      sync.Mutex
	config  transport.PreviewGatewayConfig
	entries map[key]*entry
	serial  uint64
	closed  bool
}

func New(cfg transport.PreviewGatewayConfig) *Manager {
	return &Manager{limit: maxDirectories, config: cfg, entries: make(map[key]*entry)}
}

// Tabs serves files to the app's own browser tabs, on loopback only. A
// directory stays open until Close, so a tab reloads and goes back however
// long it was left: a thread opens at most its workspace and its .evidence.
type Tabs struct{ manager *Manager }

func NewTabs() *Tabs {
	manager := New(transport.PreviewGatewayConfig{UntilClosed: true})
	manager.limit = 0
	return &Tabs{manager: manager}
}

// Open returns a single-use URL for file and the directory its origin serves.
// The caller has authorized the file.
func (t *Tabs) Open(file, workspace string) (address, directory string, err error) {
	return t.manager.open(transport.PreviewDirect, file, workspace, "", true)
}

func (t *Tabs) Close() { t.manager.Close() }

// Open returns a single-use URL. Local must come from the transport's host
// presence proof, never a wire argument. Even a local paired caller retains
// its principal so revoking that session ends its previews.
func (m *Manager) Open(mode transport.PreviewMode, file, workspace, principal string, local bool) (string, error) {
	address, _, err := m.open(mode, file, workspace, principal, local)
	return address, err
}

func (m *Manager) open(mode transport.PreviewMode, file, workspace, principal string, local bool) (address, directory string, err error) {
	directory, target, err := resolve(file, workspace)
	if err != nil {
		return "", "", err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return "", "", errors.New("file previews stopped; reconnect to this computer")
	}
	k := key{directory, local}
	e := m.entries[k]
	if e == nil {
		e = &entry{files: files{directory}}
		if err := e.check(target); err != nil {
			return "", "", err
		}
		e.gateway, e.port, err = transport.NewContentPreview(m.config, e.files, k.local)
		if err != nil {
			return "", "", err
		}
		if m.limit > 0 && len(m.entries) >= m.limit {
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
	} else if err := e.check(target); err != nil {
		return "", "", err
	}
	m.serial++
	e.used = m.serial
	address, err = e.gateway.MintURL(mode, principal, e.port, previewPath(target))
	return address, directory, err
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
