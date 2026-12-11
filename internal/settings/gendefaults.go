package settings

//go:generate go run ./gendefaults

import (
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
)

// The frontend used to hand-mirror DefaultSettings in three places, kept
// in sync only by comments. This file is the one source: it reflects the
// Settings struct's json tags, reads each field's value out of
// DefaultSettings, and writes the TypeScript literal the frontend
// imports. Regenerate with `go generate ./internal/settings`;
// TestFrontendDefaultsSourceIsCheckedIn fails if you forget.
//
// Zero values are materialized EXPLICITLY (`omitempty` is ignored here):
// Go drops them on the wire, and the frontend's merge is what puts them
// back, so a key missing from the generated object would leave the store
// holding undefined for a field the backend considers set.

// FrontendDefaultsRelPath is where the generated module lives, relative
// to this package's directory.
const FrontendDefaultsRelPath = "../../frontend/src/lib/generated/settingsDefaults.ts"

// FrontendDefaultsRegenCommand is what a failing check tells you to run.
const FrontendDefaultsRegenCommand = "go generate ./internal/settings"

// frontendDefaultsDenied lists the json field names that are NOT emitted,
// each with the reason it stays out. The generator emits every field this
// list does not name, so a new setting is emitted unless it is added here.
// TestFrontendDefaultsDenyListIsTotal checks that every entry names a real
// Settings json field.
//
// Two different reasons live in this list, and the difference matters:
// a field that has no TypeScript counterpart at all, and a field the TS
// Settings type declares OPTIONAL and the frontend deliberately leaves
// undefined. Materializing the second kind would change merge semantics
// for every consumer that tests presence, so it is not a free win.
var frontendDefaultsDenied = map[string]string{
	// No TypeScript counterpart: on-disk shape versioning, owned by Go.
	"$schemaVersion": "on-disk schema version; never a user preference",
	// No TypeScript counterpart: written from window move/resize events.
	"window": "desktop window placement, owned by Go, absent from the TS Settings type",
	// No TypeScript counterpart.
	"editor": "open-in-editor preference, absent from the TS Settings type",

	// Optional in the TS Settings type and deliberately left undefined by
	// the frontend: each treats absence as "the provider decides", so a
	// materialized zero value would be a different answer than no answer.
	"claudePromptOverrides":       "optional; absent means no override, not an empty override list",
	"codexPromptOverrides":        "optional; absent means no override, not an empty override list",
	"agyPromptOverrides":          "optional; absent means no override, not an empty override list",
	"claudeDisabledTools":         "optional; absent means the provider's own tool set",
	"codexDisabledTools":          "optional; absent means the provider's own tool set",
	"claudeTodoRemindersDisabled": "optional; absent means the CLI's own nudge behavior",
	"claudeOutputStyle":           "optional Claude session axis; empty means 'say nothing'",
	"claudeCrossSession":          "optional Claude session axis; empty means 'say nothing'",
	"claudeSubagentLimits":        "optional Claude session axis; empty means 'say nothing'",
	"claudeToolMemoryLimit":       "optional Claude session axis; empty means 'say nothing'",
	"claudeThinking":              "optional Claude session axis; empty means 'Claude Code decides'",
}

