package main

import (
	"bytes"
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"agent-overflow/internal/app"
	"agent-overflow/internal/eventchan"
	"agent-overflow/internal/harness/forgefake"
	"agent-overflow/internal/mcpapp"
	"agent-overflow/internal/provider"
	"agent-overflow/internal/store"
	"agent-overflow/internal/testutil/reporoot"
	"agent-overflow/internal/triage"
	"agent-overflow/internal/workflow/engine"
)

// TestEventGen_InSync regenerates internal/eventchan/all_gen.go and
// frontend/src/lib/generated/eventContracts.ts into a tempdir and asserts both
// match the committed copies byte for byte.
func TestEventGen_InSync(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("eventgen integrity test runs on POSIX CI")
	}
	repoRoot := reporoot.Dir(t)
	reporoot.ObserveGoSources(t)

	tempDir := t.TempDir()
	tempGo := filepath.Join(tempDir, "all_gen.go")
	tempTS := filepath.Join(tempDir, "eventContracts.ts")
	tempInputs := filepath.Join(tempDir, "inputs.txt")

	cmd := exec.Command("go", "run", "./internal/eventgen",
		"-root", repoRoot,
		"-go-out", tempGo,
		"-ts-out", tempTS,
		"-inputs", tempInputs,
	)
	cmd.Dir = repoRoot
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("run eventgen: %v", err)
	}

	observeInputs(t, tempInputs)

	wantGo, err := os.ReadFile(tempGo)
	if err != nil {
		t.Fatalf("read generated Go: %v", err)
	}
	gotGo, err := os.ReadFile(filepath.Join(repoRoot, "internal/eventchan/all_gen.go"))
	if err != nil {
		t.Fatalf("read committed all_gen.go: %v", err)
	}
	if !bytes.Equal(wantGo, gotGo) {
		t.Fatalf("internal/eventchan/all_gen.go is out of sync.\nRun `make eventgen` and commit the result.")
	}

	wantTS, err := os.ReadFile(tempTS)
	if err != nil {
		t.Fatalf("read generated TS: %v", err)
	}
	gotTS, err := os.ReadFile(filepath.Join(repoRoot, "frontend/src/lib/generated/eventContracts.ts"))
	if err != nil {
		t.Fatalf("read committed eventContracts.ts: %v", err)
	}
	if !bytes.Equal(wantTS, gotTS) {
		t.Fatalf("frontend/src/lib/generated/eventContracts.ts is out of sync.\nRun `make eventgen` and commit the result.")
	}
}

func observeInputs(t *testing.T, manifestPath string) {
	t.Helper()
	raw, err := os.ReadFile(manifestPath)
	if err != nil {
		t.Fatalf("read inputs manifest: %v", err)
	}
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		info, err := os.Stat(line)
		if err != nil {
			continue
		}
		if info.IsDir() {
			_, _ = os.ReadDir(line)
		} else {
			_, _ = os.ReadFile(line)
		}
	}
}

