// Package memory builds what a session receives as memory
// (docs/specs/memory.md): the write rules, the user, project and home
// scopes' indexes, built from their facts' frontmatter at every delivery, an
// assistant's instructions.md and the maintenance warnings of the scopes it
// keeps, as the outputs of one hook command per part (Part, RunHook): each
// part whole at a session's start and after a compaction, and what changed
// in it since at each prompt, against each session's record of what it was
// shown of that part (changes.go). The app builds the same texts (Build) to
// report what their read or size costs the thread.
//
// Every read goes through an os.Root opened on the folder it reads, so a
// link out of it is never followed, and opens only regular files
// (agenthome.OpenRegular).
package memory

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"

	"agent-overflow/internal/atomicfile"
)

const (
	// homeFolder is the memory folder of an assistant's home.
	homeFolder = "memory"
	// ProjectPathFile records, in a project's memory folder, the absolute
	// path of the project it belongs to.
	ProjectPathFile = ".project-path"
	// maxKeyBytes bounds a project key, under every file system's 255-byte
	// name limit; a longer key keeps keyHashDigits of its path's hash.
	maxKeyBytes   = 200
	keyHashDigits = 15
)

// Plan is what one session's delivery holds. The app makes it from the
// thread and its assistant and writes it to the thread's plan file
// (PlanFile), which the hook reads.
type Plan struct {
	// User is the user scope's folder (UserDir), "" for a session that
	// receives no memory: such a plan has only its records, and its
	// delivery only ends what the session's earlier ones left
	// (HoldsAssistant).
	User string `json:"user,omitempty"`
	// Home is the home of the assistant whose current thread the session
	// is, "" for any other session. It delivers the home's instructions.md
	// and memory, and the maintenance warnings.
	Home string `json:"home,omitempty"`
	// Assistant is what the session's assistant starts with
	// (agenthome.SessionBlock), for a provider that takes it with the
	// memory (Session.Deliver); "" for any other. It is no part of the
	// memory: it goes in a message of its own, before it.
	Assistant string `json:"assistant,omitempty"`
	// Projects are the projects whose memory the session reads: one is
	// indexed; more, an assistant's, are listed with their folders.
	Projects []Project `json:"projects,omitempty"`
	// ReadOnly is set for a session in read-only mode, which refuses every
	// write: its delivery leaves out the write rules.
	ReadOnly bool `json:"read_only,omitempty"`
	// Records is the thread's records folder (RecordsDir), where each of
	// its provider sessions' runs record what it was shown.
	Records string `json:"records,omitempty"`
}

// Project is a project a delivery reads the memory of.
type Project struct {
	Name string `json:"name"`
	// Path is the project's repository.
	Path string `json:"path"`
	// Dir is its memory folder (ProjectDir).
	Dir string `json:"dir"`
}

// Part is one hook output of a delivery. Each provider shows the model a
// hook output whole only up to Limit, so every section that can grow is a
// part of its own, with that whole budget (docs/specs/memory.md,
// "Delivery"). The write rules, small and fixed, share the user index's
// part, which every delivery has, so read-only mode changes no part.
type Part string

const (
	// PartInstructions is an assistant's instructions.md.
	PartInstructions Part = "instructions"
	// PartHome is the index of an assistant's own memory.
	PartHome Part = "home"
	// PartProject is the project's index, or an assistant's project list.
	PartProject Part = "project"
	// PartUser is the user index and the write rules.
	PartUser Part = "user"
	// PartWarnings is an assistant's maintenance warnings, delivered when
	// nothing needs fixing too, so the parts follow from the plan alone.
	PartWarnings Part = "warnings"
)

// Parts are the parts of plan's delivery in delivery order, the most
// important first.
func (p Plan) Parts() []Part {
	var parts []Part
	if p.Home != "" {
		parts = append(parts, PartInstructions, PartHome)
	}
	if len(p.Projects) > 0 {
		parts = append(parts, PartProject)
	}
	if p.User != "" {
		parts = append(parts, PartUser)
	}
	if p.Home != "" {
		parts = append(parts, PartWarnings)
	}
	return parts
}

// absentParts are the parts a delivery can have that plan's does not.
func (p Plan) absentParts() []Part {
	parts := p.Parts()
	var absent []Part
	for _, part := range []Part{PartInstructions, PartHome, PartProject, PartUser, PartWarnings} {
		if !slices.Contains(parts, part) {
			absent = append(absent, part)
		}
	}
	return absent
}

// HeadingOf is the line part's whole delivery opens with: Heading for a
// delivery of one part, and Heading with the part's place among them for
// one of several, so each output tells the provider which part it is.
func (p Plan) HeadingOf(part Part) string {
	parts := p.Parts()
	if len(parts) == 1 {
		return Heading
	}
	return fmt.Sprintf("%s, part %d of %d", Heading, slices.Index(parts, part)+1, len(parts))
}