// FrontendDefaultsSource renders the generated TypeScript module.
func FrontendDefaultsSource() string {
	var b strings.Builder
	b.WriteString("// Generated from internal/settings.DefaultSettings by internal/settings/gendefaults.\n")
	b.WriteString("// Do not edit; regenerate with `" + FrontendDefaultsRegenCommand + "`.\n")
	b.WriteString("//\n")
	b.WriteString("// Zero values are materialized explicitly: Go's `omitempty` drops them on\n")
	b.WriteString("// the wire, and mergeSettingsWithDefaults fills them back in from here.\n")
	b.WriteString("// Fields the TS Settings type leaves optional and the frontend deliberately\n")
	b.WriteString("// leaves undefined are on the generator's deny-list, not missing by accident.\n\n")
	b.WriteString("import type { Settings } from '../types/settings';\n\n")
	b.WriteString("export const SETTINGS_DEFAULTS = ")
	// A computer's starting roster is its own, read through the app's
	// AgentRosterSeeds, and the settings answer of every release with a
	// roster names it, so the frontend holds no copy of the seeds.
	shipped := DefaultSettings
	shipped.AgentProfiles, shipped.AgentNotes = nil, nil
	b.WriteString(emitStruct(reflect.ValueOf(shipped), "", frontendDefaultsDenied))
	b.WriteString(" satisfies Settings;\n")
	b.WriteString("\n// Frontend-owned preferences. Backend persistence remains a migration/notification mirror.\n")
	b.WriteString("export const FRONTEND_SETTINGS_KEYS = [\n")
	var keys []string
	for key, tier := range tierByKey {
		if tier == TierDevice || key == "confirmArchive" || key == "confirmDelete" || key == "autoPinNewThreads" || key == "projectSortMode" || key == "defaultThreadEnvMode" || key == "claudeHiddenModels" || key == "codexHiddenModels" || key == "agyHiddenModels" {
			keys = append(keys, key)
		}
	}
	sort.Strings(keys)
	for _, key := range keys {
		b.WriteString("  " + strconv.Quote(key) + ",\n")
	}
	b.WriteString("] as const satisfies readonly (keyof Settings)[];\n")
	b.WriteString("\n// Keys mirrored to each connection's device-scoped backend bucket.\n")
	b.WriteString("export const FRONTEND_DEVICE_SETTINGS_KEYS = [\n")
	for _, key := range keys {
		if tierByKey[key] == TierDevice {
			b.WriteString("  " + strconv.Quote(key) + ",\n")
		}
	}
	b.WriteString("] as const satisfies readonly (keyof Settings)[];\n")
	b.WriteString("\n// Keys a settings answer leaves out while empty (`omitempty`). Every other key is in\n")
	b.WriteString("// every answer of this build, so an answer without one is from a release without it.\n")
	b.WriteString("export const SETTINGS_KEYS_OMITTED_WHEN_EMPTY = [\n")
	for _, key := range omittedWhenEmptyKeys() {
		b.WriteString("  " + strconv.Quote(key) + ",\n")
	}
	b.WriteString("] as const;\n")
	families, _ := json.Marshal(textGenerationDefaultFamilies)
	b.WriteString("\n// The model family text generation runs the newest listed model of when\n")
	b.WriteString("// textGenerationModel is blank, per provider (settings.TextGenerationDefaultFamily).\n")
	fmt.Fprintf(&b, "export const TEXT_GENERATION_DEFAULT_FAMILIES: Readonly<Record<string, string>> = %s;\n", families)

	emitFrontendConstraints(&b)
	return b.String()
}

// emitStruct renders a struct value as a TS object literal. deny is
// consulted at the top level only; nested shapes emit whole.
func emitStruct(v reflect.Value, indent string, deny map[string]string) string {
	t := v.Type()
	inner := indent + "  "
	var b strings.Builder
	b.WriteString("{\n")
	for i := 0; i < t.NumField(); i++ {
		name := jsonFieldName(t.Field(i))
		if name == "" {
			continue
		}
		if _, skip := deny[name]; skip {
			continue
		}
		b.WriteString(inner)
		b.WriteString(tsKey(name))
		b.WriteString(": ")
		b.WriteString(emitValue(v.Field(i), inner))
		b.WriteString(",\n")
	}
	b.WriteString(indent)
	b.WriteString("}")
	return b.String()
}

func emitValue(v reflect.Value, indent string) string {
	switch v.Kind() {
	case reflect.Bool:
		return strconv.FormatBool(v.Bool())
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return strconv.FormatInt(v.Int(), 10)
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return strconv.FormatUint(v.Uint(), 10)
	case reflect.Float32, reflect.Float64:
		return strconv.FormatFloat(v.Float(), 'g', -1, 64)
	case reflect.String:
		return tsString(v.String())
	case reflect.Slice, reflect.Array:
		// A nil slice emits [], not null: the frontend's merge treats the
		// absent list as empty and every consumer indexes into it.
		if v.Len() == 0 {
			return "[]"
		}
		inner := indent + "  "
		var b strings.Builder
		b.WriteString("[\n")
		for i := 0; i < v.Len(); i++ {
			b.WriteString(inner)
			b.WriteString(emitValue(v.Index(i), inner))
			b.WriteString(",\n")
		}
		b.WriteString(indent)
		b.WriteString("]")
		return b.String()
	case reflect.Struct:
		return emitStruct(v, indent, nil)
	case reflect.Pointer, reflect.Interface:
		if v.IsNil() {
			return "null"
		}
		return emitValue(v.Elem(), indent)
	default:
		panic(fmt.Sprintf("settings: gendefaults cannot emit %s", v.Kind()))
	}
}

// omittedWhenEmptyKeys are the Settings json names tagged omitempty, sorted.
func omittedWhenEmptyKeys() []string {
	t := reflect.TypeFor[Settings]()
	var keys []string
	for i := 0; i < t.NumField(); i++ {
		name := jsonFieldName(t.Field(i))
		if name == "" {
			continue
		}
		if _, options, _ := strings.Cut(t.Field(i).Tag.Get("json"), ","); slices.Contains(strings.Split(options, ","), "omitempty") {
			keys = append(keys, name)
		}
	}
	sort.Strings(keys)
	return keys
}