func TestValidateBindingsRejectsUntypedAndMissingInterfaces(t *testing.T) {
	channels := []channelDecl{{ConstName: "Foo", WireName: "foo:bar"}}
	policies := map[string]policyFlags{"foo:bar": {EntityFiltered: true}}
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

	// Missing binding
	if err := validateBindings(channels, policies, map[string]bindingDecl{}, ifaces); err == nil {
		t.Fatal("expected error for missing binding")
	}

	// Typed[any]
	anyIface := types.NewInterfaceType(nil, nil).Complete()
	if err := validateBindings(channels, policies, map[string]bindingDecl{
		"foo:bar": {WireName: "foo:bar", Kind: tokenTyped, PayloadType: anyIface, DeclPos: "test.go:1"},
	}, ifaces); err == nil || !strings.Contains(err.Error(), "untyped payload") {
		t.Fatalf("expected untyped payload error for Typed[any], got: %v", err)
	}

	// Raw map[string]any
	rawMap := types.NewMap(types.Typ[types.String], anyIface)
	if err := validateBindings(channels, policies, map[string]bindingDecl{
		"foo:bar": {WireName: "foo:bar", Kind: tokenTyped, PayloadType: rawMap, DeclPos: "test.go:2"},
	}, ifaces); err == nil || !strings.Contains(err.Error(), "untyped payload") {
		t.Fatalf("expected untyped payload error for map, got: %v", err)
	}

	// Struct missing EventThreadID on EntityFiltered channel
	plainStruct := types.NewStruct(nil, nil)
	if err := validateBindings(channels, policies, map[string]bindingDecl{
		"foo:bar": {WireName: "foo:bar", Kind: tokenTyped, PayloadType: plainStruct, DeclPos: "test.go:3"},
	}, ifaces); err == nil || !strings.Contains(err.Error(), "ThreadIDProvider") {
		t.Fatalf("expected ThreadIDProvider error, got: %v", err)
	}

	// Pointer-receiver-only EventThreadID must NOT satisfy EntityFiltered for value payload P,
	// because Typed[P].With(p) boxes value P rather than *P.
	pkg := types.NewPackage("example.com/p", "p")
	ptrOnlyNamed := types.NewNamed(types.NewTypeName(0, pkg, "PtrOnly", nil), types.NewStruct(nil, nil), nil)
	ptrRecv := types.NewVar(0, pkg, "p", types.NewPointer(ptrOnlyNamed))
	ptrOnlyNamed.AddMethod(types.NewFunc(0, pkg, "EventThreadID", types.NewSignatureType(
		ptrRecv, nil, nil, nil,
		types.NewTuple(types.NewVar(0, nil, "", types.Typ[types.String])), false,
	)))
	if err := validateBindings(channels, policies, map[string]bindingDecl{
		"foo:bar": {WireName: "foo:bar", Kind: tokenTyped, PayloadType: ptrOnlyNamed, DeclPos: "test.go:4"},
	}, ifaces); err == nil || !strings.Contains(err.Error(), "ThreadIDProvider") {
		t.Fatalf("expected pointer-receiver-only EventThreadID on value payload to fail, got: %v", err)
	}
	if err := validateBindings(channels, policies, map[string]bindingDecl{
		"foo:bar": {WireName: "foo:bar", Kind: tokenTyped, PayloadType: types.NewPointer(ptrOnlyNamed), DeclPos: "test.go:5"},
	}, ifaces); err != nil {
		t.Fatalf("expected pointer payload *PtrOnly to satisfy ThreadIDProvider, got: %v", err)
	}
}

type fakeEventchanImporter struct {
	pkg *types.Package
}

func (f fakeEventchanImporter) Import(path string) (*types.Package, error) {
	if path == eventchanPkgPath {
		return f.pkg, nil
	}
	return nil, os.ErrNotExist
}

func buildFakeEventchanPkg(t *testing.T) *types.Package {
	t.Helper()
	fset := token.NewFileSet()
	src := `package eventchan
type Channel string
const ProviderUsage Channel = "provider:usage"
type Typed[P any] string
type Signal string
type EmptySignal string
type Event struct{}
func (c Typed[P]) With(p P) Event { return Event{} }
`
	file, err := parser.ParseFile(fset, "eventchan.go", src, 0)
	if err != nil {
		t.Fatalf("parse fake eventchan: %v", err)
	}
	conf := types.Config{}
	pkg, err := conf.Check(eventchanPkgPath, fset, []*ast.File{file}, nil)
	if err != nil {
		t.Fatalf("check fake eventchan: %v", err)
	}
	return pkg
}

