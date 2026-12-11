package app

import (
	"context"
	"encoding/json"
	"reflect"
	"slices"
	"testing"

	"agent-overflow/internal/transport"
)

// TestBridgeRPCGoldenContract pins every //ao:bridge RPC's full MethodMeta,
// Go method signature on *App, and serialized JSON field tags + Go types.
//
// Bridge methods are the ONLY RPCs allowed across a ProtocolVersion mismatch
// (peer-outdated update and step-up flows; docs/specs/remote-access.md §9).
// Changing a bridge method's Wails ID, scope, route, budget, parameter types,
// return types, or serialized field tags/types breaks cross-version recovery
// and must be a deliberate, reviewed update to this golden contract.
func TestBridgeRPCGoldenContract(t *testing.T) {
	t.Parallel()

	rawJSON := reflect.TypeFor[json.RawMessage]().String()

	type wantMethod struct {
		meta transport.MethodMeta
		in   []string
		out  []string
	}

	wantMethods := []wantMethod{
		{
			meta: transport.MethodMeta{Name: "BeginDeviceStepUp", ID: 1636383463, Scope: "session", Route: "home", Remote: true, Bridge: true},
			in:   []string{"context.Context"},
			out:  []string{"app.DeviceStepUpChallengeResult", "error"},
		},
		{
			meta: transport.MethodMeta{Name: "BeginPasskeyStepUp", ID: 3214812657, Scope: "session", Route: "home", Bridge: true},
			in:   []string{"context.Context"},
			out:  []string{"app.PasskeyChallengeResult", "error"},
		},
		{
			meta: transport.MethodMeta{Name: "CancelServiceUpdate", ID: 3773103567, Scope: "access:admin", Route: "selected", Bridge: true},
			in:   []string{},
			out:  []string{"error"},
		},
		{
			meta: transport.MethodMeta{Name: "CheckServiceUpdate", ID: 639991547, Scope: "access:admin", Route: "selected", Bridge: true},
			in:   []string{"context.Context"},
			out:  []string{"app.ServiceUpdateStatus", "error"},
		},
		{
			meta: transport.MethodMeta{Name: "CloseTerminalsForUpdate", ID: 2458746978, Scope: "access:admin", Route: "selected", Bridge: true},
			in:   []string{"context.Context"},
			out:  []string{"int", "error"},
		},
		{
			meta: transport.MethodMeta{Name: "DeviceStepUpStatus", ID: 3310838678, Scope: "session", Route: "home", Remote: true, Bridge: true},
			in:   []string{"context.Context"},
			out:  []string{"app.DeviceStepUpStatusResult", "error"},
		},
		{
			meta: transport.MethodMeta{Name: "FinishDeviceStepUp", ID: 1264610035, Scope: "session", Route: "home", Remote: true, Bridge: true},
			in:   []string{"context.Context", "string", "string"},
			out:  []string{"app.PasskeyStepUpGrant", "error"},
		},
		{
			meta: transport.MethodMeta{Name: "FinishPasskeyStepUp", ID: 1569276637, Scope: "session", Route: "home", Bridge: true},
			in:   []string{"context.Context", "string", rawJSON},
			out:  []string{"app.PasskeyStepUpGrant", "error"},
		},
		{
			meta: transport.MethodMeta{Name: "GetServiceUpdateStatus", ID: 2230314013, Scope: "access:admin", Route: "selected", Bridge: true},
			in:   []string{},
			out:  []string{"app.ServiceUpdateStatus", "error"},
		},
		{
			meta: transport.MethodMeta{Name: "ListServiceReleases", ID: 4211718354, Scope: "access:admin", Route: "selected", Bridge: true},
			in:   []string{},
			out:  []string{"[]appupdate.ReleaseSummary", "error"},
		},
		{
			meta: transport.MethodMeta{Name: "RequestServiceUpdate", ID: 3093237072, Scope: "access:admin", Route: "selected", StepUp: true, Remote: true, Bridge: true},
			in:   []string{"context.Context", "string"},
			out:  []string{"error"},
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
	rawJSONType := reflect.TypeFor[json.RawMessage]()
	wireStructs := make(map[string]reflect.Type)
	var collectStructs func(reflect.Type)
	collectStructs = func(rt reflect.Type) {
		if rt == rawJSONType {
			return
		}
		for rt.Kind() == reflect.Pointer || rt.Kind() == reflect.Slice || rt.Kind() == reflect.Array || rt.Kind() == reflect.Map {
			if rt == rawJSONType {
				return
			}
			rt = rt.Elem()
		}
		if rt.Kind() != reflect.Struct {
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
		meta, ok := gotBridge[want.meta.Name]
		if !ok {
			t.Errorf("bridge method %s missing from transport.GeneratedMethods", want.meta.Name)
			continue
		}
		if meta != want.meta {
			t.Errorf("%s MethodMeta changed:\n got: %+v\nwant: %+v", want.meta.Name, meta, want.meta)
		}

		method, exists := appType.MethodByName(want.meta.Name)
		if !exists {
			t.Errorf("*App is missing bridge method %s", want.meta.Name)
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
			t.Errorf("%s params = %v, want %v", want.meta.Name, gotIn, want.in)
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
			t.Errorf("%s returns = %v, want %v", want.meta.Name, gotOut, want.out)
		}
	}

	// Pin the full JSON tag (including options like omitempty / string) and Go
	// type of every struct returned or accepted by a //ao:bridge method.
	// ServiceUpdateStatus and ServiceUpdateOutcome are also the wire payloads
	// of the two bridge event channels (service:update-status, service:update-outcome).
	wantWireFields := map[string][]string{
		"app.DeviceStepUpChallengeResult": {
			"ceremonyId:string",
			"challenge:string",
			"expiresAtMs:int64",
		},
		"app.DeviceStepUpStatusResult": {
			"enrolled:bool",
			"keyLevel,omitempty:string",
			"enrolledAtMs,omitempty:int64",
			"publicKeyThumbprint,omitempty:string",
			"canEnroll:bool",
			"pendingEnrollmentCeremonyIds:[]string",
			"pendingEnrollmentCeremoniesAuthoritative,omitempty:bool",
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
			"target,omitempty:string",
			"reason,omitempty:string",
		},
		"app.ServiceUpdateStatus": {
			"supervised:bool",
			"remoteUpdatable:bool",
			"available:bool",
			"currentVersion:string",
			"latestVersion,omitempty:string",
			"latestTag,omitempty:string",
			"phase:string",
			"cancelable,omitempty:bool",
			"waitingFor,omitempty:string",
			"waitingKind,omitempty:string",
			"targetTag,omitempty:string",
			"targetVersion,omitempty:string",
			"updateId,omitempty:string",
			"written,omitempty:int64",
			"total,omitempty:int64",
			"error,omitempty:string",
			"unavailable,omitempty:string",
			"lastOutcome,omitempty:*app.ServiceUpdateOutcome",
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
			"notes,omitempty:string",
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
		spec := tag
		if spec == "" {
			spec = f.Name
		}
		fields = append(fields, spec+":"+f.Type.String())
	}
	return fields
}
