package main

import (
	"bytes"
	"fmt"
	"go/types"
	"reflect"
	"sort"
	"strings"
)

type tsImportRef struct {
	From  string // module path relative to frontend/src/lib/generated/eventContracts.ts
	Name  string // exported TS identifier in From
	Alias string // optional local alias (e.g. ServerStatus as MCPServerStatus)
}

func (r tsImportRef) localName() string {
	if r.Alias != "" {
		return r.Alias
	}
	return r.Name
}

func (r tsImportRef) importClause() string {
	if r.Alias != "" {
		return r.Name + " as " + r.Alias
	}
	return r.Name
}

// domainTypeRefs maps qualified Go named types to existing frontend domain
// types so event envelopes compose with the app's canonical models instead of
// generating competing structural copies.
var domainTypeRefs = map[string]tsImportRef{
	"agent-overflow/internal/store.Thread":                {From: "../types/models", Name: "Thread"},
	"agent-overflow/internal/store.Item":                  {From: "../types/models", Name: "Item"},
	"agent-overflow/internal/store.Project":               {From: "../types/models", Name: "Project"},
	"agent-overflow/internal/store.ThreadGroup":           {From: "../types/models", Name: "ThreadGroup"},
	"agent-overflow/internal/git.PRDetail":                {From: "../types/models", Name: "PRDetail"},
	"agent-overflow/internal/git.ReviewThread":            {From: "../types/models", Name: "ReviewThread"},
	"agent-overflow/internal/git.ReviewEvent":             {From: "../types/models", Name: "ReviewEvent"},
	"agent-overflow/internal/git.CIPipeline":              {From: "../types/models", Name: "CIPipeline"},
	"agent-overflow/internal/app.GitStatus":               {From: "../types/git", Name: "GitStatus"},
	"agent-overflow/internal/gitapp.Status":               {From: "../types/git", Name: "GitStatus"},
	"agent-overflow/internal/git.Status":                  {From: "../types/git", Name: "GitStatus"},
	"agent-overflow/internal/provider.RateLimitsSnapshot": {From: "../types/events", Name: "RateLimitsSnapshot"},
	"agent-overflow/internal/provider.SubagentProgressMeta": {
		From: "../types/events",
		Name: "SubagentProgress",
	},
	"agent-overflow/internal/triage.TodoStep":    {From: "../types/events", Name: "TodoStep"},
	"agent-overflow/internal/app.TerminalHandle": {From: "../types/terminal", Name: "TerminalHandle"},
	"agent-overflow/internal/app.TerminalChip":   {From: "../types/draft", Name: "TerminalChip"},
	"agent-overflow/internal/mcpstatus.ServerStatus": {
		From:  "../../../bindings/agent-overflow/internal/mcpstatus/models",
		Name:  "ServerStatus",
		Alias: "MCPServerStatus",
	},
	"agent-overflow/internal/provideraccountapp.LoginState": {
		From:  "../../../bindings/agent-overflow/internal/provideraccountapp/models",
		Name:  "LoginState",
		Alias: "ProviderLoginState",
	},
}

