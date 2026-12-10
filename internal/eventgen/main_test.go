package main

import (
	"bytes"
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"agent-overflow/internal/app"
	"agent-overflow/internal/eventchan"
	"agent-overflow/internal/mcpapp"
	"agent-overflow/internal/provider"
	"agent-overflow/internal/testutil/providerpath"
	"agent-overflow/internal/testutil/reporoot"
	"agent-overflow/internal/workflow/engine"
)

func TestMain(m *testing.M) { os.Exit(providerpath.Run(m)) }

// TestEventGen_InSync runs generate() in-process and asserts both generated
// files match the committed copies byte for byte.
func TestEventGen_InSync(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("eventgen integrity test runs on POSIX CI")
	}
	repoRoot := reporoot.Dir(t)
	reporoot.ObserveGoSources(t)

	res, err := generate(repoRoot)
	if err != nil {
		t.Fatalf("generate: %v", err)
	}

	gotGo, err := os.ReadFile(filepath.Join(repoRoot, "internal/eventchan/all_gen.go"))
	if err != nil {
		t.Fatalf("read committed all_gen.go: %v", err)
	}
	if !bytes.Equal(res.GoSource, gotGo) {
		t.Fatalf("internal/eventchan/all_gen.go is out of sync.\nRun `make eventgen` and commit the result.")
	}

	gotTS, err := os.ReadFile(filepath.Join(repoRoot, "frontend/src/lib/generated/eventContracts.ts"))
	if err != nil {
		t.Fatalf("read committed eventContracts.ts: %v", err)
	}
	if !bytes.Equal(res.TSSource, gotTS) {
		t.Fatalf("frontend/src/lib/generated/eventContracts.ts is out of sync.\nRun `make eventgen` and commit the result.")
	}
}

func TestValidateBindingsRejectsUntypedAndMissingInterfaces(t *testing.T) {
	t.Parallel()
	channels := []channelDecl{{ConstName: "Foo", WireName: "foo:bar"}}
	entityOnly := map[string]policyFlags{"foo:bar": {EntityFiltered: true}}
	entityAndScope := map[string]policyFlags{"foo:bar": {EntityFiltered: true, TranscriptScopeFiltered: true}}
	ifaces := scopeInterfaces{
		threadIDProvider: types.NewInterfaceType([]*types.Func{
			types.NewFunc(0, nil, "EventThreadID", types.NewSignatureType(nil, nil, nil, nil,
				types.NewTuple(types.NewVar(0, nil, "", types.Typ[types.String])), false)),
		}, nil).Complete(),
		scopeRootProvider: types.NewInterfaceType([]*types.Func{
			types.NewFunc(0, nil, "EventScopeRootID", types.NewSignatureType(nil, nil, nil, nil,
				types.NewTuple(types.NewVar(0, nil, "", types.Typ[types.String])), false)),
		}, nil).Complete(),
	}

	anyIface := types.NewInterfaceType(nil, nil).Complete()
	pkg := types.NewPackage("example.com/p", "p")
	ptrOnlyNamed := types.NewNamed(types.NewTypeName(0, pkg, "PtrOnly", nil), types.NewStruct(nil, nil), nil)
	ptrRecv := types.NewVar(0, pkg, "p", types.NewPointer(ptrOnlyNamed))
	ptrOnlyNamed.AddMethod(types.NewFunc(0, pkg, "EventThreadID", types.NewSignatureType(
		ptrRecv, nil, nil, nil,
		types.NewTuple(types.NewVar(0, nil, "", types.Typ[types.String])), false,
	)))

	cases := []struct {
		name     string
		policies map[string]policyFlags
		bindings map[string]bindingDecl
		wantSub  string
	}{
		{
			name:     "missing binding",
			policies: entityOnly,
			bindings: map[string]bindingDecl{},
			wantSub:  "has no eventchan.Typed/Signal/EmptySignal declaration",
		},
		{
			name:     "Typed[any]",
			policies: entityOnly,
			bindings: map[string]bindingDecl{
				"foo:bar": {WireName: "foo:bar", Kind: tokenTyped, PayloadType: anyIface, DeclPos: "test.go:1"},
			},
			wantSub: "untyped payload",
		},
		{
			name:     "raw map[string]any",
			policies: entityOnly,
			bindings: map[string]bindingDecl{
				"foo:bar": {WireName: "foo:bar", Kind: tokenTyped, PayloadType: types.NewMap(types.Typ[types.String], anyIface), DeclPos: "test.go:2"},
			},
			wantSub: "untyped payload",
		},
		{
			name:     "struct missing EventThreadID",
			policies: entityOnly,
			bindings: map[string]bindingDecl{
				"foo:bar": {WireName: "foo:bar", Kind: tokenTyped, PayloadType: types.NewStruct(nil, nil), DeclPos: "test.go:3"},
			},
			wantSub: "ThreadIDProvider",
		},
		{
			// Typed[P].With(p) boxes value P rather than *P, so pointer-receiver
			// EventThreadID must fail for value P and succeed for *P.
			name:     "pointer-receiver EventThreadID on value payload",
			policies: entityOnly,
			bindings: map[string]bindingDecl{
				"foo:bar": {WireName: "foo:bar", Kind: tokenTyped, PayloadType: ptrOnlyNamed, DeclPos: "test.go:4"},
			},
			wantSub: "ThreadIDProvider",
		},
		{
			name:     "pointer-receiver EventThreadID on pointer payload",
			policies: entityOnly,
			bindings: map[string]bindingDecl{
				"foo:bar": {WireName: "foo:bar", Kind: tokenTyped, PayloadType: types.NewPointer(ptrOnlyNamed), DeclPos: "test.go:5"},
			},
		},
		{
			name:     "TranscriptScopeFiltered payload missing EventScopeRootID",
			policies: entityAndScope,
			bindings: map[string]bindingDecl{
				"foo:bar": {WireName: "foo:bar", Kind: tokenTyped, PayloadType: types.NewPointer(ptrOnlyNamed), DeclPos: "test.go:6"},
			},
			wantSub: "ScopeRootProvider",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := validateBindings(channels, tc.policies, tc.bindings, ifaces)
			if tc.wantSub == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantSub) {
				t.Fatalf("err = %v, want substring %q", err, tc.wantSub)
			}
		})
	}
}