// UserDir is the user scope's folder under the app's config directory.
func UserDir(configDir string) string {
	return filepath.Join(configDir, "memory", "user")
}

// ProjectDir is the memory folder of the project at projectPath.
func ProjectDir(configDir, userHome, projectPath string) (string, error) {
	key, err := ProjectKey(userHome, projectPath)
	if err != nil {
		return "", err
	}
	return filepath.Join(configDir, "memory", "projects", key), nil
}

// HomeDir is the memory folder of an assistant's home.
func HomeDir(home string) string {
	return filepath.Join(home, homeFolder)
}

// ProjectKey names a project's memory folder: the project's path relative to
// userHome with every separator written as `--`, or its whole path the same
// way when it is outside userHome, so that key starts with `--`. Other
// characters stay, so the key reads as the path does. A key over maxKeyBytes
// keeps its start, cut at a character, and ends with `--` and the start of
// the path's SHA-256. Two paths share a key only when a folder name holds
// `--`; ProjectPathFile tells them apart.
func ProjectKey(userHome, projectPath string) (string, error) {
	if !filepath.IsAbs(projectPath) {
		return "", fmt.Errorf("the project path %q is not absolute", projectPath)
	}
	path := filepath.Clean(projectPath)
	if userHome != "" {
		rel, err := filepath.Rel(filepath.Clean(userHome), path)
		if err == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			path = rel
		}
	}
	key := strings.ReplaceAll(filepath.ToSlash(path), "/", "--")
	if len(key) <= maxKeyBytes {
		return key, nil
	}
	sum := sha256.Sum256([]byte(filepath.Clean(projectPath)))
	keep := maxKeyBytes - len("--") - keyHashDigits
	for keep > 0 && !utf8.RuneStart(key[keep]) {
		keep--
	}
	return key[:keep] + "--" + hex.EncodeToString(sum[:])[:keyHashDigits], nil
}

// Prepare creates the folders plan delivers that do not exist, and records
// each project's path in its folder (ProjectPathFile) when the folder records
// none, before the session that reads them starts: each provider is given
// folders that exist, and a session can write a scope nothing wrote before.
// It returns the folders the session may be given as writable: each one a
// folder, not a link to one, and no project folder Build turns off: one
// whose marker records another project, is not one path or could not be
// read (projectOwner). A folder it cannot create or vouch for is left out
// with an error.
func Prepare(plan Plan) (writable []string, err error) {
	if err := plan.validate(); err != nil {
		return nil, err
	}
	var errs []error
	keep := func(dir string, err error) {
		if err != nil {
			errs = append(errs, err)
			return
		}
		writable = append(writable, dir)
	}
	keep(plan.User, makeFolder(plan.User))
	for _, project := range plan.Projects {
		err := makeFolder(project.Dir)
		if err == nil {
			err = recordProjectPath(project, systemMarkerOps())
		}
		if err == nil {
			// A folder is writable only once its marker names the
			// project, so none Build turns off is. A marker that is not a
			// path is Build's to report.
			if owner := ownerOf(project); !owner.names(project) {
				err := errors.Join(owner.folderErr, owner.err)
				if err == nil && owner.recorded == "" {
					err = errors.New(ProjectPathFile + " is gone")
				}
				if err != nil && !errors.Is(err, errBadMarker) {
					errs = append(errs, fmt.Errorf("check whose the memory folder %s is: %w", project.Dir, err))
				}
				continue
			}
		}
		keep(project.Dir, err)
	}
	if plan.Home != "" {
		keep(HomeDir(plan.Home), makeHomeFolder(plan.Home))
	}
	return writable, errors.Join(errs...)
}

// errLinked refuses a scope folder that is a link: a session that may
// write where the link is could point it anywhere.
var errLinked = errors.New("is a link, not a folder, so it is not passed to the session as writable")

// makeFolder creates the scope folder dir when it does not exist and checks
// that it is a folder itself, not a link to one.
func makeFolder(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create the memory folder %s: %w", dir, err)
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return fmt.Errorf("check the memory folder %s: %w", dir, err)
	}
	return folderError(dir, info)
}

// makeHomeFolder is makeFolder for the memory folder of the home, created
// and checked through the home's root, since the assistant and its helpers
// may write the home.
func makeHomeFolder(home string) (err error) {
	dir := HomeDir(home)
	root, err := openFolder(home)
	if err != nil {
		return fmt.Errorf("open the home %s: %w", home, err)
	}
	defer closeInto(root, &err)
	if err := root.Mkdir(homeFolder, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return fmt.Errorf("create the memory folder %s: %w", dir, err)
	}
	info, err := root.Lstat(homeFolder)
	if err != nil {
		return fmt.Errorf("check the memory folder %s: %w", dir, err)
	}
	return folderError(dir, info)
}

