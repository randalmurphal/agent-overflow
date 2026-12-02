package assetwatch

import (
	"path/filepath"
	"testing"

	"github.com/fsnotify/fsnotify"

	"agent-overflow/internal/workingsprite"
)

func TestWorkingSpriteWatcherStartsAWaitOnlyForSpriteFiles(t *testing.T) {
	observed := startObservedWatcher(t, "working-sprite watcher", t.TempDir(), workingSpriteFileRelevant)

	observed.expectNoChanges(t, "non-sprite files",
		observed.event(workingsprite.ReferenceFileName, fsnotify.Create), observed.event("notes.txt", fsnotify.Create),
		observed.event("source.gif", fsnotify.Write), observed.event("sources", fsnotify.Create))

	observed.expectChanges(t, "sprite files",
		observed.event("orb.png", fsnotify.Remove), observed.event("robo-papers.png", fsnotify.Create),
		observed.event("robo-papers.json", fsnotify.Create))
}

// internal/atomicfile names its temp file `<base>.tmp-NNNNN`, so the boot
// refresh of SPINNERS.md lands as `SPINNERS.md.tmp-123` whose
// extension is `.tmp-123`, neither `.png` nor `.json`.
func TestWorkingSpriteWatcherIgnoresAtomicfileTempNames(t *testing.T) {
	watcher, err := NewWorkingSpriteWatcher(t.TempDir(), func() {})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = watcher.Close() })

	for _, base := range []string{workingsprite.ReferenceFileName, "robo-papers.png", "robo-papers.json"} {
		name := base + ".tmp-2148294417"
		if watcher.core.relevant(filepath.Join(watcher.core.dir, name)) {
			t.Fatalf("%s is treated as a sprite file; an atomic write would echo back as an external change", name)
		}
	}
	for _, name := range []string{"robo-papers.png", "robo-papers.json", "ORB.PNG"} {
		if !watcher.core.relevant(filepath.Join(watcher.core.dir, name)) {
			t.Fatalf("%s is not relevant", name)
		}
	}
}
