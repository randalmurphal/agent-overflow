package app

import (
	"context"
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"

	"agent-overflow/internal/transport"
)

// TestBridgeRPCGoldenContract pins every //ao:bridge RPC's wire metadata,
// Go method signature on *App, and serialized JSON field shapes.
//
// Bridge methods are the ONLY RPCs allowed across a ProtocolVersion mismatch
// (peer-outdated update and step-up flows; docs/specs/remote-access.md §9).
// Changing a bridge method's Wails ID, scope, route, parameter types, return
// types, or serialized field names/types breaks cross-version recovery and
// must be a deliberate, reviewed update to this golden contract.
func TestBridgeRPCGoldenContract(t *testing.T) {
	t.Parallel()

	rawJSON := reflect.TypeFor[json.RawMessage]().String()

	type wantMethod struct {
		name   string
		id     uint32
		scope  transport.Scope
		route  transport.MethodRoute
		stepUp bool
		remote bool
		in     []string
		out    []string
	}

	wantMethods := []wantMethod{
		{
			name:   "BeginDeviceStepUp",
			id:     1636383463,
			scope:  "session",
			route:  "home",
			remote: true,
			in:     []string{"context.Context"},
			out:    []string{"app.DeviceStepUpChallengeResult", "error"},
		},
		{
			name:  "BeginPasskeyStepUp",
			id:    3214812657,
			scope: "session",
			route: "home",
			in:    []string{"context.Context"},
			out:   []string{"app.PasskeyChallengeResult", "error"},
		},
		{
			name:  "CancelServiceUpdate",
			id:    3773103567,
			scope: "access:admin",
			route: "selected",
			in:    []string{},
			out:   []string{"error"},
		},
		{
			name:  "CheckServiceUpdate",
			id:    639991547,
			scope: "access:admin",
			route: "selected",
			in:    []string{"context.Context"},
			out:   []string{"app.ServiceUpdateStatus", "error"},
		},
		{
			name:  "CloseTerminalsForUpdate",
			id:    2458746978,
			scope: "access:admin",
			route: "selected",
			in:    []string{"context.Context"},
			out:   []string{"int", "error"},
		},
		{
			name:   "DeviceStepUpStatus",
			id:     3310838678,
			scope:  "session",
			route:  "home",
			remote: true,
			in:     []string{"context.Context"},
			out:    []string{"app.DeviceStepUpStatusResult", "error"},
		},
		{
			name:   "FinishDeviceStepUp",
			id:     1264610035,
			scope:  "session",
			route:  "home",
			remote: true,
			in:     []string{"context.Context", "string", "string"},
			out:    []string{"app.PasskeyStepUpGrant", "error"},
		},
		{
			name:  "FinishPasskeyStepUp",
			id:    1569276637,
			scope: "session",
			route: "home",
			in:    []string{"context.Context", "string", rawJSON},
			out:   []string{"app.PasskeyStepUpGrant", "error"},
		},
		{
			name:  "GetServiceUpdateStatus",
			id:    2230314013,
			scope: "access:admin",
			route: "selected",
			in:    []string{},
			out:   []string{"app.ServiceUpdateStatus", "error"},
		},
		{
			name:  "ListServiceReleases",
			id:    4211718354,
			scope: "access:admin",
			route: "selected",
			in:    []string{},
			out:   []string{"[]appupdate.ReleaseSummary", "error"},
		},
		{
			name:   "RequestServiceUpdate",
			id:     3093237072,
			scope:  "access:admin",
			route:  "selected",
			stepUp: true,
			remote: true,
			in:     []string{"context.Context", "string"},
			out:    []string{"error"},
		},
	}

	gotBridge := make(map[string]transport.MethodMeta)
	for _, m := range transport.GeneratedMethods {
		if m.Bridge {
			gotBridge[m.Name] = m
		}
	}
	if len(gotBridge) != len(wantMethods) {
		var gotNames []string
		for name := range gotBridge {
			gotNames = append(gotNames, name)
		}
		slices.Sort(gotNames)
		t.Fatalf("bridge method set changed: got %d (%v), want %d", len(gotBridge), gotNames, len(wantMethods))
	}

	appType := reflect.TypeOf(&App{})
	wireStructs := make(map[string]reflect.Type)
	var collectStructs func(reflect.Type)
	collectStructs = func(rt reflect.Type) {
		for rt.Kind() == reflect.Pointer || rt.Kind() == reflect.Slice || rt.Kind() == reflect.Array {
			rt = rt.Elem()
		}
		if rt.Kind() != reflect.Struct || rt == reflect.TypeOf(json.RawMessage{}) {
			return
		}
		key := rt.String()
		if _, seen := wireStructs[key]; seen {
			return
		}
		wireStructs[key] = rt
		for i := range rt.NumField() {
			f := rt.Field(i)
			if !f.IsExported() {
				continue
			}
			collectStructs(f.Type)
		}
	}

	for _, want := range wantMethods {
		meta, ok := gotBridge[want.name]
		if !ok {
			t.Errorf("bridge method %s missing from transport.GeneratedMethods", want.name)
			continue
		}
		if meta.ID != want.id {
			t.Errorf("%s: Wails ID = %d, want %d (bridge IDs must not change across protocol versions)", want.name, meta.ID, want.id)
		}
		if meta.Scope != want.scope {
			t.Errorf("%s: Scope = %q, want %q", want.name, meta.Scope, want.scope)
		}
		if meta.Route != want.route {
			t.Errorf("%s: Route = %q, want %q", want.name, meta.Route, want.route)
		}
		if meta.StepUp != want.stepUp {
			t.Errorf("%s: StepUp = %v, want %v", want.name, meta.StepUp, want.stepUp)
		}
		if meta.Remote != want.remote {
			t.Errorf("%s: Remote = %v, want %v", want.name, meta.Remote, want.remote)
		}

		method, exists := appType.MethodByName(want.name)
		if !exists {
			t.Errorf("*App is missing bridge method %s", want.name)
			continue
		}
		mt := method.Type
		gotIn := make([]string, 0, mt.NumIn()-1)
		for i := 1; i < mt.NumIn(); i++ {
			pt := mt.In(i)
			gotIn = append(gotIn, pt.String())
			if pt != reflect.TypeFor[context.Context]() {
				collectStructs(pt)
			}
		}
		if !slices.Equal(gotIn, want.in) {
			t.Errorf("%s params = %v, want %v", want.name, gotIn, want.in)
		}
		gotOut := make([]string, 0, mt.NumOut())
		for i := range mt.NumOut() {
			rt := mt.Out(i)
			gotOut = append(gotOut, rt.String())
			if rt != reflect.TypeFor[error]() {
				collectStructs(rt)
			}
		}
		if !slices.Equal(gotOut, want.out) {
			t.Errorf("%s returns = %v, want %v", want.name, gotOut, want.out)
		}
	}

	// Pin the serialized wire fields of every struct returned or accepted by a
	// //ao:bridge method. Removing or retyping any field breaks mismatched peers.
	wantWireFields := map[string][]string{
		"app.DeviceStepUpChallengeResult": {
			"ceremonyId:string",
			"challenge:string",
			"expiresAtMs:int64",
		},
		"app.DeviceStepUpStatusResult": {
			"enrolled:bool",
			"keyLevel:string",
			"enrolledAtMs:int64",
			"publicKeyThumbprint:string",
			"canEnroll:bool",
			"pendingEnrollmentCeremonyIds:[]string",
			"pendingEnrollmentCeremoniesAuthoritative:bool",
		},
		"app.PasskeyChallengeResult": {
			"ceremonyId:string",
			"options:" + rawJSON,
		},
		"app.PasskeyStepUpGrant": {
			"token:string",
			"expiresAtMs:int64",
		},
		"app.ServiceUpdateOutcome": {
			"updateId:string",
			"outcome:string",
			"version:string",
			"target:string",
			"reason:string",
		},
		"app.ServiceUpdateStatus": {
			"supervised:bool",
			"remoteUpdatable:bool",
			"available:bool",
			"currentVersion:string",
			"latestVersion:string",
			"latestTag:string",
			"phase:string",
			"cancelable:bool",
			"waitingFor:string",
			"waitingKind:string",
			"targetTag:string",
			"targetVersion:string",
			"updateId:string",
			"written:int64",
			"total:int64",
			"error:string",
			"unavailable:string",
			"lastOutcome:*app.ServiceUpdateOutcome",
		},
		"appupdate.ReleaseSummary": {
			"tag:string",
			"version:string",
			"name:string",
			"publishedAt:string",
			"prerelease:bool",
			"isLatest:bool",
			"isCurrent:bool",
			"isOlder:bool",
			"notes:string",
		},
	}

	if len(wireStructs) != len(wantWireFields) {
		var gotKeys []string
		for k := range wireStructs {
			gotKeys = append(gotKeys, k)
		}
		slices.Sort(gotKeys)
		t.Fatalf("bridge wire struct set changed: got %v, want %d structs", gotKeys, len(wantWireFields))
	}

	for name, wantFields := range wantWireFields {
		rt, ok := wireStructs[name]
		if !ok {
			t.Errorf("expected bridge wire struct %s not reachable from bridge signatures", name)
			continue
		}
		gotFields := bridgeStructJSONFields(rt)
		if !slices.Equal(gotFields, wantFields) {
			t.Errorf("%s wire fields changed:\n got: %v\nwant: %v", name, gotFields, wantFields)
		}
	}
}

func bridgeStructJSONFields(rt reflect.Type) []string {
	var fields []string
	for i := range rt.NumField() {
		f := rt.Field(i)
		if !f.IsExported() {
			continue
		}
		tag := f.Tag.Get("json")
		if tag == "-" {
			continue
		}
		jsonName := f.Name
		if name, _, _ := strings.Cut(tag, ","); name != "" {
			jsonName = name
		}
		fields = append(fields, jsonName+":"+f.Type.String())
	}
	return fields
}