// preferredTSNames gives concise, collision-free TypeScript names to Go structs
// whose package-local names are overly generic or collide with DOM globals
// (e.g. Event, ErrorEvent, Status, Progress, Target).
var preferredTSNames = map[string]string{
	"agent-overflow/internal/activity.Status":                 "ActivityRecordingStatus",
	"agent-overflow/internal/attachedbackends.AttachOutcome":  "BackendAttachEvent",
	"agent-overflow/internal/attachedbackends.SetChange":      "BackendSetChangeEvent",
	"agent-overflow/internal/browser.CompanionEvent":          "BrowserCompanionEvent",
	"agent-overflow/internal/webview2host.Directive":          "BrowserHostDirective",
	"agent-overflow/internal/mcpapp.OAuthCompletedEvent":      "MCPOAuthCompletedEvent",
	"agent-overflow/internal/mcpstatus.ServerStatus":          "MCPServerStatus",
	"agent-overflow/internal/notify.Target":                   "NotificationTarget",
	"agent-overflow/internal/notify.Send":                     "NotificationSendEvent",
	"agent-overflow/internal/notify.SoundCue":                 "NotificationSoundEvent",
	"agent-overflow/internal/provideraccountapp.LoginState":   "ProviderLoginState",
	"agent-overflow/internal/providerupdate.Status":           "ProviderUpdateStatus",
	"agent-overflow/internal/providerupdate.Run":              "ProviderUpdateRun",
	"agent-overflow/internal/tasktail.Event":                  "BackgroundTaskOutputEvent",
	"agent-overflow/internal/trackerapp.BoardEvent":           "TrackerBoardEvent",
	"agent-overflow/internal/trackerapp.IssueEvent":           "TrackerIssueEvent",
	"agent-overflow/internal/trackerapp.TimeEntriesEvent":     "TrackerTimeEntriesEvent",
	"agent-overflow/internal/trackerapp.Scope":                "TrackerScope",
	"agent-overflow/internal/workflow/engine.EngineState":     "WorkflowEngineStateEvent",
	"agent-overflow/internal/workflow/engine.ErrorEvent":      "WorkflowErrorEvent",
	"agent-overflow/internal/workflow/engine.NotifyEvent":     "WorkflowGateNotifyEvent",
	"agent-overflow/internal/workflow/engine.PhaseEvent":      "WorkflowPhaseStateEvent",
	"agent-overflow/internal/workflow/engine.SoftStopEvent":   "WorkflowSoftStopEvent",
	"agent-overflow/internal/workflow/engine.Spend":           "WorkflowSpend",
	"agent-overflow/internal/selfupdate.InstallDirective":     "UpdaterInstallDirective",
	"github.com/wailsapp/wails/v3/pkg/updater.Release":        "UpdaterRelease",
	"github.com/wailsapp/wails/v3/pkg/updater.Artifact":       "UpdaterArtifact",
	"github.com/wailsapp/wails/v3/pkg/updater.Verification":   "UpdaterVerification",
	"github.com/wailsapp/wails/v3/pkg/updater.Progress":       "UpdaterProgress",
	"github.com/wailsapp/wails/v3/pkg/updater.ErrorInfo":      "UpdaterErrorInfo",
	"agent-overflow/internal/harness/control.Report":          "HarnessMockReport",
	"agent-overflow/internal/harness/control.SessionConfig":   "HarnessMockSessionConfig",
	"agent-overflow/internal/harness/control.InjectedItem":    "HarnessMockInjectedItem",
	"agent-overflow/internal/harness/control.SessionStartRun": "HarnessMockSessionStartRun",
	"agent-overflow/internal/harness.ReplayStatus":            "HarnessReplayStatus",
	"agent-overflow/internal/cilog.Section":                   "CILogSection",
	"agent-overflow/internal/procstat.Process":                "HarnessPerfProcess",
}

// channelTypeOverrides binds channels whose Go wire struct uses a flat Action
// or Phase string to their richer hand-authored TS union/enum type. Every
// override is verified against Go-marshaled wire fixtures in main_test.go.
var channelTypeOverrides = map[string]tsImportRef{
	"provider:item_event":          {From: "../types/events", Name: "ItemStreamEvent"},
	"provider:approval":            {From: "../types/events", Name: "ApprovalEvent"},
	"provider:user_input":          {From: "../types/events", Name: "UserInputEvent"},
	"provider:usage":               {From: "../types/events", Name: "UsageEvent"},
	"provider:status":              {From: "../types/events", Name: "ProviderStatusEvent"},
	"provider:account":             {From: "../types/events", Name: "ProviderAccountEvent"},
	"provider:session_account":     {From: "../types/events", Name: "ProviderSessionAccountEvent"},
	"provider:account_signin":      {From: "../types/events", Name: "ProviderAccountSignInEvent"},
	"provider:account_auto_switch": {From: "../types/events", Name: "ProviderAccountAutoSwitchEvent"},
	"provider:account_usage_error": {From: "../types/events", Name: "ProviderAccountUsageErrorEvent"},
	"provider:todo_update":         {From: "../types/events", Name: "TodoUpdateEvent"},
	"worktree:setup":               {From: "../types/events", Name: "WorktreeSetupEvent"},
	"shell:command":                {From: "../types/events", Name: "ShellCommandEvent"},
	"thread-group:updated":         {From: "../types/events", Name: "ThreadGroupUpdateEvent"},
	"session-import:progress":      {From: "../types/sessionImport", Name: "SessionImportProgressEvent"},
	"workflow:item-state":          {From: "../types/workflow", Name: "WorkflowItemStateEvent"},
	"user_message:reverted":        {From: "../types/messageRevert", Name: "UserMessageRevertedEvent"},
}

