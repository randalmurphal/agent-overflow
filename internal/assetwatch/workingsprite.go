package assetwatch

import (
	"path/filepath"
	"strings"
	"time"

	"agent-overflow/internal/fswatch"
)

const workingSpriteDebounce = 250 * time.Millisecond

// WorkingSpriteWatcher watches the flat working-sprites directory and emits
// one debounced notification when either half of a sprite changes.
type WorkingSpriteWatcher struct {
	core *watcher
}

// NewWorkingSpriteWatcher arms a production working-sprites directory watcher.
func NewWorkingSpriteWatcher(dir string, emit func()) (*WorkingSpriteWatcher, error) {
	core, err := newWatcher("working-sprite watcher", dir, workingSpriteFileRelevant, fswatch.Config{Debounce: workingSpriteDebounce, Emit: emit}, fswatch.FromWatcher)
	if err != nil {
		return nil, err
	}
	return &WorkingSpriteWatcher{core: core}, nil
}

func (w *WorkingSpriteWatcher) Close() error {
	if w == nil || w.core == nil {
		return nil
	}
	return w.core.Close()
}

// workingSpriteFileRelevant admits both halves of a sprite. The generated
// reference page is a .md file, so the extension keeps it out.
func workingSpriteFileRelevant(name string) bool {
	extension := strings.ToLower(filepath.Ext(name))
	return extension == ".png" || extension == ".json"
}