type fakePkgImporter map[string]*types.Package

func (f fakePkgImporter) Import(path string) (*types.Package, error) {
	if pkg, ok := f[path]; ok {
		return pkg, nil
	}
	return nil, os.ErrNotExist
}

func checkSyntheticPkg(t *testing.T, importPath, fileName, src string, imp types.Importer) *types.Package {
	t.Helper()
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, fileName, src, 0)
	if err != nil {
		t.Fatalf("parse %s: %v", fileName, err)
	}
	pkg, err := (&types.Config{Importer: imp}).Check(importPath, fset, []*ast.File{file}, nil)
	if err != nil {
		t.Fatalf("typecheck %s: %v", fileName, err)
	}
	return pkg
}

func TestInspectFileForBindingsRejectsAdHocTokensAndUntypedBusMethods(t *testing.T) {
	t.Parallel()
	ecPkg := checkSyntheticPkg(t, eventchanPkgPath, "eventchan.go", `package eventchan
type Channel string
const ProviderUsage Channel = "provider:usage"
type Typed[P any] string
type Signal string
type EmptySignal string
type Event struct{}
func (c Typed[P]) With(p P) Event { return Event{} }
`, nil)
	tPkg := checkSyntheticPkg(t, modulePath+"/internal/transport", "eventbus.go", `package transport
import "agent-overflow/internal/eventchan"
type EventBus struct{}
func (b *EventBus) Emit(ch eventchan.Channel, data any) (uint64, error) { return 0, nil }
func (b *EventBus) EmitEvent(evt eventchan.Event) (uint64, error) { return 0, nil }
`, fakePkgImporter{eventchanPkgPath: ecPkg})

	imp := fakePkgImporter{
		eventchanPkgPath:                   ecPkg,
		modulePath + "/internal/transport": tPkg,
	}
	byWire := map[string]channelDecl{
		"provider:usage": {ConstName: "ProviderUsage", WireName: "provider:usage"},
	}

	cases := []struct {
		name    string
		src     string
		wantErr bool
	}{
		{
			name: "package-level const and its use accepted",
			src: `package sample
import "agent-overflow/internal/eventchan"
const usageChan = eventchan.Typed[int](eventchan.ProviderUsage)
func f() eventchan.Event { return usageChan.With(1) }`,
		},
		{
			name: "typed EmitEvent accepted",
			src: `package sample
import (
	"agent-overflow/internal/eventchan"
	"agent-overflow/internal/transport"
)
const usageChan = eventchan.Typed[int](eventchan.ProviderUsage)
func f(bus *transport.EventBus) { _, _ = bus.EmitEvent(usageChan.With(1)) }`,
		},
		{
			name: "typed var from string literal rejected",
			src: `package sample
import "agent-overflow/internal/eventchan"
var bad eventchan.Typed[int] = "provider:usage"`,
			wantErr: true,
		},
		{
			name: "typed var from untyped const rejected",
			src: `package sample
import "agent-overflow/internal/eventchan"
const raw = "provider:usage"
var bad eventchan.Typed[int] = raw`,
			wantErr: true,
		},
		{
			name: "local const of token type rejected",
			src: `package sample
import "agent-overflow/internal/eventchan"
func f() eventchan.Event {
	const local eventchan.Typed[int] = "provider:usage"
	return local.With(1)
}`,
			wantErr: true,
		},
		{
			name: "ad hoc conversion call rejected",
			src: `package sample
import "agent-overflow/internal/eventchan"
func f() eventchan.Event { return eventchan.Typed[int](eventchan.ProviderUsage).With(1) }`,
			wantErr: true,
		},
		{
			name: "EventBus.Emit method value rejected",
			src: `package sample
import (
	"agent-overflow/internal/eventchan"
	"agent-overflow/internal/transport"
)
func f(bus *transport.EventBus) {
	publish := bus.Emit
	_, _ = publish(eventchan.ProviderUsage, 1)
}`,
			wantErr: true,
		},
		{
			name: "EventBus.Emit method expression rejected",
			src: `package sample
import "agent-overflow/internal/transport"
var fn = (*transport.EventBus).Emit`,
			wantErr: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fset := token.NewFileSet()
			file, err := parser.ParseFile(fset, "sample.go", tc.src, parser.SkipObjectResolution)
			if err != nil {
				t.Fatalf("parse sample: %v", err)
			}
			info := &types.Info{
				Types: map[ast.Expr]types.TypeAndValue{},
				Uses:  map[*ast.Ident]types.Object{},
				Defs:  map[*ast.Ident]types.Object{},
			}
			if _, err := (&types.Config{Importer: imp}).Check("agent-overflow/internal/sample", fset, []*ast.File{file}, info); err != nil {
				t.Fatalf("typecheck sample: %v", err)
			}
			err = inspectFileForBindings(fset, ".", "agent-overflow/internal/sample", file, info, byWire, map[string]bindingDecl{})
			if tc.wantErr && err == nil {
				t.Fatal("expected error, got nil")
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}

// A channel's token is the only way to build its event, so a channel whose
// token no production code uses has no emitter and the generator refuses it.
func TestValidateEmittersRefusesAChannelNothingEmits(t *testing.T) {
	t.Parallel()
	ecPkg := checkSyntheticPkg(t, eventchanPkgPath, "eventchan.go", `package eventchan
type Channel string
const ProviderUsage Channel = "provider:usage"
type Typed[P any] string
type Event struct{}
func (c Typed[P]) With(p P) Event { return Event{} }
`, nil)
	channels := []channelDecl{{ConstName: "ProviderUsage", WireName: "provider:usage"}}
	bindings := map[string]bindingDecl{"provider:usage": {WireName: "provider:usage", Kind: tokenTyped, DeclPos: "sample.go:3"}}

	for _, tc := range []struct {
		name    string
		src     string
		wantErr bool
	}{
		{
			name: "a used token emits",
			src: `package sample
import "agent-overflow/internal/eventchan"
const usageChan = eventchan.Typed[int](eventchan.ProviderUsage)
func f() eventchan.Event { return usageChan.With(1) }`,
		},
		{
			name: "a declared token nothing uses",
			src: `package sample
import "agent-overflow/internal/eventchan"
const usageChan = eventchan.Typed[int](eventchan.ProviderUsage)`,
			wantErr: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			fset := token.NewFileSet()
			file, err := parser.ParseFile(fset, "sample.go", tc.src, parser.SkipObjectResolution)
			if err != nil {
				t.Fatalf("parse sample: %v", err)
			}
			info := &types.Info{Uses: map[*ast.Ident]types.Object{}}
			if _, err := (&types.Config{Importer: fakePkgImporter{eventchanPkgPath: ecPkg}}).Check("agent-overflow/internal/sample", fset, []*ast.File{file}, info); err != nil {
				t.Fatalf("typecheck sample: %v", err)
			}
			emitted := map[string]bool{}
			recordTokenUses(info, emitted)
			err = validateEmitters(channels, bindings, emitted)
			if tc.wantErr != (err != nil) {
				t.Fatalf("validateEmitters = %v, want error %v", err, tc.wantErr)
			}
			if err != nil && !strings.Contains(err.Error(), `channel "provider:usage" (ProviderUsage) has no emitter`) {
				t.Fatalf("validateEmitters = %v, want it to name the channel", err)
			}
		})
	}
}

// TestCrossLanguageWireAndTSTypeContracts verifies the subtle Go-to-TS wire
// invariants that encoding/json and generated contracts must agree on:
// pointer-bool omission, nullable slice fields, empty initial workflow states,
// byte-slice vs fixed-byte-array TS lowering, nullable channel classification,
// and defensive copying from eventchan.All().
func TestCrossLanguageWireAndTSTypeContracts(t *testing.T) {
	t.Parallel()

	decodeMap := func(v any) map[string]any {
		t.Helper()
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatalf("marshal %T: %v", v, err)
		}
		var m map[string]any
		if err := json.Unmarshal(b, &m); err != nil {
			t.Fatalf("unmarshal %T (%s): %v", v, b, err)
		}
		return m
	}

	repoRoot := reporoot.Dir(t)
	tsBytes, err := os.ReadFile(filepath.Join(repoRoot, "frontend/src/lib/generated/eventContracts.ts"))
	if err != nil {
		t.Fatalf("read eventContracts.ts: %v", err)
	}
	tsSrc := string(tsBytes)

	// 1. Pointer-bool timedOut omits when nil and preserves explicit false; threadId stays present when empty.
	withoutTimeout := decodeMap(mcpapp.OAuthCompletedEvent{
		ThreadID: "t1", Provider: "claude", ServerName: "s", Success: true,
	})
	if _, present := withoutTimeout["timedOut"]; present {
		t.Fatalf("expected timedOut omitted when nil, got %#v", withoutTimeout)
	}
	falseVal := false
	withFalse := decodeMap(mcpapp.OAuthCompletedEvent{
		ThreadID: "", Provider: "claude", ServerName: "s", Success: true, TimedOut: &falseVal,
	})
	if val, present := withFalse["timedOut"]; !present || val != false {
		t.Fatalf("expected timedOut=false present when set, got %#v", withFalse)
	}
	if _, present := withFalse["threadId"]; !present {
		t.Fatalf("expected threadId key present even when empty, got %#v", withFalse)
	}

	// 2. PRUpdatedEvent poll failures emit null slices matching eventContracts.ts.
	prFail := decodeMap(app.PRUpdatedEvent{
		PRKey: "github:github.com/o/r#1", Error: "rate limit", ErrorKind: "rate_limited", Seq: 7,
	})
	for _, field := range []struct {
		key, decl string
	}{
		{"threads", "threads: ReviewThread[] | null;"},
		{"events", "events: ReviewEvent[] | null;"},
	} {
		if val, ok := prFail[field.key]; !ok || val != nil {
			t.Fatalf("PRUpdatedEvent.%s = (ok=%v, val=%#v), want null", field.key, ok, val)
		}
		if !strings.Contains(tsSrc, field.decl) {
			t.Fatalf("eventContracts.ts missing %q", field.decl)
		}
	}

	// 3. Initial workflow StateEvent emits empty `from` matching workflow.ts override.
	wfStart := decodeMap(engine.StateEvent{ItemID: "run-1", ProjectID: "proj-1", From: "", To: engine.StateRunning})
	if val, ok := wfStart["from"]; !ok || val != "" {
		t.Fatalf("StateEvent.from = (ok=%v, val=%#v), want empty string", ok, val)
	}
	wfTS, err := os.ReadFile(filepath.Join(repoRoot, "frontend/src/lib/types/workflow.ts"))
	if err != nil {
		t.Fatalf("read workflow.ts: %v", err)
	}
	if !strings.Contains(string(wfTS), "from: WorkflowRunState | '';") {
		t.Fatal("workflow.ts WorkflowItemStateEvent.from must permit empty string")
	}

	// 4. []byte lowers to base64 string (nullable unless omitempty), while [N]byte lowers to number[].
	em := newTSEmitter()
	byteSlice := types.NewSlice(types.Universe.Lookup("byte").Type())
	if got, err := em.typeExpr(byteSlice, true); err != nil || got != "string | null" {
		t.Fatalf("[]byte (nullable) = (%q, %v), want %q", got, err, "string | null")
	}
	if got, err := em.typeExpr(byteSlice, false); err != nil || got != "string" {
		t.Fatalf("[]byte (omitempty) = (%q, %v), want %q", got, err, "string")
	}
	if raw, err := json.Marshal([4]byte{1, 2, 3, 4}); err != nil || string(raw) != "[1,2,3,4]" {
		t.Fatalf("json.Marshal([4]byte) = (%q, %v), want [1,2,3,4]", raw, err)
	}
	if got, err := em.typeExpr(types.NewArray(types.Universe.Lookup("byte").Type(), 4), true); err != nil || got != "number[]" {
		t.Fatalf("[4]byte = (%q, %v), want %q", got, err, "number[]")
	}

	// 5. nullablePayloadEventChannels includes signal/pointer channels and excludes non-nullable structs.
	start := strings.Index(tsSrc, "const nullablePayloadEventChannels:")
	end := strings.Index(tsSrc[start:], "]);")
	if start < 0 || end < 0 {
		t.Fatal("nullablePayloadEventChannels set missing from eventContracts.ts")
	}
	block := tsSrc[start : start+end]
	for _, want := range []string{"'keybindings:updated'", "'updater:ready'", "'updater:download-started'"} {
		if !strings.Contains(block, want) {
			t.Errorf("nullablePayloadEventChannels missing %s", want)
		}
	}
	if strings.Contains(block, "'thread:updated'") {
		t.Error("non-nullable channel 'thread:updated' must not appear in nullablePayloadEventChannels")
	}

	// 6. Hand-written TS overrides for ApprovalEvent and UserInputEvent bypass field generation:
	// pin their resolve wire keys against Go JSON tags.
	approval := decodeMap(provider.ApprovalEvent{Action: "resolve", ThreadID: "t1", RequestID: "r1", Decision: "approved"})
	if approval["action"] != "resolve" || approval["requestId"] != "r1" {
		t.Fatalf("unexpected approval wire shape: %#v", approval)
	}
	userInput := decodeMap(provider.UserInputEvent{Action: "resolve", ThreadID: "t1", RequestID: "r2", Decision: "answered"})
	if userInput["action"] != "resolve" || userInput["requestId"] != "r2" {
		t.Fatalf("unexpected user_input wire shape: %#v", userInput)
	}

	// 7. eventchan.All returns an independent copy so callers cannot corrupt the registry.
	all1 := eventchan.All()
	all2 := eventchan.All()
	if len(all1) < 100 {
		t.Fatalf("expected >=100 channels, got %d", len(all1))
	}
	all1[0] = "mutated"
	if all2[0] == "mutated" {
		t.Fatal("eventchan.All() returned a shared backing array")
	}
}