// wellKnownPrimitiveMarshaled lists named Go types that implement custom
// MarshalJSON / MarshalText with a known JSON primitive representation.
var wellKnownPrimitiveMarshaled = map[string]string{
	"time.Time":                                      "string",
	"encoding/json.RawMessage":                       "unknown",
	"encoding/json/jsontext.Value":                   "unknown",
	"github.com/wailsapp/wails/v3/pkg/updater.Stage": "string",
}

// customMarshaledTypes provides exact TS declarations for Go types with custom
// MarshalJSON/MarshalText whose wire shape is a structured union rather than a
// primitive. Every entry is verified against real Go json.Marshal output in
// main_test.go.
var customMarshaledTypes = map[string]struct {
	tsName string
	decl   string
}{
	"agent-overflow/internal/harness/forgefake.Invocation": {
		tsName: "HarnessForgeInvocation",
		decl: `export type HarnessForgeInvocation =
  | {
      seq: number;
      via: 'http';
      route?: string;
      unhandled?: boolean;
      at: string;
      forge: string;
      host: string;
      method: string;
      path: string;
      operation?: string;
      variables?: unknown;
      body?: unknown;
      status: number;
      detail?: string;
    }
  | {
      seq: number;
      via: 'cli';
      route?: string;
      unhandled?: boolean;
      at: string;
      cli: string;
      args: string[] | null;
      cwd: string;
      stdin?: string;
      exitCode: number;
      stderr?: string;
      stdoutBytes: number;
    };`,
	},
}

type tsEmitter struct {
	imports     map[string]map[string]bool // from -> set of names
	namedDecls  map[string]string          // tsName -> interface body
	goToTSName  map[string]string          // qualified Go name -> chosen tsName
	usedTSNames map[string]string          // tsName -> qualified Go name
	visiting    map[string]bool
}

func newTSEmitter() *tsEmitter {
	return &tsEmitter{
		imports:     map[string]map[string]bool{},
		namedDecls:  map[string]string{},
		goToTSName:  map[string]string{},
		usedTSNames: map[string]string{},
		visiting:    map[string]bool{},
	}
}

func (e *tsEmitter) useImport(ref tsImportRef) string {
	if e.imports[ref.From] == nil {
		e.imports[ref.From] = map[string]bool{}
	}
	e.imports[ref.From][ref.importClause()] = true
	return ref.localName()
}

