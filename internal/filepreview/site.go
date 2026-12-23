package filepreview

import (
	"bytes"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"

	"golang.org/x/net/html"
)

// maxScannedPageBytes bounds how much of a page is read for its addresses.
const maxScannedPageBytes = 1 << 20

// pageLinks is what a page's own tags say about where it expects its files.
type pageLinks struct {
	// rooted are its addresses from the origin's root ("/assets/app.js"), as
	// paths under it.
	rooted []string
	// up is how many folders above its own its relative addresses reach.
	up int
	// relative are its other addresses, as paths from its own folder.
	relative []string
	// leads are where its links lead on its own site: "/a" from the root, and
	// "a" from its own folder.
	leads []string
	// scripts is whether it runs any script.
	scripts bool
	// files is whether it, or a script or style in it, names a file:// address.
	files bool
	// module is whether it loads a module script by address from its own site,
	// which no engine runs for a file:// page.
	module bool
}

func readLinks(page io.Reader) (pageLinks, error) {
	var links pageLinks
	// base is the folder of the page's first <base>, which its relative
	// addresses start from; foreign is one on another site.
	base, based, foreign := "", false, false
	text, err := io.ReadAll(io.LimitReader(page, maxScannedPageBytes))
	if err != nil {
		return pageLinks{}, err
	}
	links.files = bytes.Contains(bytes.ToLower(text), []byte("file://"))
	tokens := html.NewTokenizer(bytes.NewReader(text))
	for {
		kind := tokens.Next()
		if kind == html.ErrorToken {
			// The end of the page, or of what is read of it.
			return links, nil
		}
		if kind != html.StartTagToken && kind != html.SelfClosingTagToken {
			continue
		}
		token := tokens.Token()
		links.scripts = links.scripts || token.Data == "script"
		var address, scriptType string
		for _, attr := range token.Attr {
			switch attr.Key {
			case "src", "href":
				address = attr.Val
			case "type":
				scriptType = attr.Val
			}
		}
		u, err := url.Parse(strings.TrimSpace(address))
		if err != nil {
			continue
		}
		if token.Data == "base" {
			if address != "" && !based {
				based, foreign = true, u.Scheme != "" || u.Host != ""
				base = u.Path[:strings.LastIndexByte(u.Path, '/')+1]
			}
			continue
		}
		if foreign || u.Scheme != "" || u.Host != "" || u.Path == "" {
			continue
		}
		target := u.Path
		if !strings.HasPrefix(target, "/") {
			target = base + target
		}
		if token.Data == "a" || token.Data == "area" {
			// Where the page leads, not what it loads.
			links.leads = append(links.leads, path.Clean(target))
			continue
		}
		if strings.HasPrefix(target, "/") {
			links.rooted = append(links.rooted, path.Clean(target)[1:])
		} else {
			up := 0
			for rest := path.Clean(target); rest == ".." || strings.HasPrefix(rest, "../"); rest = strings.TrimPrefix(rest[2:], "/") {
				up++
			}
			links.up = max(links.up, up)
			links.relative = append(links.relative, path.Clean(target))
		}
		if token.Data == "script" && strings.EqualFold(strings.TrimSpace(scriptType), "module") {
			links.module = true
		}
	}
}

// siteRoot is the folder page's rooted addresses are written against: of those
// from the page's own up to top that its relative addresses stay in, the one
// that holds the most of the files they name, and the nearest of equals.
// "dist/index.html" asking for "/assets/app.js" has dist. ok is false when none
// holds any. page is a path under root.
func siteRoot(root *os.Root, top, page string, links pageLinks) (site string, ok bool) {
	most := 0
	dir := path.Dir(page)
	for up := 0; ; up++ {
		if up >= links.up {
			if held := holds(root, dir, links); held > most {
				site, most = dir, held
			}
		}
		if dir == top || dir == "." {
			return site, most > 0
		}
		dir = path.Dir(dir)
	}
}

