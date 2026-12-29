package wsllauncher

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"agent-overflow/internal/appidentity"
	"agent-overflow/internal/atomicfile"
	"agent-overflow/internal/theme"
)

// BackgroundCache belongs to one launcher profile and distro. Use a digest
// so a distro name never becomes a Windows path component.
type BackgroundCache struct{ path, saved string }

func NewBackgroundCache(dir, mode, distro string) BackgroundCache {
	if dir == "" || distro == "" {
		return BackgroundCache{}
	}
	key := sha256.Sum256([]byte(strings.ToLower(distro)))
	name := appidentity.StateFileName(fmt.Sprintf("background-%x.json", key[:16]), mode)
	return BackgroundCache{path: filepath.Join(dir, name)}
}

func (cache *BackgroundCache) Load() (string, error) {
	cache.saved = ""
	if cache.path == "" {
		return "", nil
	}
	var hex string
	found, err := atomicfile.ReadJSON(cache.path, &hex)
	if !found || err != nil {
		return "", err
	}
	if !validBackground(hex) {
		return "", errors.New("invalid cached window background")
	}
	cache.saved = hex
	return hex, nil
}

// Save skips replayed colors. Only a successful write advances the cache.
func (cache *BackgroundCache) Save(hex string) error {
	if !validBackground(hex) {
		return errors.New("invalid window background")
	}
	if cache.path == "" || strings.EqualFold(cache.saved, hex) {
		return nil
	}
	if err := atomicfile.WriteJSON(cache.path, hex); err != nil {
		return err
	}
	cache.saved = hex
	return nil
}

func validBackground(hex string) bool {
	if len(hex) != 7 {
		return false
	}
	_, _, _, err := theme.ParseHexColor(hex)
	return err == nil
}