func renderTSContracts(
	channels []channelDecl,
	policies map[string]policyFlags,
	bindings map[string]bindingDecl,
) ([]byte, error) {
	em := newTSEmitter()
	payloadExprs := make(map[string]string, len(channels))

	knownWire := make(map[string]bool, len(channels))
	for _, ch := range channels {
		knownWire[ch.WireName] = true
	}
	for ch := range channelTypeOverrides {
		if !knownWire[ch] {
			return nil, fmt.Errorf("channelTypeOverrides names unknown channel %q", ch)
		}
	}

	var errs []string
	for _, ch := range channels {
		b := bindings[ch.WireName]
		switch b.Kind {
		case tokenSignal:
			payloadExprs[ch.WireName] = "null"
		case tokenEmptySignal:
			payloadExprs[ch.WireName] = "Record<string, never>"
		case tokenTyped:
			if override, ok := channelTypeOverrides[ch.WireName]; ok {
				payloadExprs[ch.WireName] = em.useImport(override)
				continue
			}
			tsType, err := em.typeExpr(b.PayloadType, true)
			if err != nil {
				errs = append(errs, fmt.Sprintf("channel %q (%s): %v", ch.WireName, b.PayloadType, err))
				continue
			}
			payloadExprs[ch.WireName] = tsType
		}
	}
	if len(errs) > 0 {
		return nil, fmt.Errorf("%s", strings.Join(errs, "\n"))
	}

	var entityFiltered []string
	var nullablePayloadChannels []string
	for _, ch := range channels {
		if policies[ch.WireName].EntityFiltered {
			entityFiltered = append(entityFiltered, ch.WireName)
		}
		if payloadCanBeNull(bindings[ch.WireName]) {
			nullablePayloadChannels = append(nullablePayloadChannels, ch.WireName)
		}
	}
	sort.Strings(entityFiltered)
	sort.Strings(nullablePayloadChannels)

	var buf bytes.Buffer
	buf.WriteString("// Code generated by internal/eventgen. DO NOT EDIT.\n")
	buf.WriteString("// Run \"make eventgen\" to regenerate.\n\n")

	// Sorted type-only imports.
	fromPaths := make([]string, 0, len(em.imports))
	for from := range em.imports {
		fromPaths = append(fromPaths, from)
	}
	sort.Strings(fromPaths)
	for _, from := range fromPaths {
		names := make([]string, 0, len(em.imports[from]))
		for name := range em.imports[from] {
			names = append(names, name)
		}
		sort.Strings(names)
		fmt.Fprintf(&buf, "import type { %s } from '%s';\n", strings.Join(names, ", "), from)
	}
	if len(fromPaths) > 0 {
		buf.WriteByte('\n')
	}

	// Generated payload interfaces (sorted by TS name).
	declNames := make([]string, 0, len(em.namedDecls))
	for name := range em.namedDecls {
		declNames = append(declNames, name)
	}
	sort.Strings(declNames)
	for _, name := range declNames {
		buf.WriteString(em.namedDecls[name])
		buf.WriteString("\n\n")
	}

	// Authoritative wire channel list & EventChannel union.
	buf.WriteString("export const EVENT_CHANNELS = [\n")
	for _, ch := range channels {
		fmt.Fprintf(&buf, "  '%s',\n", ch.WireName)
	}
	buf.WriteString("] as const;\n\n")
	buf.WriteString("export type EventChannel = (typeof EVENT_CHANNELS)[number];\n\n")
	buf.WriteString("const knownEventChannels: ReadonlySet<string> = new Set(EVENT_CHANNELS);\n\n")
	buf.WriteString("export function isKnownEventChannel(channel: string): channel is EventChannel {\n")
	buf.WriteString("  return knownEventChannels.has(channel);\n")
	buf.WriteString("}\n\n")

	// EntityFiltered channel list derived from internal/transport/event_channels.go.
	buf.WriteString("export const ENTITY_FILTERED_CHANNELS: readonly EventChannel[] = [\n")
	for _, name := range entityFiltered {
		fmt.Fprintf(&buf, "  '%s',\n", name)
	}
	buf.WriteString("];\n\n")

	// Channels whose legitimate wire payload may encode JSON null (Signal,
	// pointer, slice, or map payloads). Used by wsClient to dispatch
	// piggybacked gap frames carrying an explicit null payload while ignoring
	// omitted-data standalone gap markers and legacy non-nullable null markers.
	buf.WriteString("const nullablePayloadEventChannels: ReadonlySet<string> = new Set([\n")
	for _, name := range nullablePayloadChannels {
		fmt.Fprintf(&buf, "  '%s',\n", name)
	}
	buf.WriteString("]);\n\n")
	buf.WriteString("export function isNullablePayloadEventChannel(channel: string): boolean {\n")
	buf.WriteString("  return nullablePayloadEventChannels.has(channel);\n")
	buf.WriteString("}\n\n")

	// EventPayloadMap.
	buf.WriteString("export interface EventPayloadMap {\n")
	for _, ch := range channels {
		fmt.Fprintf(&buf, "  '%s': %s;\n", ch.WireName, payloadExprs[ch.WireName])
	}
	buf.WriteString("}\n")

	return buf.Bytes(), nil
}

