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
	mode      transport.PreviewMode
}

// OpenTab serves file's site, or answers nil when the page shows as well from
// its file:// address: an engine refuses such a page its module scripts and
// looks for "/app.js" at the filesystem root, and shows it everything else.
// The site is the page's own folder, or the nearest one above it that its
// addresses are written against; never more than the workspace, or .evidence
// for a page in it. known, when set, is the site a page was served from before,
// used while it still holds file: a page reached by a link does not say it. mode
// is whether the site may load from the network. The caller authorized file, and the paths are canonical.
func OpenTab(file, workspace, known string, mode transport.PreviewMode) (_ *Tab, err error) {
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
	dir, ok := knownSite(workspace, known, top, page)
	if !ok {
		links, err := files{root: root, dir: top}.links(page)
		if err != nil {
			return nil, err
		}
		if dir, ok = chooseSite(root, top, page, top == ".evidence", links); !ok {
			return nil, nil
		}
	}
	tab := &Tab{mode: mode, entry: entry{files: files{root: root, dir: dir}}, directory: filepath.Join(workspace, filepath.FromSlash(dir))}
	tab.gateway, tab.port, err = transport.NewContentPreview(transport.PreviewGatewayConfig{UntilClosed: true}, tab.files, true)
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
	return t.gateway.MintURL(t.mode, "", t.port, previewPath(name))
}

func (t *Tab) Close() { t.close() }

func slashRel(base, target string) (string, error) {
	rel, err := filepath.Rel(base, target)
	if err != nil || !filepath.IsLocal(rel) {
		return "", fmt.Errorf("%s is outside %s", target, base)
	}
	return path.Clean(filepath.ToSlash(rel)), nil
}
