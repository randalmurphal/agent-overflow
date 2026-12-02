package settings

import (
	"fmt"
	"log"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Bounds for the working-indicator lists. Both are generous next to normal
// use and exist for the same reason every other list bound in this package
// does: GetSettings ships the whole struct on every read, including to a
// LAN-attached client, so a hand-edited or agent-generated file must not
// decide how big that answer is.
const (
	// MaxWorkingCustomLabels caps the user's custom working-label list.
	MaxWorkingCustomLabels = 500
	// MaxWorkingLabelRunes caps one working label in runes rather than bytes:
	// this is display text in any script, and a byte bound would cut a
	// multi-byte label at a third the length of an English one.
	MaxWorkingLabelRunes = 80
	// MaxWorkingDisabledAnimations caps the exclusion list, sized well above
	// the built-in set plus a full custom sprites directory.
	MaxWorkingDisabledAnimations = 256
)

// workingAnimationIDPattern is the animation-id shape: kebab-case ASCII,
// the same rule internal/workingsprite applies to a sprite's filename stem.
//
// Duplicated rather than imported so this package stays dependency-free and
// because built-in sprites ship with the frontend and never appear on disk.
var workingAnimationIDPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,63}$`)

// WorkingCompactionAnimationNone disables the compaction override so the
// frontend falls back to the random pool. It is distinct from the empty
// string, which resolves to the built-in default compaction sprite.
const WorkingCompactionAnimationNone = "none"

// validateWorkingCustomLabels is the strict path (Update). Entries are
// trimmed and empties dropped (a blank row in the settings UI is an unfilled
// row), while an over-long or control-bearing label is refused rather than
// truncated so the next read agrees with what the user saved.
func validateWorkingCustomLabels(field string, labels []string) ([]string, error) {
	if len(labels) == 0 {
		return nil, nil
	}
	if len(labels) > MaxWorkingCustomLabels {
		return nil, fmt.Errorf("%s has %d entries, max is %d", field, len(labels), MaxWorkingCustomLabels)
	}
	for _, raw := range labels {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			continue
		}
		if err := validateWorkingLabel(field, trimmed); err != nil {
			return nil, err
		}
	}
	return dedupeTrimmed(labels, MaxWorkingCustomLabels), nil
}

func validateWorkingLabel(field, label string) error {
	if count := utf8.RuneCountInString(label); count > MaxWorkingLabelRunes {
		return fmt.Errorf("%s entry %q is %d characters, max is %d", field, label, count, MaxWorkingLabelRunes)
	}
	for _, r := range label {
		// A working label is one line of display text beside the indicator.
		// A newline or control character breaks the single-line row.
		if unicode.IsControl(r) {
			return fmt.Errorf("%s entry %q must not contain control characters", field, label)
		}
	}
	return nil
}

// sanitizeWorkingCustomLabels is the lenient load path: a hand-edited file
// with one bad label keeps the rest of the list instead of losing all of it,
// logging every drop.
func sanitizeWorkingCustomLabels(field string, labels []string) []string {
	if len(labels) == 0 {
		return nil
	}
	kept := make([]string, 0, len(labels))
	for _, raw := range labels {
		label := strings.TrimSpace(raw)
		if label == "" {
			continue
		}
		if err := validateWorkingLabel(field, label); err != nil {
			log.Printf("settings: dropping invalid %s entry: %v", field, err)
			continue
		}
		kept = append(kept, label)
	}
	return dedupeTrimmedLogged(field, kept, MaxWorkingCustomLabels)
}

// validateWorkingDisabledAnimations is the strict path for the animation
// exclusion list (the ids the user unchecked from the random pool).
// Exclusion lets newly dropped custom sprites and future built-in sprites
// join the pool automatically without a settings write.
func validateWorkingDisabledAnimations(field string, ids []string) ([]string, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	if len(ids) > MaxWorkingDisabledAnimations {
		return nil, fmt.Errorf("%s has %d entries, max is %d", field, len(ids), MaxWorkingDisabledAnimations)
	}
	for _, raw := range ids {
		if err := validateWorkingAnimationID(field, strings.TrimSpace(raw)); err != nil {
			return nil, err
		}
	}
	return dedupeTrimmed(ids, MaxWorkingDisabledAnimations), nil
}

func validateWorkingAnimationID(field, id string) error {
	if id == "" {
		return fmt.Errorf("%s contains an empty entry", field)
	}
	if !workingAnimationIDPattern.MatchString(id) {
		return fmt.Errorf(
			"%s entry %q is not a valid animation id (lowercase letters, digits and dashes, starting with a letter or digit, at most 64 characters)",
			field, id,
		)
	}
	return nil
}

// sanitizeWorkingDisabledAnimations drops malformed ids on load instead of
// failing the file, mirroring sanitizeDisabledTools.
func sanitizeWorkingDisabledAnimations(field string, ids []string) []string {
	if len(ids) == 0 {
		return nil
	}
	kept := make([]string, 0, len(ids))
	for _, raw := range ids {
		id := strings.TrimSpace(raw)
		if err := validateWorkingAnimationID(field, id); err != nil {
			log.Printf("settings: dropping invalid %s entry: %v", field, err)
			continue
		}
		kept = append(kept, id)
	}
	return dedupeTrimmedLogged(field, kept, MaxWorkingDisabledAnimations)
}

// validateWorkingCompactionAnimation is the strict path for the sprite
// pinned to auto-compaction. Three shapes are legal: "" (never chosen; the
// frontend resolves it to its default sprite), "none" (explicitly random),
// and an animation id.
func validateWorkingCompactionAnimation(field, value string) (string, error) {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return "", nil
	}
	if trimmed == WorkingCompactionAnimationNone {
		return trimmed, nil
	}
	if err := validateWorkingAnimationID(field, trimmed); err != nil {
		return "", err
	}
	return trimmed, nil
}

// sanitizeWorkingCompactionAnimation falls back to "" (never chosen) on load
// rather than rejecting the file, mirroring sanitizeOption.
func sanitizeWorkingCompactionAnimation(field, value string) string {
	sanitized, err := validateWorkingCompactionAnimation(field, value)
	if err == nil {
		return sanitized
	}
	log.Printf("settings: invalid %s %q, using the default: %v", field, value, err)
	return ""
}