func qualifiedName(named *types.Named) string {
	obj := named.Obj()
	if obj.Pkg() == nil {
		return obj.Name()
	}
	return obj.Pkg().Path() + "." + obj.Name()
}

func (e *tsEmitter) typeExpr(t types.Type, nullableContainer bool) (string, error) {
	t = types.Unalias(t)
	switch ty := t.(type) {
	case *types.Named:
		qname := qualifiedName(ty)
		if ref, ok := domainTypeRefs[qname]; ok {
			return e.useImport(ref), nil
		}
		if prim, ok := wellKnownPrimitiveMarshaled[qname]; ok {
			return prim, nil
		}
		if custom, ok := customMarshaledTypes[qname]; ok {
			e.namedDecls[custom.tsName] = custom.decl
			return custom.tsName, nil
		}
		if hasCustomJSONMarshaler(ty) {
			return "", fmt.Errorf("type %s implements custom MarshalJSON/MarshalText without an explicit mapping in eventgen", qname)
		}
		switch u := ty.Underlying().(type) {
		case *types.Struct:
			return e.emitNamedStruct(ty, u)
		case *types.Basic:
			return basicToTS(u)
		case *types.Slice:
			if isByteSlice(u) {
				if nullableContainer {
					return "string | null", nil
				}
				return "string", nil
			}
			elem, err := e.typeExpr(u.Elem(), true)
			if err != nil {
				return "", err
			}
			return sliceExpr(elem, nullableContainer), nil
		case *types.Map:
			return e.mapExpr(u, nullableContainer)
		default:
			return "", fmt.Errorf("unsupported named underlying type %s (%T)", qname, u)
		}

	case *types.Pointer:
		inner, err := e.typeExpr(ty.Elem(), true)
		if err != nil {
			return "", err
		}
		if strings.HasSuffix(inner, " | null") {
			return inner, nil
		}
		return inner + " | null", nil

	case *types.Basic:
		return basicToTS(ty)

	case *types.Slice:
		if isByteSlice(ty) {
			if nullableContainer {
				return "string | null", nil
			}
			return "string", nil
		}
		elem, err := e.typeExpr(ty.Elem(), true)
		if err != nil {
			return "", err
		}
		return sliceExpr(elem, nullableContainer), nil

	case *types.Array:
		// In Go encoding/json, fixed-size [N]byte marshals as a JSON array of
		// numbers, NOT a base64 string (only []byte slices marshal as strings).
		elem, err := e.typeExpr(ty.Elem(), true)
		if err != nil {
			return "", err
		}
		return sliceExpr(elem, false), nil

	case *types.Map:
		return e.mapExpr(ty, nullableContainer)

	case *types.Struct:
		return e.inlineStruct(ty)

	case *types.Interface:
		if ty.NumMethods() == 0 {
			return "unknown", nil
		}
		return "", fmt.Errorf("unsupported non-empty interface type %s", ty)

	default:
		return "", fmt.Errorf("unsupported Go type %s (%T)", t, t)
	}
}

func basicToTS(b *types.Basic) (string, error) {
	info := b.Info()
	switch {
	case info&types.IsBoolean != 0:
		return "boolean", nil
	case info&types.IsString != 0:
		return "string", nil
	case info&(types.IsInteger|types.IsFloat) != 0:
		return "number", nil
	default:
		return "", fmt.Errorf("unsupported basic type %s", b)
	}
}

func isByteSlice(s *types.Slice) bool {
	return isByteElem(s.Elem())
}

func isByteElem(elem types.Type) bool {
	b, ok := types.Unalias(elem).(*types.Basic)
	return ok && b.Kind() == types.Byte
}