func TestInspectFileForBindingsRejectsAdHocTokens(t *testing.T) {
	ecPkg := buildFakeEventchanPkg(t)
	byWire := map[string]channelDecl{
		"provider:usage": {ConstName: "ProviderUsage", WireName: "provider:usage"},
	}

	checkSrc := func(t *testing.T, src string) error {
		t.Helper()
		fset := token.NewFileSet()
		file, err := parser.ParseFile(fset, "sample.go", src, parser.SkipObjectResolution)
		if err != nil {
			t.Fatalf("parse sample: %v", err)
		}
		info := &types.Info{
			Types: map[ast.Expr]types.TypeAndValue{},
			Uses:  map[*ast.Ident]types.Object{},
			Defs:  map[*ast.Ident]types.Object{},
		}
		conf := types.Config{Importer: fakeEventchanImporter{pkg: ecPkg}}
		if _, err := conf.Check("agent-overflow/internal/sample", fset, []*ast.File{file}, info); err != nil {
			t.Fatalf("typecheck sample: %v", err)
		}
		return inspectFileForBindings(fset, ".", "agent-overflow/internal/sample", file, info, byWire, map[string]bindingDecl{})
	}

	t.Run("package-level const and its use are accepted", func(t *testing.T) {
		src := `package sample
import "agent-overflow/internal/eventchan"
const usageChan = eventchan.Typed[int](eventchan.ProviderUsage)
func f() eventchan.Event { return usageChan.With(1) }
`
		if err := checkSrc(t, src); err != nil {
			t.Fatalf("expected valid package-level binding to pass, got: %v", err)
		}
	})

	t.Run("typed var initialized from string literal is rejected", func(t *testing.T) {
		src := `package sample
import "agent-overflow/internal/eventchan"
var bad eventchan.Typed[int] = "provider:usage"
`
		if err := checkSrc(t, src); err == nil {
			t.Fatal("expected implicitly typed string literal var to be rejected")
		}
	})

	t.Run("typed var initialized from untyped const is rejected", func(t *testing.T) {
		src := `package sample
import "agent-overflow/internal/eventchan"
const raw = "provider:usage"
var bad eventchan.Typed[int] = raw
`
		if err := checkSrc(t, src); err == nil {
			t.Fatal("expected untyped string const converted into Typed[P] to be rejected")
		}
	})

	t.Run("local const of token type is rejected", func(t *testing.T) {
		src := `package sample
import "agent-overflow/internal/eventchan"
func f() eventchan.Event {
	const local eventchan.Typed[int] = "provider:usage"
	return local.With(1)
}
`
		if err := checkSrc(t, src); err == nil {
			t.Fatal("expected local const of token type to be rejected")
		}
	})

	t.Run("ad hoc conversion call is rejected", func(t *testing.T) {
		src := `package sample
import "agent-overflow/internal/eventchan"
func f() eventchan.Event {
	return eventchan.Typed[int](eventchan.ProviderUsage).With(1)
}
`
		if err := checkSrc(t, src); err == nil {
			t.Fatal("expected ad hoc Typed[P](...) conversion to be rejected")
		}
	})

	t.Run("EventBus untyped method value and expression are rejected outside transport", func(t *testing.T) {
		fset := token.NewFileSet()
		transportSrc := `package transport
import "agent-overflow/internal/eventchan"
type EventBus struct{}
func (b *EventBus) Emit(ch eventchan.Channel, data any) (uint64, error) { return 0, nil }
func (b *EventBus) EmitEvent(evt eventchan.Event) (uint64, error) { return 0, nil }
`
		tFile, err := parser.ParseFile(fset, "eventbus.go", transportSrc, 0)
		if err != nil {
			t.Fatalf("parse fake transport: %v", err)
		}
		tPkg, err := (&types.Config{Importer: fakeEventchanImporter{pkg: ecPkg}}).Check(modulePath+"/internal/transport", fset, []*ast.File{tFile}, nil)
		if err != nil {
			t.Fatalf("check fake transport: %v", err)
		}
		multiImp := fakeMultiImporter{pkgs: map[string]*types.Package{
			eventchanPkgPath:                ecPkg,
			modulePath + "/internal/transport": tPkg,
		}}

		for _, tc := range []struct {
			name    string
			src     string
			wantErr bool
		}{
			{
				name: "method value publish := bus.Emit rejected",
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
				name: "method expression (*transport.EventBus).Emit rejected",
				src: `package sample
import "agent-overflow/internal/transport"
var fn = (*transport.EventBus).Emit`,
				wantErr: true,
			},
			{
				name: "typed EmitEvent allowed",
				src: `package sample
import (
	"agent-overflow/internal/eventchan"
	"agent-overflow/internal/transport"
)
const usageChan = eventchan.Typed[int](eventchan.ProviderUsage)
func f(bus *transport.EventBus) {
	_, _ = bus.EmitEvent(usageChan.With(1))
}`,
				wantErr: false,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				sfset := token.NewFileSet()
				sfile, err := parser.ParseFile(sfset, "sample.go", tc.src, parser.SkipObjectResolution)
				if err != nil {
					t.Fatalf("parse sample: %v", err)
				}
				info := &types.Info{
					Types: map[ast.Expr]types.TypeAndValue{},
					Uses:  map[*ast.Ident]types.Object{},
					Defs:  map[*ast.Ident]types.Object{},
				}
				if _, err := (&types.Config{Importer: multiImp}).Check("agent-overflow/internal/sample", sfset, []*ast.File{sfile}, info); err != nil {
					t.Fatalf("typecheck sample: %v", err)
				}
				err = inspectFileForBindings(sfset, ".", "agent-overflow/internal/sample", sfile, info, byWire, map[string]bindingDecl{})
				if tc.wantErr && err == nil {
					t.Fatal("expected untyped EventBus.Emit reference to be rejected")
				}
				if !tc.wantErr && err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
			})
		}
	})
}

type fakeMultiImporter struct {
	pkgs map[string]*types.Package
}

func (f fakeMultiImporter) Import(path string) (*types.Package, error) {
	if pkg, ok := f.pkgs[path]; ok {
		return pkg, nil
	}
	return nil, os.ErrNotExist
}