// jsonFieldName is the same tag walk knownSettingsFieldNames does.
func jsonFieldName(f reflect.StructField) string {
	tag := f.Tag.Get("json")
	if tag == "" || tag == "-" {
		return ""
	}
	if idx := strings.Index(tag, ","); idx >= 0 {
		tag = tag[:idx]
	}
	return tag
}

func tsKey(name string) string {
	if isTSIdentifier(name) {
		return name
	}
	return tsString(name)
}

func isTSIdentifier(name string) bool {
	if name == "" {
		return false
	}
	for i, r := range name {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r == '_', r == '$':
		case i > 0 && r >= '0' && r <= '9':
		default:
			return false
		}
	}
	return true
}

// tsString renders a Go string as a TS string literal. json.Marshal's
// escaping is a subset of what TS accepts, so its output is a valid
// literal AND keeps union-typed fields (timestampFormat, paneDensity)
// type-checking against their string literal types.
func tsString(s string) string {
	b, err := json.Marshal(s)
	if err != nil {
		panic("settings: gendefaults cannot quote string: " + err.Error())
	}
	return string(b)
}

// Export the existing validator tables so offline preferences obey the same
// rules as their server mirror. New options change in one place.
func emitFrontendConstraints(b *strings.Builder) {
	options := map[string]map[string]struct{}{
		"timestampFormat": allowedTimestampFormats, "sansFont": allowedFonts,
		"monoFont": allowedFonts, "defaultThreadEnvMode": allowedThreadEnvModes,
		"paneDensity": allowedPaneDensities, "activityRunLiveDefault": allowedActivityRunLiveDefaults,
		"composerMeterStyle": allowedComposerMeterStyles, "composerMeterLabel": allowedComposerMeterLabels,
		"notifyQuietWhen": allowedNotifyQuietWhen, "projectSortMode": allowedProjectSortModes,
		"usagePeriod":               allowedUsagePeriods,
		"accountAutoSwitchStrategy": allowedAccountAutoSwitchStrategies,
		"claudeOwnMemoryOff":        allowedOwnMemoryOff,
		"codexOwnMemoryOff":         allowedOwnMemoryOff,
	}
	b.WriteString("\nexport const FRONTEND_SETTING_OPTIONS: Partial<Record<keyof Settings, readonly string[]>> = {\n")
	keys := make([]string, 0, len(options))
	for key := range options {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		values := make([]string, 0, len(options[key]))
		for value := range options[key] {
			values = append(values, value)
		}
		sort.Strings(values)
		encoded, _ := json.Marshal(values)
		fmt.Fprintf(b, "  %s: %s,\n", strconv.Quote(key), encoded)
	}
	b.WriteString("};\n")
	// The cue keys are PATTERNS, not options: a legal value may name a file
	// the user added to <configDir>/sounds minutes ago, which no generated
	// list could enumerate. The regular-expression source is Go's
	// (settings.NotifyCuePatternSource), so the frontend validates against
	// the same rule the backend enforces rather than a hand-kept copy.
	b.WriteString("\nexport const FRONTEND_SETTING_PATTERNS: Partial<Record<keyof Settings, string>> = {\n")
	for _, key := range notifyCueKeys {
		fmt.Fprintf(b, "  %s: %s,\n", strconv.Quote(key), tsString(NotifyCuePatternSource))
	}
	b.WriteString("};\n")
	b.WriteString("\nexport const FRONTEND_SETTING_RANGES: Partial<Record<keyof Settings, readonly [number, number]>> = {\n")
	fmt.Fprintf(b, "  fontSize: [%d, %d],\n", MinFontSize, MaxFontSize)
	fmt.Fprintf(b, "  activityRunWindowRows: [%d, %d],\n", MinActivityRunWindowRows, MaxActivityRunWindowRows)
	fmt.Fprintf(b, "  claudeMaxCommandTimeoutHours: [%d, %d],\n",
		MinClaudeMaxCommandTimeoutHours, MaxClaudeMaxCommandTimeoutHours)
	fmt.Fprintf(b, "  accountAutoSwitchThreshold: [%d, %d],\n",
		MinAccountAutoSwitchThreshold, MaxAccountAutoSwitchThreshold)
	fmt.Fprintf(b, "  accountAutoSwitchWeeklyThreshold: [%d, %d],\n",
		MinAccountAutoSwitchThreshold, MaxAccountAutoSwitchThreshold)
	fmt.Fprintf(b, "  subThreadLevels: [%d, %d],\n", MinSubThreadLevels, MaxSubThreadLevels)
	b.WriteString("};\n")
}