func sliceExpr(elem string, nullable bool) string {
	base := elem + "[]"
	if strings.ContainsAny(elem, " |&") {
		base = "(" + elem + ")[]"
	}
	if nullable {
		return base + " | null"
	}
	return base
}

func (e *tsEmitter) mapExpr(m *types.Map, nullable bool) (string, error) {
	key, ok := types.Unalias(m.Key()).Underlying().(*types.Basic)
	if !ok || key.Info()&types.IsString == 0 {
		return "", fmt.Errorf("unsupported non-string map key type %s", m.Key())
	}
	val, err := e.typeExpr(m.Elem(), true)
	if err != nil {
		return "", err
	}
	base := fmt.Sprintf("Record<string, %s>", val)
	if nullable {
		return base + " | null", nil
	}
	return base, nil
}

func (e *tsEmitter) chooseTSName(named *types.Named) string {
	qname := qualifiedName(named)
	if existing, ok := e.goToTSName[qname]; ok {
		return existing
	}
	if preferred, ok := preferredTSNames[qname]; ok {
		e.goToTSName[qname] = preferred
		e.usedTSNames[preferred] = qname
		return preferred
	}
	base := named.Obj().Name()
	// Capitalize unexported Go struct names (e.g. keepAwakeDirective -> KeepAwakeDirective).
	if len(base) > 0 && base[0] >= 'a' && base[0] <= 'z' {
		base = strings.ToUpper(base[:1]) + base[1:]
	}
	candidate := base
	if prev, conflict := e.usedTSNames[candidate]; conflict && prev != qname {
		pkgBase := named.Obj().Pkg().Name()
		pkgPrefix := strings.ToUpper(pkgBase[:1]) + pkgBase[1:]
		candidate = pkgPrefix + base
	}
	e.goToTSName[qname] = candidate
	e.usedTSNames[candidate] = qname
	return candidate
}

func (e *tsEmitter) emitNamedStruct(named *types.Named, st *types.Struct) (string, error) {
	qname := qualifiedName(named)
	tsName := e.chooseTSName(named)
	if _, done := e.namedDecls[tsName]; done || e.visiting[qname] {
		return tsName, nil
	}
	e.visiting[qname] = true
	defer delete(e.visiting, qname)

	fields, err := e.collectStructFields(st)
	if err != nil {
		return "", fmt.Errorf("struct %s: %w", qname, err)
	}

	var buf bytes.Buffer
	fmt.Fprintf(&buf, "export interface %s {\n", tsName)
	for _, f := range fields {
		opt := ""
		if f.optional {
			opt = "?"
		}
		fmt.Fprintf(&buf, "  %s%s: %s;\n", formatTSProp(f.jsonName), opt, f.tsType)
	}
	buf.WriteString("}")
	e.namedDecls[tsName] = buf.String()
	return tsName, nil
}

func (e *tsEmitter) inlineStruct(st *types.Struct) (string, error) {
	fields, err := e.collectStructFields(st)
	if err != nil {
		return "", err
	}
	if len(fields) == 0 {
		return "Record<string, never>", nil
	}
	parts := make([]string, 0, len(fields))
	for _, f := range fields {
		opt := ""
		if f.optional {
			opt = "?"
		}
		parts = append(parts, fmt.Sprintf("%s%s: %s", formatTSProp(f.jsonName), opt, f.tsType))
	}
	return "{ " + strings.Join(parts, "; ") + " }", nil
}

type tsField struct {
	jsonName string
	tsType   string
	optional bool
}