// TestWireShapeParityForOverriddenAndCustomTypes encodes real Go event payloads
// and checks that their JSON wire keys match the contracts declared in
// eventContracts.ts and its overridden TS types.
func TestWireShapeParityForOverriddenAndCustomTypes(t *testing.T) {
	t.Parallel()

	decodeMap := func(t *testing.T, v any) map[string]any {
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

	t.Run("triage.ItemStreamEvent upsert", func(t *testing.T) {
		m := decodeMap(t, triage.NewItemStreamUpsert(store.Item{ID: "i1", ThreadID: "t1", Kind: "assistant_text"}))
		if m["action"] != "upsert" || m["threadId"] != "t1" || m["item"] == nil {
			t.Fatalf("unexpected upsert wire shape: %#v", m)
		}
	})

	t.Run("engine.ErrorEvent preserves output and structured spend", func(t *testing.T) {
		m := decodeMap(t, engine.ErrorEvent{
			ItemID:          "run-1",
			Output:          "report",
			Error:           "failed",
			Spend:           &engine.Spend{Tokens: 42, USD: 0.12},
			WallClockMillis: 900,
		})
		if m["itemId"] != "run-1" || m["output"] != "report" || m["error"] != "failed" {
			t.Fatalf("unexpected workflow:error wire shape: %#v", m)
		}
		spend, ok := m["spend"].(map[string]any)
		if !ok || spend["tokens"] != float64(42) {
			t.Fatalf("workflow:error spend must be a Spend object, got %#v", m["spend"])
		}
	})

	t.Run("mcpapp.OAuthCompletedEvent preserves timedOut omission vs false", func(t *testing.T) {
		withoutTimeout := decodeMap(t, mcpapp.OAuthCompletedEvent{
			ThreadID: "t1", Provider: "claude", ServerName: "s", Success: true,
		})
		if _, present := withoutTimeout["timedOut"]; present {
			t.Fatalf("expected timedOut omitted when nil, got %#v", withoutTimeout)
		}
		falseVal := false
		withFalse := decodeMap(t, mcpapp.OAuthCompletedEvent{
			ThreadID: "", Provider: "claude", ServerName: "s", Success: true, TimedOut: &falseVal,
		})
		if val, present := withFalse["timedOut"]; !present || val != false {
			t.Fatalf("expected timedOut=false present when set, got %#v", withFalse)
		}
		if _, present := withFalse["threadId"]; !present {
			t.Fatalf("expected threadId key present even when empty, got %#v", withFalse)
		}
	})

	t.Run("forgefake.Invocation cli and http union variants", func(t *testing.T) {
		cli := decodeMap(t, forgefake.Invocation{
			Seq: 1, Via: forgefake.ViaCLI, At: time.Unix(0, 0).UTC(),
			CLI: "gh", Args: []string{"pr", "view"}, Cwd: "/repo", ExitCode: 0, StdoutBytes: 12,
		})
		if cli["via"] != "cli" || cli["cli"] != "gh" || cli["host"] != nil {
			t.Fatalf("unexpected cli invocation shape: %#v", cli)
		}
		httpInv := decodeMap(t, forgefake.Invocation{
			Seq: 2, Via: forgefake.ViaHTTP, At: time.Unix(0, 0).UTC(),
			Forge: "github", Host: "api.github.com", Method: "POST", Path: "/graphql", Status: 200,
		})
		if httpInv["via"] != "http" || httpInv["host"] != "api.github.com" || httpInv["cli"] != nil {
			t.Fatalf("unexpected http invocation shape: %#v", httpInv)
		}
	})

	t.Run("triage.TurnCompletedEvent tokenUsage is raw JSON object", func(t *testing.T) {
		m := decodeMap(t, triage.TurnCompletedEvent{
			ThreadID:   "t1",
			TurnID:     "turn-1",
			TokenUsage: json.RawMessage(`{"inputTokens":10,"outputTokens":20}`),
		})
		usage, ok := m["tokenUsage"].(map[string]any)
		if !ok || usage["inputTokens"] != float64(10) {
			t.Fatalf("expected tokenUsage to marshal as JSON object, got %#v", m["tokenUsage"])
		}
	})

	t.Run("provider.ApprovalEvent and UserInputEvent actions", func(t *testing.T) {
		a := decodeMap(t, provider.ApprovalEvent{Action: "resolve", ThreadID: "t1", RequestID: "r1", Decision: "approved"})
		if a["action"] != "resolve" || a["requestId"] != "r1" {
			t.Fatalf("unexpected approval shape: %#v", a)
		}
		u := decodeMap(t, provider.UserInputEvent{Action: "resolve", ThreadID: "t1", RequestID: "r2", Decision: "answered"})
		if u["action"] != "resolve" || u["requestId"] != "r2" {
			t.Fatalf("unexpected user_input shape: %#v", u)
		}
	})

	t.Run("PRUpdatedEvent poll failure encodes null slices matching TS contract", func(t *testing.T) {
		m := decodeMap(t, app.PRUpdatedEvent{
			PRKey:     "github:github.com/o/r#1",
			Error:     "rate limit",
			ErrorKind: "rate_limited",
			Seq:       7,
		})
		if val, ok := m["threads"]; !ok || val != nil {
			t.Fatalf("expected threads: null on poll failure, got ok=%v val=%#v", ok, val)
		}
		if val, ok := m["events"]; !ok || val != nil {
			t.Fatalf("expected events: null on poll failure, got ok=%v val=%#v", ok, val)
		}
		repoRoot := reporoot.Dir(t)
		tsSrc, err := os.ReadFile(filepath.Join(repoRoot, "frontend/src/lib/generated/eventContracts.ts"))
		if err != nil {
			t.Fatalf("read eventContracts.ts: %v", err)
		}
		if !strings.Contains(string(tsSrc), "threads: ReviewThread[] | null;") {
			t.Fatal("eventContracts.ts PRUpdatedEvent.threads must permit null")
		}
		if !strings.Contains(string(tsSrc), "events: ReviewEvent[] | null;") {
			t.Fatal("eventContracts.ts PRUpdatedEvent.events must permit null")
		}
	})

	t.Run("engine.StateEvent start emits empty from matching TS contract", func(t *testing.T) {
		m := decodeMap(t, engine.StateEvent{
			ItemID:    "run-1",
			ProjectID: "proj-1",
			From:      "",
			To:        engine.StateRunning,
		})
		if val, ok := m["from"]; !ok || val != "" {
			t.Fatalf("expected from: \"\" on initial run start, got ok=%v val=%#v", ok, val)
		}
		repoRoot := reporoot.Dir(t)
		tsSrc, err := os.ReadFile(filepath.Join(repoRoot, "frontend/src/lib/types/workflow.ts"))
		if err != nil {
			t.Fatalf("read workflow.ts: %v", err)
		}
		if !strings.Contains(string(tsSrc), "from: WorkflowRunState | '';") {
			t.Fatal("workflow.ts WorkflowItemStateEvent.from must permit empty string")
		}
	})

	t.Run("eventchan.All returns fresh sorted slice covering all declared channels", func(t *testing.T) {
		all1 := eventchan.All()
		all2 := eventchan.All()
		if len(all1) < 100 {
			t.Fatalf("expected >=100 channels, got %d", len(all1))
		}
		all1[0] = "mutated"
		if all2[0] == "mutated" {
			t.Fatal("eventchan.All() returned a shared backing array")
		}
	})
}

func TestTSTypeExprByteSlicesArraysAndNullableChannels(t *testing.T) {
	t.Parallel()

	em := newTSEmitter()
	byteSlice := types.NewSlice(types.Universe.Lookup("byte").Type())
	gotNullable, err := em.typeExpr(byteSlice, true)
	if err != nil || gotNullable != "string | null" {
		t.Fatalf("[]byte (nullable) = (%q, %v), want %q", gotNullable, err, "string | null")
	}
	gotOmitEmpty, err := em.typeExpr(byteSlice, false)
	if err != nil || gotOmitEmpty != "string" {
		t.Fatalf("[]byte (omitempty) = (%q, %v), want %q", gotOmitEmpty, err, "string")
	}

	// Verify encoding/json encodes [4]byte as a JSON array of numbers, matching eventgen.
	fixedBytes := [4]byte{1, 2, 3, 4}
	raw, err := json.Marshal(fixedBytes)
	if err != nil || string(raw) != "[1,2,3,4]" {
		t.Fatalf("json.Marshal([4]byte) = (%q, %v), want [1,2,3,4]", raw, err)
	}
	byteArray := types.NewArray(types.Universe.Lookup("byte").Type(), 4)
	gotArray, err := em.typeExpr(byteArray, true)
	if err != nil || gotArray != "number[]" {
		t.Fatalf("[4]byte = (%q, %v), want %q", gotArray, err, "number[]")
	}

	repoRoot := reporoot.Dir(t)
	tsBytes, err := os.ReadFile(filepath.Join(repoRoot, "frontend/src/lib/generated/eventContracts.ts"))
	if err != nil {
		t.Fatalf("read eventContracts.ts: %v", err)
	}
	tsSrc := string(tsBytes)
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
}
