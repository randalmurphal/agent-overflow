// Package filepreview serves generated pages from a confined directory at an
// independently authenticated origin. It never mounts files on the app's mux.
package filepreview

import (
	"errors"
	"fmt"
	"io/fs"
	"log"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"

	"agent-overflow/internal/editor"
)

// resolve selects the workspace for relative assets, or the containing folder
// for a file outside it. Opening through os.Root below is the containment gate;
// a preliminary stat or symlink resolution alone would race filesystem changes.
func resolve(file, workspace string) (directory, target string, err error) {
	abs, err := editor.ResolvePath(file, workspace)
	if err != nil {
		return "", "", err
	}
	switch strings.ToLower(filepath.Ext(abs)) {
	case ".html", ".htm":
	default:
		return "", "", fmt.Errorf("preview requires an HTML file")
	}
	directory = filepath.Dir(abs)
	if workspace != "" {
		if rel, relErr := filepath.Rel(workspace, abs); relErr == nil && filepath.IsLocal(rel) {
			directory = workspace
			if strings.HasPrefix(filepath.ToSlash(rel), ".evidence/") {
				directory = filepath.Join(workspace, ".evidence")
			}
		}
	}
	rel, err := filepath.Rel(directory, abs)
	if err != nil || !filepath.IsLocal(rel) {
		return "", "", fmt.Errorf("the preview file is outside its directory")
	}
	target = filepath.ToSlash(rel)
	if !allowedPath(target) {
		return "", "", fmt.Errorf("hidden files cannot be previewed")
	}
	return directory, target, nil
}

// A generated page gets a separate origin rooted at .evidence. A link
// named .evidence must never turn another directory into that origin.
func openDirectory(directory string) (*os.Root, error) {
	if filepath.Base(directory) != ".evidence" {
		return os.OpenRoot(directory)
	}
	info, err := os.Lstat(directory)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, errors.New(".evidence must be a directory, not a symlink")
	}
	root, err := os.OpenRoot(directory)
	if err != nil {
		return nil, err
	}
	opened, err := root.Stat(".")
	if err != nil || !os.SameFile(info, opened) {
		return nil, errors.Join(errors.New("preview directory changed"), err, root.Close())
	}
	return root, nil
}

func allowedPath(name string) bool {
	if !fs.ValidPath(name) || strings.Contains(name, `\`) {
		return false
	}
	for _, part := range strings.Split(name, "/") {
		if strings.HasPrefix(part, ".") {
			return false
		}
	}
	return true
}

// files serves the folder dir of root.
type files struct {
	root *os.Root
	dir  string
}

// open answers the file at name once it is known to be the one name visibly
// leads to: a path replaced while it opens is refused.
func (f files) open(name string) (*os.File, error) {
	file, err := openFile(f.root, path.Join(f.dir, name))
	if err != nil {
		return nil, err
	}
	opened, err := file.Stat()
	if err == nil {
		var visible fs.FileInfo
		if visible, err = visibleStat(f.root, f.dir, name); err == nil && !os.SameFile(opened, visible) {
			err = &fs.PathError{Op: "open", Path: name, Err: fs.ErrNotExist}
		}
	}
	if err != nil {
		return nil, errors.Join(err, file.Close())
	}
	return file, nil
}

// links reads the page at name, a path under root.
func (f files) links(name string) (_ pageLinks, err error) {
	if f.dir != "." {
		name = strings.TrimPrefix(name, f.dir+"/")
	}
	if err := f.check(name); err != nil {
		return pageLinks{}, err
	}
	file, err := f.open(name)
	if err != nil {
		return pageLinks{}, err
	}
	defer func() { err = errors.Join(err, file.Close()) }()
	return readLinks(file), nil
}

func (f files) check(name string) (err error) {
	file, err := f.open(name)
	if err != nil {
		return fmt.Errorf("open preview file: %w", err)
	}
	defer func() { err = errors.Join(err, file.Close()) }()
	info, err := file.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("preview requires a regular file")
	}
	return nil
}

func (f files) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", "no-referrer")
	// Previews share a host, so a page of another folder is same-site and its
	// requests carry this origin's cookie. It may not embed these files.
	w.Header().Set("Cross-Origin-Resource-Policy", "same-origin")
	w.Header().Add("Content-Security-Policy", "frame-ancestors 'self'")
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "Use GET or HEAD to view this preview.", http.StatusMethodNotAllowed)
		return
	}
	// A service worker could outlive this directory and intercept a later
	// preview on a recycled origin. Ordinary scripts and workers still work.
	if r.Header.Get("Service-Worker") != "" || r.Header.Get("Sec-Fetch-Dest") == "serviceworker" {
		http.Error(w, "Service workers are unavailable in file previews.", http.StatusForbidden)
		return
	}
	name := strings.TrimPrefix(r.URL.Path, "/")
	if name == "" || strings.HasSuffix(name, "/") {
		name += "index.html"
	}
	if !allowedPath(name) {
		http.NotFound(w, r)
		return
	}
	file, err := f.open(name)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer func() {
		if err := file.Close(); err != nil {
			log.Printf("filepreview: close %s: %v", name, err)
		}
	}()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		http.NotFound(w, r)
		return
	}
	http.ServeContent(w, r, path.Base(name), info.ModTime(), file)
}

func previewPath(name string) string { return (&url.URL{Path: "/" + name}).EscapedPath() }