func (e *tsEmitter) collectStructFields(st *types.Struct) ([]tsField, error) {
	// Follow Go encoding/json flattening: direct fields shadow embedded fields.
	var direct []tsField
	directNames := map[string]bool{}
	var embedded []*types.Struct

	for i := range st.NumFields() {
		f := st.Field(i)
		if !f.Exported() && !f.Anonymous() {
			continue
		}
		tag := reflect.StructTag(st.Tag(i)).Get("json")
		if tag == "-" {
			continue
		}
		name, opts := parseJSONTag(tag)
		if f.Anonymous() && name == "" {
			ft := types.Unalias(f.Type())
			if ptr, ok := ft.(*types.Pointer); ok {
				ft = types.Unalias(ptr.Elem())
			}
			if est, ok := ft.Underlying().(*types.Struct); ok {
				embedded = append(embedded, est)
				continue
			}
		}
		if !f.Exported() {
			continue
		}
		if name == "" {
			name = f.Name()
		}
		tsType, err := e.fieldTypeExpr(f.Type(), opts)
		if err != nil {
			return nil, fmt.Errorf("field %s: %w", f.Name(), err)
		}
		directNames[name] = true
		direct = append(direct, tsField{
			jsonName: name,
			tsType:   tsType,
			optional: opts.omitEmpty,
		})
	}

	var out []tsField
	for _, est := range embedded {
		sub, err := e.collectStructFields(est)
		if err != nil {
			return nil, err
		}
		for _, sf := range sub {
			if !directNames[sf.jsonName] {
				out = append(out, sf)
			}
		}
	}
	out = append(out, direct...)
	return out, nil
}

type jsonTagOpts struct {
	omitEmpty bool
	asString  bool
}

func payloadCanBeNull(b bindingDecl) bool {
	if b.Kind == tokenSignal {
		return true
	}
	if b.Kind != tokenTyped || b.PayloadType == nil {
		return false
	}
	switch types.Unalias(b.PayloadType).Underlying().(type) {
	case *types.Pointer, *types.Slice, *types.Map, *types.Interface:
		return true
	default:
		return false
	}
}

func parseJSONTag(tag string) (string, jsonTagOpts) {
	if tag == "" {
		return "", jsonTagOpts{}
	}
	parts := strings.Split(tag, ",")
	var opts jsonTagOpts
	for _, p := range parts[1:] {
		switch p {
		case "omitempty", "omitzero":
			opts.omitEmpty = true
		case "string":
			opts.asString = true
		}
	}
	return parts[0], opts
}

func (e *tsEmitter) fieldTypeExpr(t types.Type, opts jsonTagOpts) (string, error) {
	if opts.asString {
		return "string", nil
	}
	t = types.Unalias(t)
	if ptr, ok := t.(*types.Pointer); ok {
		inner, err := e.typeExpr(ptr.Elem(), true)
		if err != nil {
			return "", err
		}
		if strings.HasSuffix(inner, " | null") {
			return inner, nil
		}
		return inner + " | null", nil
	}
	// Go encoding/json marshals nil slices and maps as JSON null whenever
	// omitempty is absent, and omits them when omitempty is present.
	return e.typeExpr(t, !opts.omitEmpty)
}

func formatTSProp(name string) string {
	if isSimpleIdent(name) {
		return name
	}
	return fmt.Sprintf("'%s'", name)
}

func isIdentStart(r rune) bool {
	return (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || r == '_' || r == '$'
}

func isIdentPart(r rune) bool {
	return isIdentStart(r) || (r >= '0' && r <= '9')
}

func isSimpleIdent(s string) bool {
	if s == "" {
		return false
	}
	for i, r := range s {
		if i == 0 && !isIdentStart(r) {
			return false
		}
		if i > 0 && !isIdentPart(r) {
			return false
		}
	}
	return true
}

func hasCustomJSONMarshaler(named *types.Named) bool {
	// Check both value and pointer method sets for MarshalJSON() ([]byte, error)
	// or MarshalText() ([]byte, error).
	for _, t := range []types.Type{named, types.NewPointer(named)} {
		mset := types.NewMethodSet(t)
		for _, methodName := range []string{"MarshalJSON", "MarshalText"} {
			sel := mset.Lookup(nil, methodName)
			if sel == nil {
				continue
			}
			sig, ok := sel.Type().(*types.Signature)
			if !ok || sig.Params().Len() != 0 || sig.Results().Len() != 2 {
				continue
			}
			return true
		}
	}
	return false
}
