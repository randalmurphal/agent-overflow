package filepreview

import (
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"

	"agent-overflow/internal/transport"
)

// Tab serves one page and the files of its site to one of the app's own
// browser tabs, over loopback, until Close.
type Tab struct {
	entry
	directory string
}

// OpenTab serves file's site. An engine refuses a file:// page its module
// scripts and fetches, and looks for "/app.js" at the filesystem root. The site
// is known, the site the page was served from before, while that still holds it: a
// page reached by a link does not say its site. Another folder that holds more of
// the files it names, or for a page with no known site the one its addresses are
// written against (chooseSite), comes first. Any other page has its workspace, or
// .evidence when it is in it. OpenTab answers nil for such a page when it names
// a file only its file:// address can load (needsFile). The caller authorized
// file, and the paths are canonical.
func OpenTab(file, workspace, known string) (_ *Tab, err error) {
	bounds, _, err := resolve(file, workspace)
	if err != nil {
		return nil, err
	}
	// The workspace's own root, so .evidence or a build folder that is
	// deleted and written again is still served.
	root, err := os.OpenRoot(workspace)
	if err != nil {
		return nil, err
	}
	keep := false
	defer func() {
		if !keep {
			err = errors.Join(err, root.Close())
		}
	}()
	page, err := slashRel(workspace, file)
	if err != nil {
		return nil, err
	}
	top, err := slashRel(workspace, bounds)
	if err != nil {
		return nil, err
	}
	links, err := files{root: root, dir: top}.links(page)
	if err != nil {
		return nil, err
	}
	dir, ok := knownSite(workspace, known, top, page)
	if best, found := siteRoot(root, top, page, links); found && (!ok || holds(root, best, links) > holds(root, dir, links)) {
		dir, ok = best, true
	}
	if !ok {
		dir, ok = chooseSite(root, top, page, top == ".evidence", links)
	}
	if !ok {
		if needsFile(root, workspace, top, page, links) {
			return nil, nil
		}
		dir = top
	}
	tab := &Tab{entry: entry{files: files{root: root, dir: dir}}, directory: filepath.Join(workspace, filepath.FromSlash(dir))}
	tab.gateway, tab.port, err = transport.NewContentPreview(transport.PreviewGatewayConfig{UntilClosed: true, Port: transport.StablePreviewPort(tab.directory)}, tab.files, true)
	if err != nil {
		return nil, err
	}
	keep = true
	return tab, nil
}

// knownSite is known as a path under workspace, when it holds page and lies in
// top.
func knownSite(workspace, known, top, page string) (string, bool) {
	if known == "" {
		return "", false
	}
	dir, err := slashRel(workspace, known)
	if err != nil {
		return "", false
	}
	return dir, inFolder(dir, page) && (dir == top || inFolder(top, dir))
}

func inFolder(dir, name string) bool { return dir == "." || strings.HasPrefix(name, dir+"/") }

// Directory is the folder at the tab's origin.
func (t *Tab) Directory() string { return t.directory }

// Same is whether other serves the folder t does, in the same workspace as it is
// on disk.
func (t *Tab) Same(other *Tab) bool {
	if t.directory != other.directory {
		return false
	}
	mine, err := t.root.Stat(".")
	if err != nil {
		return false
	}
	theirs, err := other.root.Stat(".")
	return err == nil && os.SameFile(mine, theirs)
}

// Has reports whether the origin serves a file at name.
func (t *Tab) Has(name string) bool {
	info, err := visibleStat(t.root, t.dir, name)
	return err == nil && info.Mode().IsRegular()
}

// URL is a single-use address for name.
func (t *Tab) URL(name string) (string, error) {
	if err := t.check(name); err != nil {
		return "", err
	}
	return t.gateway.MintURL("", t.port, previewPath(name))
}

func (t *Tab) Close() { t.close() }

func slashRel(base, target string) (string, error) {
	rel, err := filepath.Rel(base, target)
	if err != nil || !filepath.IsLocal(rel) {
		return "", fmt.Errorf("%s is outside %s", target, base)
	}
	return path.Clean(filepath.ToSlash(rel)), nil
}