// folderError refuses info, the Lstat of the scope folder dir, unless it is
// a folder.
func folderError(dir string, info fs.FileInfo) error {
	switch {
	case info.Mode()&fs.ModeSymlink != 0:
		return fmt.Errorf("the memory folder %s %w", dir, errLinked)
	case !info.IsDir():
		return fmt.Errorf("the memory folder %s is not a folder", dir)
	}
	return nil
}

// markerOps are the operations recordProjectPath publishes a marker with:
// the system's in production (systemMarkerOps), fakes in a test.
type markerOps struct {
	publish func(from, to string) (leftover string, err error)
	remove  func(name string) error
}

func systemMarkerOps() markerOps {
	return markerOps{publish: atomicfile.RenameNoReplace, remove: os.Remove}
}

// recordProjectPath writes project's path in its folder unless the folder
// records one. The marker appears whole: it is written to a hidden temporary
// file, which facts never are, and renamed into place without replacing a
// marker another Prepare published first. A marker published by a hard link
// whose temporary name could not be removed is published; the removal of
// the temporary file that ends every call tries it again and reports a
// failure.
func recordProjectPath(project Project, ops markerOps) (err error) {
	name := filepath.Join(project.Dir, ProjectPathFile)
	fail := func(err error) error { return fmt.Errorf("record the project's path in %s: %w", name, err) }
	if _, err := os.Lstat(name); err == nil {
		return nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return fail(err)
	}
	file, err := os.CreateTemp(project.Dir, ProjectPathFile+".tmp-*")
	if err != nil {
		return fail(err)
	}
	temp := file.Name()
	defer func() {
		if removeErr := ops.remove(temp); removeErr != nil && !errors.Is(removeErr, fs.ErrNotExist) {
			err = errors.Join(err, fail(removeErr))
		}
	}()
	_, err = file.WriteString(filepath.Clean(project.Path) + "\n")
	if err == nil {
		err = file.Sync()
	}
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		// A leftover is temp itself, which the deferred removal takes.
		_, err = ops.publish(temp, name)
	}
	if err != nil && !errors.Is(err, fs.ErrExist) {
		return fail(err)
	}
	return nil
}

// validateFor is validate for a hook run of part at event: part must be
// one of the plan's, and a prompt's run compares with the record, so it
// needs the records folder.
func (p Plan) validateFor(event HookEvent, part Part) error {
	if !slices.Contains(p.Parts(), part) {
		return fmt.Errorf("%q is not a part of this memory plan's delivery", part)
	}
	if event == AtPrompt {
		return p.validateRecorded()
	}
	return p.validate()
}

// validateRecorded is validate for a run that compares with what earlier
// ones sent, so it needs the records folder.
func (p Plan) validateRecorded() error {
	if p.Records == "" {
		return errors.New("a prompt's memory hook needs the records folder")
	}
	return p.validate()
}

// planPath is a path a plan carries, with what it is in an error's words.
type planPath struct{ what, path string }

// validate refuses a plan the hook could not carry or read: every path must
// be absolute, since the hook runs in the session's workspace, valid UTF-8,
// since the plan travels as JSON, and on one line, as a delivery shows it.
func (p Plan) validate() error {
	var paths []planPath
	if p.User != "" || p.Home != "" || p.Assistant != "" || len(p.Projects) > 0 {
		paths = append(paths, planPath{"the user folder", p.User})
	}
	if p.Records != "" {
		paths = append(paths, planPath{"the records folder", p.Records})
	}
	if p.Home != "" {
		paths = append(paths, planPath{"the home", p.Home})
	}
	for _, project := range p.Projects {
		if strings.TrimSpace(project.Name) == "" || !utf8.ValidString(project.Name) {
			return fmt.Errorf("the project at %q has no name a delivery can carry", project.Path)
		}
		paths = append(paths,
			planPath{"the project " + project.Name, project.Path},
			planPath{"the memory folder of " + project.Name, project.Dir})
	}
	for _, entry := range paths {
		if !filepath.IsAbs(entry.path) {
			return fmt.Errorf("%s %q is not an absolute path", entry.what, entry.path)
		}
		if !utf8.ValidString(entry.path) {
			return fmt.Errorf("%s %q is not valid UTF-8, which a delivery cannot carry", entry.what, entry.path)
		}
		if strings.ContainsAny(entry.path, "\n\r") {
			return fmt.Errorf("%s %q holds a line break, which a delivery cannot show", entry.what, entry.path)
		}
	}
	return nil
}