// holds is how many of the files the page names from the root dir has there.
func holds(root *os.Root, dir string, links pageLinks) int {
	held := 0
	for _, name := range links.rooted {
		if info, err := visibleStat(root, dir, name); err == nil && info.Mode().IsRegular() {
			held++
		}
	}
	return held
}

// chooseSite is the folder to serve page from: siteRoot, or for a page that
// loads module scripts and names nothing from the root, the nearest folder its
// relative addresses stay in. bundle is whether top is .evidence, which is one
// site as a whole unless the page's own tags say otherwise. ok is false for a
// page that needs neither.
func chooseSite(root *os.Root, top, page string, bundle bool, links pageLinks) (site string, ok bool) {
	if site, ok := siteRoot(root, top, page, links); ok {
		return site, true
	}
	if links.module && bundle {
		return top, true
	}
	if links.module {
		return folderAbove(top, page, links.up), true
	}
	return "", false
}

// needsFile is whether page, in workspace, names a file that opens from its own
// file:// address and not from top: a file:// address, which a page served over
// HTTP may not load, a hidden file, a link out of top, or a full path on this
// computer. A link to one counts for a page that runs no script, which gains
// nothing from being served.
func needsFile(root *os.Root, workspace, top, page string, links pageLinks) bool {
	regular := func(name string) bool {
		info, err := os.Stat(name)
		return err == nil && info.Mode().IsRegular()
	}
	rooted, relative := links.rooted, links.relative
	if !links.scripts {
		for _, name := range links.leads {
			if name, ok := strings.CutPrefix(name, "/"); ok {
				rooted = append(rooted, name)
			} else {
				relative = append(relative, name)
			}
		}
	}
	for _, name := range rooted {
		if regular("/" + name) {
			return true
		}
	}
	for _, name := range relative {
		full := path.Join(path.Dir(page), name)
		if !regular(filepath.Join(workspace, filepath.FromSlash(full))) {
			continue
		}
		rel, ok := full, true
		if top != "." {
			rel, ok = strings.CutPrefix(full, top+"/")
		}
		if !ok {
			return true
		}
		if _, err := visibleStat(root, top, rel); err != nil {
			return true
		}
	}
	return links.files
}

// folderAbove is the folder up levels above page's own, no higher than top.
func folderAbove(top, page string, up int) string {
	dir := path.Dir(page)
	for ; up > 0 && dir != top && dir != "."; up-- {
		dir = path.Dir(dir)
	}
	return dir
}

// visiblePath is name under dir with its symbolic links followed, refused when
// one leads to a hidden path or out of dir. os.Root keeps a link inside root,
// but root can hold more than dir, and a visible name can link to a hidden one.
func visiblePath(root *os.Root, dir, name string) (string, error) {
	const maxLinks = 40
	refused := &fs.PathError{Op: "open", Path: name, Err: fs.ErrNotExist}
	for range maxLinks {
		if !allowedPath(name) {
			return "", refused
		}
		full := path.Join(dir, name)
		followed := false
		for end := 0; end < len(full) && !followed; {
			if next := strings.IndexByte(full[end+1:], '/'); next < 0 {
				end = len(full)
			} else {
				end += 1 + next
			}
			info, err := root.Lstat(full[:end])
			if err != nil {
				return "", err
			}
			if info.Mode()&fs.ModeSymlink == 0 {
				continue
			}
			target, err := root.Readlink(full[:end])
			if err != nil {
				return "", err
			}
			if filepath.IsAbs(target) {
				return "", refused
			}
			full = path.Join(path.Dir(full[:end]), filepath.ToSlash(target), full[end:])
			followed = true
		}
		if !followed {
			return full, nil
		}
		if dir != "." {
			under, ok := strings.CutPrefix(full, dir+"/")
			if !ok {
				return "", refused
			}
			full = under
		}
		name = full
	}
	return "", refused
}

func visibleStat(root *os.Root, dir, name string) (fs.FileInfo, error) {
	full, err := visiblePath(root, dir, name)
	if err != nil {
		return nil, err
	}
	return root.Lstat(full)
}
