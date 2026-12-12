package provider

import (
	"errors"
	"fmt"
	"path/filepath"
)

// Home is the provider home Agent Overflow reads and writes a session's
// files under: `<Dir>/.claude`, `<Dir>/.claude.json` and `<Dir>/.codex`.
// The application resolves one for each operation it admits and passes it
// down; a session config carries it so that no session starts without one
// having been chosen.
//
// A Home does not choose the home a spawned process runs under. The process
// inherits that from its environment (HOME), and nothing here sets it.
// Every home is the canonical one, the user's own provider home, so in an
// ordinary boot the two are the same directory. An isolated boot pins Dir to
// its harness home, and a keep-home boot leaves the child on the real HOME.
//
// The zero value names no home, and every API that takes a Home refuses it
// (ErrNoHome).
type Home struct {
	dir string
}

// ErrNoHome is the refusal of an operation that was given no provider home.
var ErrNoHome = errors.New("no provider home was resolved for this operation")

// CanonicalHome is the user's own provider home rooted at dir, which must be
// absolute.
func CanonicalHome(dir string) (Home, error) {
	if !filepath.IsAbs(dir) {
		return Home{}, fmt.Errorf("provider home %q is not an absolute path", dir)
	}
	return Home{dir: filepath.Clean(dir)}, nil
}

// Dir is the directory the home's provider folders sit in.
func (h Home) Dir() string { return h.dir }

// IsZero reports whether h names no home.
func (h Home) IsZero() bool { return h.dir == "" }

// Require returns ErrNoHome for the zero Home.
func (h Home) Require() error {
	if h.IsZero() {
		return ErrNoHome
	}
	return nil
}
