package transport

import (
	"agent-overflow/internal/buildvariant"
	"agent-overflow/internal/dispatchrefusal"
	"agent-overflow/internal/errorsx"
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"log"
	"reflect"
	"runtime/debug"
	"sort"
	"sync"
	"sync/atomic"
	"time"
)

// Dispatcher owns the registered RPC method set. The set is built once
// at startup by walking a receiver's exported methods via reflect, with
// optional skip-list filtering so methods marked //wails:ignore in source
// can stay unreachable at the wire level.
//
// Method IDs are FNV-1a 32-bit hashes of "main.App.<MethodName>". This
// matches the algorithm Wails uses internally (see pkg/application/
// bindings.go and internal/hash/fnv.go in the Wails source) so generated
// bindings calling $Call.ByID(<num>, ...args) route correctly through
// the same numeric ID without translation.
type Dispatcher struct {
	mu     sync.RWMutex
	byID   map[uint32]*Method
	byName map[string]*Method
	// lastCall is when a call last started or returned (LastCallUnixNano).
	lastCall atomic.Int64
}

// idleReportMethods are bound App calls a client makes while idle or on
// ambient window focus/visibility transitions (idle trim reports and passive
// external-file capability checks). They are not user or backend activity:
// counting them would keep app_memory_idle from firing while the window sits
// behind other apps or reports idleness on a timer. When triggered alongside
// a real user action (such as opening settings or starting dictation), those
// actions issue their own stamped RPCs.
var idleReportMethods = map[string]bool{
	"RequestWebviewMemoryTrim": true,
	"DictationSources":         true,
	"ReadAloudSource":          true,
	"GetNativeMemoryStatus":    true,
}

// LastCallUnixNano is when a method call last started or returned, in Unix
// nanoseconds, 0 before the first; methods in idleReportMethods or declared in
// RegisterOptions.NonActivity do not count. A backend with no client attached,
// or whose clients are idle, sees it stop advancing; the App's idle memory
// release waits for that. A call that runs for longer than the release's quiet
// period looks idle while it runs, which costs at most one early release.
func (d *Dispatcher) LastCallUnixNano() int64 { return d.lastCall.Load() }

// Method is the descriptor for a single registered RPC method. The
// receiver and reflect.Value are kept live so Invoke can re-enter the
// receiver without re-reflecting on each call.
type Method struct {
	Name         string
	FQN          string
	ID           uint32
	NeedsContext bool
	IsVariadic   bool
	// LocalOnly refuses the method for non-loopback peers. Set for every
	// method on a receiver registered with RegisterOptions.LocalOnly;
	// there is no per-method form.
	LocalOnly bool
	// CallerBound is the generated table's //ao:callerbound mark: the
	// method's context ends with its caller (callcontext.go).
	CallerBound bool
	fn          reflect.Value
	inputTypes  []reflect.Type
	outputTypes []reflect.Type
	// hasError records whether the last return value implements error.
	// Static per signature — precomputed at Register like NeedsContext /
	// IsVariadic so processResults doesn't re-derive it per invocation.
	hasError bool
	// reshape rewrites a successful answer (RegisterOptions.Reshape).
	reshape func(json.RawMessage) (json.RawMessage, error)
	// idleReport marks a call idleReportMethods names.
	idleReport bool
}

// RegisterOptions controls Register's filtering behavior.
type RegisterOptions struct {
	// Package is the Go package path used to compute each method's FQN
	// (e.g. "main"). Empty defaults to "main" because the production App
	// lives in package main.
	Package string

	// TypeName overrides the receiver type name used in the FQN. Empty
	// means "use the receiver's reflect.Type.Name()".
	TypeName string

	// Skip excludes methods by name. Used to honor //wails:ignore — the
	// Wails generator doesn't emit bindings for ignored methods, so the
	// runtime dispatcher must also refuse to expose them.
	Skip map[string]bool

	// AllowList, when non-nil, restricts registration to the listed
	// names. Used by methodgen to lock the dispatcher to exactly the
	// methods the binding generator emitted.
	AllowList map[string]bool

	// Reshape rewrites the encoded answer of a named method's successful
	// call, the way an older release answered it: null for a method that
	// returned only an error then, a settings snapshot without the keys it
	// lacked. Errors are unchanged. Only a harness boot standing in for an
	// older computer sets it.
	Reshape map[string]func(json.RawMessage) (json.RawMessage, error)

	// LocalOnly marks every method on this receiver as loopback-only.
	// The harness receiver registers with this set: its entire surface
	// is state injection into a boot mode that exists to be driven from
	// this machine, and it carries no `//ao:scope` annotations because
	// methodgen does not generate for it — so there is no grant a
	// session could hold that would answer for it. Refusing the whole
	// receiver off-host is the honest classification, and it is the ONLY
	// locality gate left on the dispatcher.
	LocalOnly bool

	// NonActivity names methods on this receiver that do not advance
	// LastCallUnixNano (for example, read-only harness introspection).
	NonActivity map[string]bool
}

var ctxType = reflect.TypeOf((*context.Context)(nil)).Elem()
var errType = reflect.TypeOf((*error)(nil)).Elem()

// NewDispatcher returns an empty dispatcher. Call Register to populate
// it from a receiver before serving traffic.
func NewDispatcher() *Dispatcher {
	return &Dispatcher{
		byID:   make(map[uint32]*Method),
		byName: make(map[string]*Method),
	}
}

// Register walks every exported method on receiver and adds it to the
// dispatcher, computing the FNV-1a ID against "<package>.<typeName>.<methodName>".
// Methods listed in opts.Skip or in the framework-internal exclusion set
// are filtered out; if opts.AllowList is non-nil, methods outside the
// allow list are also filtered.
//
// Returns the slice of methods actually registered, in registration
// order. Useful for tests that want to assert on the visible surface.
func (d *Dispatcher) Register(receiver any, opts RegisterOptions) ([]*Method, error) {
	if receiver == nil {
		return nil, fmt.Errorf("transport: nil receiver")
	}
	rv := reflect.ValueOf(receiver)
	rt := rv.Type()
	if rt.Kind() != reflect.Pointer {
		return nil, fmt.Errorf("transport: receiver must be a pointer, got %s", rt.Kind())
	}

	pkg := opts.Package
	if pkg == "" {
		pkg = "main"
	}
	typeName := opts.TypeName
	if typeName == "" {
		typeName = rt.Elem().Name()
	}

	d.mu.Lock()
	defer d.mu.Unlock()

	registered := make([]*Method, 0, rt.NumMethod())
	for i := range rt.NumMethod() {
		methodInfo := rt.Method(i)
		name := methodInfo.Name
		if InternalServiceMethods[name] {
			continue
		}
		if opts.Skip != nil && opts.Skip[name] {
			continue
		}
		if opts.AllowList != nil && !opts.AllowList[name] {
			continue
		}

		fqn := fmt.Sprintf("%s.%s.%s", pkg, typeName, name)
		methodValue := rv.Method(i)
		methodType := methodValue.Type()

		inputTypes := make([]reflect.Type, methodType.NumIn())
		needsCtx := false
		for j := range methodType.NumIn() {
			inputTypes[j] = methodType.In(j)
			if j == 0 && inputTypes[j].AssignableTo(ctxType) {
				needsCtx = true
			}
		}
		outputTypes := make([]reflect.Type, methodType.NumOut())
		for j := range methodType.NumOut() {
			outputTypes[j] = methodType.Out(j)
		}

		m := &Method{
			Name:         name,
			FQN:          fqn,
			ID:           fnvHash(fqn),
			NeedsContext: needsCtx,
			IsVariadic:   methodType.IsVariadic(),
			LocalOnly:    opts.LocalOnly,
			CallerBound:  classify(name).CallerBound,
			fn:           methodValue,
			inputTypes:   inputTypes,
			outputTypes:  outputTypes,
			hasError:     len(outputTypes) > 0 && outputTypes[len(outputTypes)-1].Implements(errType),
			reshape:      opts.Reshape[name],
			idleReport:   idleReportMethods[name] || opts.NonActivity[name],
		}

		if existing, ok := d.byID[m.ID]; ok {
			return nil, fmt.Errorf("transport: hash collision between %s and %s on id %d",
				existing.FQN, m.FQN, m.ID)
		}
		// Name-based dispatch shares ONE namespace across every
		// registered receiver (Resolve falls back to name when the
		// frame carries no ID), so a duplicate name would silently
		// shadow the earlier receiver's method. Refuse it the same way
		// an ID collision is refused — see AGENTS.md § "Additional
		// receivers": a second receiver must use a distinctive prefix.
		if existing, ok := d.byName[name]; ok {
			return nil, fmt.Errorf("transport: name collision between %s and %s on name %q",
				existing.FQN, m.FQN, name)
		}
		d.byID[m.ID] = m
		d.byName[name] = m
		registered = append(registered, m)
	}
	return registered, nil
}

// fnvHash matches Wails' internal/hash.Fnv: FNV-1a 32-bit over the FQN
// string. Verified against the generated frontend bindings:
// fnvHash("main.App.ArchiveProject") == 1352159878.
func fnvHash(s string) uint32 {
	h := fnv.New32a()
	_, _ = h.Write([]byte(s))
	return h.Sum32()
}

// newCorrelationID returns a short opaque token used to pair a
// wire-visible "method failed (id: <id>)" message with the full error
// text logged server-side. 8 bytes -> 64 bits of randomness, base64url
// encoded to 11 chars. Long enough to make collision-with-an-old-log
// effectively impossible inside any reasonable retention window, short
// enough that a user can read it off a toast and grep their logs.
//
// On rand.Read failure (essentially impossible — only happens if the
// kernel RNG is wedged) the ID falls back to a literal "noid" sentinel
// so the wire path still produces a well-formed message.
func newCorrelationID() string {
	var buf [8]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "noid"
	}
	return base64.RawURLEncoding.EncodeToString(buf[:])
}

// LookupID resolves a method by FNV-1a numeric ID. Returns (m, true)
// on hit, (nil, false) on miss.
func (d *Dispatcher) LookupID(id uint32) (*Method, bool) {
	d.mu.RLock()
	defer d.mu.RUnlock()
	m, ok := d.byID[id]
	return m, ok
}

// LookupName resolves a method by exported name. Returns (m, true)
// on hit, (nil, false) on miss.
func (d *Dispatcher) LookupName(name string) (*Method, bool) {
	d.mu.RLock()
	defer d.mu.RUnlock()
	m, ok := d.byName[name]
	return m, ok
}

// ResolveForOrigin is the dispatcher's entry point used by the
// connection handler: prefer ID, fall back to name, return a wire-ready
// FrameError when neither resolves. The wire message is the one sentence
// for a call this computer does not have (dispatchrefusal.Unsupported),
// which names nothing that was probed.
//
// The origin is a REQUIRED argument, never a default, and what it now
// decides is RECEIVER-level reachability only: a receiver registered
// RegisterOptions{LocalOnly} is host tooling whose whole surface is
// refused off-host (the harness's, today). The per-METHOD origin
// partition it used to consult is gone — every off-host connection
// names a session, and what that session may call is decided by
// AuthorizeSessionMethod against the method's scope (authorize.go).
//
// The refusal is ErrCodeMethodNotFound, indistinguishable from a probe
// of an unregistered method, and it happens AFTER lookup so a peer
// probing a host-tooling method gets the same shape of error whether it
// exists or not. Without that, a caller could enumerate the receiver by
// comparing response codes.
func (d *Dispatcher) ResolveForOrigin(id uint32, name string, isLoopback bool) (*Method, *FrameError) {
	var method *Method
	if id != 0 {
		if m, ok := d.LookupID(id); ok {
			method = m
		}
	}
	if method == nil && name != "" {
		if m, ok := d.LookupName(name); ok {
			method = m
		}
	}
	if method == nil {
		return nil, unsupportedCall()
	}
	if !isLoopback && method.LocalOnly {
		// Wire shape matches an unrelated method-not-found rather than a
		// distinct "forbidden" code. A probing client can't tell whether
		// the method exists on a host-tooling receiver or simply doesn't
		// exist — keeping that receiver unenumerable from off-host.
		//
		// Server-side log gives the operator visibility: the wire shape
		// stays indistinguishable from any other miss, but the log
		// records the actual method name so an admin can recognise
		// repeated probing.
		log.Printf("transport: refused %s for non-loopback peer (host-tooling receiver)", method.Name)
		return nil, unsupportedCall()
	}
	return method, nil
}

// Invoke unmarshals params, calls the method, and returns the
// JSON-serialised result. The error return distinguishes:
//
//   - ErrCodeMethodNotFound: caller used the wrong ID/name (handled by ResolveForOrigin).
//   - ErrCodeBadParams:      wire input failed to decode for a declared type.
//   - ErrCodeMethodError:    the method itself returned a non-nil error.
//   - ErrCodeTemporarilyUnavailable: the method hit a retryable deadline.
//   - ErrCodeInternal:       reflection panicked or marshaling failed.
//
// Every caller is an authenticated session that may call m, so a failure
// answers with the method's own error text and wrap chain on every origin.
// Panic values stay in the log; their frame carries only the reference.
func (d *Dispatcher) Invoke(ctx context.Context, m *Method, params []json.RawMessage) (result json.RawMessage, frameErr *FrameError) {
	defer func() {
		if r := recover(); r != nil {
			result = nil
			frameErr = panicFrameError(m, r)
		}
	}()
	results, fe := d.invokeRaw(ctx, m, params)
	if fe != nil {
		return nil, fe
	}
	return d.processResults(m, results)
}

// invokeToRPCFrame invokes m and writes its complete ServerFrame JSON
// ({"type":"rpc","id":...,"result":...}) directly into dst, avoiding
// intermediate json.Marshal slices and ServerFrame re-marshaling on the hot
// connection path. Output is byte-identical to json.Marshal(ServerFrame{Type:
// frameTypeRPC, ID: id, Result: result}).
func (d *Dispatcher) invokeToRPCFrame(ctx context.Context, m *Method, id string, params []json.RawMessage, dst *bytes.Buffer) (frameErr *FrameError) {
	defer func() {
		if r := recover(); r != nil {
			frameErr = panicFrameError(m, r)
		}
	}()
	results, fe := d.invokeRaw(ctx, m, params)
	if fe != nil {
		return fe
	}
	return d.processResultsToRPCFrame(m, id, results, dst)
}

func panicFrameError(m *Method, r any) *FrameError {
	cid := newCorrelationID()
	log.Printf("transport: panic in %s (id: %s): %v\n%s", m.FQN, cid, r, debug.Stack())
	return &FrameError{
		Code:    ErrCodeInternal,
		Message: "internal error",
		Detail:  methodErrorDetail(m, cid, nil),
	}
}

func (d *Dispatcher) invokeRaw(ctx context.Context, m *Method, params []json.RawMessage) ([]reflect.Value, *FrameError) {
	if len(params) > MaxRPCParams {
		return nil, unreadableParams(m, dispatchrefusal.CountRefusal(m.Name, MaxRPCParams, len(params), false, true))
	}
	// Every call path reaches the method here, so this is where a build
	// without remote access refuses the methods marked //ao:remote.
	if fe := refuseRemoteOnly(m.Name); fe != nil {
		return nil, fe
	}

	args, fe := d.buildArgs(methodContext(ctx, m), m, params)
	if fe != nil {
		return nil, fe
	}

	d.stampCall(m)
	// Variadic methods need CallSlice so the trailing slice argument
	// is treated as the variadic slot in one piece, not iterated. Plain
	// Call would expect each variadic element as a separate Value.
	var results []reflect.Value
	if m.IsVariadic {
		results = m.fn.CallSlice(args)
	} else {
		results = m.fn.Call(args)
	}
	d.stampCall(m)
	return results, nil
}

func (d *Dispatcher) stampCall(m *Method) {
	if !m.idleReport {
		d.lastCall.Store(time.Now().UnixNano())
	}
}

// buildArgs decodes the json-encoded params array into reflect.Values
// suitable for method.Call. When the method's first parameter is a
// context.Context, the dispatcher's ctx is injected and parameter
// indexing on the wire stays zero-based — i.e. the wire never sees the
// ctx slot.
func (d *Dispatcher) buildArgs(ctx context.Context, m *Method, params []json.RawMessage) ([]reflect.Value, *FrameError) {
	expectedParams := len(m.inputTypes)
	if m.NeedsContext {
		expectedParams--
	}

	if m.IsVariadic {
		// Variadic arity: the wire MAY send fewer params than declared
		// (the variadic slot may be empty). A larger arity is also OK —
		// extra params get folded into the variadic slice in the
		// existing param assembly logic below.
		minParams := expectedParams - 1
		if len(params) < minParams {
			return nil, unreadableParams(m, dispatchrefusal.CountRefusal(m.Name, minParams, len(params), true, false))
		}
	} else if len(params) != expectedParams {
		return nil, unreadableParams(m, dispatchrefusal.CountRefusal(m.Name, expectedParams, len(params), false, false))
	}

	args := make([]reflect.Value, 0, len(m.inputTypes))
	wireIdx := 0
	for declIdx, declType := range m.inputTypes {
		if declIdx == 0 && m.NeedsContext {
			args = append(args, reflect.ValueOf(ctx))
			continue
		}

		// Variadic slot: collect every remaining wire param as one
		// element each of the slice. We use reflect.Append into a fresh
		// slice of the variadic element type rather than allocating a
		// []json.RawMessage and decoding once because the element type
		// might not be a primitive (e.g. a struct). reflect.AppendSlice
		// handles arbitrary element kinds.
		if m.IsVariadic && declIdx == len(m.inputTypes)-1 {
			elemType := declType.Elem()
			slice := reflect.MakeSlice(declType, 0, len(params)-wireIdx)
			for ; wireIdx < len(params); wireIdx++ {
				ptr := reflect.New(elemType)
				if err := json.Unmarshal(params[wireIdx], ptr.Interface()); err != nil {
					return nil, undecodableParam(m, wireIdx, err)
				}
				slice = reflect.Append(slice, ptr.Elem())
			}
			args = append(args, slice)
			continue
		}

		ptr := reflect.New(declType)
		if err := json.Unmarshal(params[wireIdx], ptr.Interface()); err != nil {
			return nil, undecodableParam(m, wireIdx, err)
		}
		args = append(args, ptr.Elem())
		wireIdx++
	}
	return args, nil
}

// processResults converts the reflect.Value slice into a JSON-encoded
// result. Method signatures fall into four shapes:
//
//   - () : no output, returns null.
//   - (error) : nil error -> null. non-nil error -> Error frame.
//   - (T) : returns T encoded as JSON (rare in practice).
//   - (T, error) : returns T if error nil, else Error frame.
//
// Multi-return signatures (T1, T2) without a trailing error are
// returned as a JSON array. The frontend's generated bindings don't use
// those today; supporting it keeps methodgen unconstrained.
//
// A method's error answers with CallerError's code, message and chain, after
// the thread-transfer and authorization answers, and is logged under a
// correlation ID its detail carries, unless it is ordinary application
// state (CallerAnswer.Expected).
func (d *Dispatcher) processResults(m *Method, results []reflect.Value) (json.RawMessage, *FrameError) {
	results, fe := d.stripResultError(m, results)
	if fe != nil {
		return nil, fe
	}

	answer, frame := encodeResults(m, results)
	if frame != nil || m.reshape == nil {
		return answer, frame
	}
	reshaped, err := m.reshape(answer)
	if err != nil {
		return nil, loggedFailure(m, ErrCodeInternal, "internal error", m.FQN+": reshape result", err)
	}
	return reshaped, nil
}

func (d *Dispatcher) processResultsToRPCFrame(m *Method, id string, results []reflect.Value, dst *bytes.Buffer) *FrameError {
	results, fe := d.stripResultError(m, results)
	if fe != nil {
		return fe
	}
	if m.reshape != nil {
		answer, frame := encodeResults(m, results)
		if frame != nil {
			return frame
		}
		reshaped, err := m.reshape(answer)
		if err != nil {
			return loggedFailure(m, ErrCodeInternal, "internal error", m.FQN+": reshape result", err)
		}
		buf, err := json.Marshal(ServerFrame{Type: frameTypeRPC, ID: id, Result: reshaped})
		if err != nil {
			return loggedFailure(m, ErrCodeInternal, "internal error", m.FQN+": marshal reshaped frame", err)
		}
		dst.Write(buf)
		return nil
	}
	return encodeRPCResultFrame(dst, m, id, results)
}

func (d *Dispatcher) stripResultError(m *Method, results []reflect.Value) ([]reflect.Value, *FrameError) {
	if !m.hasError {
		return results, nil
	}
	errResult := results[len(results)-1]
	if !errResult.IsNil() {
		methodErr := errResult.Interface().(error)
		// Ownership is application state, independent of authorization.
		// A tiny interface keeps transport free of the store package and
		// carries only fixed prose plus the operation/owner identities.
		var transfer interface{ ThreadTransferRef() (string, string, bool) }
		if errors.As(methodErr, &transfer) {
			operationID, backendID, moved := transfer.ThreadTransferRef()
			frame := &FrameError{Code: ErrCodeThreadTransferPending, Message: "This conversation has a pending transfer. Resume or cancel it before continuing.", Transfer: &TransferRef{OperationID: operationID, BackendID: backendID}}
			if moved {
				frame.Code, frame.Message = ErrCodeThreadMoved, "This conversation moved to another computer. Open it there to continue."
			}
			return nil, frame
		}
		if frame, isAuthz := AuthzFrame(methodErr); isAuthz {
			// The method refused on its ARGUMENTS rather than failing
			// (authorize.go): a runtime mode the session may not select,
			// a host-tier settings key. Its message names the scope and
			// is the whole answer, so it goes out verbatim.
			return nil, frame
		}
		answer := CallerError(methodErr)
		frame := &FrameError{Code: answer.Code, Message: answer.Message}
		if answer.Expected {
			return nil, frame
		}
		cid := newCorrelationID()
		log.Printf("transport: %s returned error (id: %s): %v", m.FQN, cid, methodErr)
		if answer.Detailed {
			frame.Detail = &ErrorDetail{Ref: cid, Method: m.Name, At: time.Now().UnixMilli(), Chain: answer.Chain}
		}
		// The refused stop names what it would have killed. A tiny
		// interface for the same reason as the transfer ref above.
		var agents interface{ RefusedBackgroundAgents() json.RawMessage }
		if answer.Code == ErrCodeBackgroundAgentsRunning && errors.As(methodErr, &agents) {
			frame.BackgroundAgents = agents.RefusedBackgroundAgents()
		}
		// A forge rate limit says whether it kept the reserve and
		// when it lifts (forgeapi.RateLimitedError).
		var limit interface {
			RateLimitRelease() (bool, time.Time)
		}
		if answer.Code == ErrCodeForgeRateLimited && errors.As(methodErr, &limit) {
			reserve, until := limit.RateLimitRelease()
			frame.Reserve = reserve
			if !until.IsZero() {
				frame.ResumeAt = until.UTC().Format(time.RFC3339)
			}
		}
		return nil, frame
	}
	return results[:len(results)-1], nil
}

// encodeRPCResultFrame writes {"type":"rpc","id":...,"result":...} directly
// into dst using json.Encoder (HTML-escaped compact JSON, byte-identical to
// json.Marshal(ServerFrame{Type: frameTypeRPC, ID: id, Result: ...})).
func encodeRPCResultFrame(dst *bytes.Buffer, m *Method, id string, results []reflect.Value) *FrameError {
	dst.WriteString(`{"type":"rpc"`)
	if id != "" {
		dst.WriteString(`,"id":`)
		writeJSONString(dst, id)
	}
	dst.WriteString(`,"result":`)
	switch len(results) {
	case 0:
		dst.WriteString(`null`)
	case 1:
		if err := encodeCompactJSONValue(dst, results[0].Interface()); err != nil {
			return loggedFailure(m, ErrCodeInternal, "internal error", m.FQN+": marshal result", err)
		}
	default:
		out := make([]any, len(results))
		for i, r := range results {
			out[i] = r.Interface()
		}
		if err := encodeCompactJSONValue(dst, out); err != nil {
			return loggedFailure(m, ErrCodeInternal, "internal error", m.FQN+": marshal multi-result", err)
		}
	}
	dst.WriteByte('}')
	return nil
}

func encodeCompactJSONValue(dst *bytes.Buffer, v any) error {
	start := dst.Len()
	if err := json.NewEncoder(dst).Encode(v); err != nil {
		dst.Truncate(start)
		return err
	}
	// json.Encoder always appends one trailing '\n'.
	if n := dst.Len(); n > start && dst.Bytes()[n-1] == '\n' {
		dst.Truncate(n - 1)
	}
	return nil
}

func writeJSONString(dst *bytes.Buffer, s string) {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c < 0x20 || c >= 0x80 || c == '"' || c == '\\' || c == '<' || c == '>' || c == '&' {
			_ = encodeCompactJSONValue(dst, s)
			return
		}
	}
	dst.WriteByte('"')
	dst.WriteString(s)
	dst.WriteByte('"')
}

// encodeResults encodes a successful call's results, error removed.
func encodeResults(m *Method, results []reflect.Value) (json.RawMessage, *FrameError) {
	switch len(results) {
	case 0:
		return json.RawMessage(`null`), nil
	case 1:
		buf, err := json.Marshal(results[0].Interface())
		if err != nil {
			return nil, loggedFailure(m, ErrCodeInternal, "internal error", m.FQN+": marshal result", err)
		}
		return buf, nil
	default:
		out := make([]any, len(results))
		for i, r := range results {
			out[i] = r.Interface()
		}
		buf, err := json.Marshal(out)
		if err != nil {
			return nil, loggedFailure(m, ErrCodeInternal, "internal error", m.FQN+": marshal multi-result", err)
		}
		return buf, nil
	}
}

// loggedFailure logs err under a new correlation ID, prefixed by what
// failed, and answers code and message with that ID as the detail.
func loggedFailure(m *Method, code, message, what string, err error) *FrameError {
	cid := newCorrelationID()
	log.Printf("transport: %s (id: %s): %v", what, cid, err)
	return &FrameError{Code: code, Message: message, Detail: methodErrorDetail(m, cid, err)}
}

// unsupportedCall is the dispatcher's refusal of a call this computer does
// not have, or hides from this caller: one frame for both.
func unsupportedCall() *FrameError {
	return &FrameError{Code: ErrCodeMethodNotFound, Message: dispatchrefusal.Unsupported, Dispatch: dispatchrefusal.UnsupportedRefusal()}
}

// unreadableParams is the dispatcher's refusal of a call to m with the
// wrong number of arguments: what the caller's build sends and what this
// one declares differ.
func unreadableParams(m *Method, refusal *dispatchrefusal.Refusal) *FrameError {
	log.Printf("transport: refused %s: %s", m.FQN, refusal.Problem)
	return &FrameError{Code: ErrCodeBadParams, Message: dispatchrefusal.Unreadable, Dispatch: refusal}
}

// undecodableParam is the dispatcher's refusal of a call to m whose
// argument at wireIdx (0-based) did not decode. The decoder's own text can
// repeat the value refused, so it goes only to the log, under the
// reference the detail carries; the frame says what did not fit only from
// the type mismatch's fields.
func undecodableParam(m *Method, wireIdx int, err error) *FrameError {
	cid := newCorrelationID()
	log.Printf("transport: %s param %d (id: %s): %v", m.FQN, wireIdx, cid, err)
	return &FrameError{
		Code:     ErrCodeBadParams,
		Message:  dispatchrefusal.Unreadable,
		Detail:   methodErrorDetail(m, cid, nil),
		Dispatch: dispatchrefusal.DecodeRefusal(m.Name, wireIdx+1, err),
	}
}

// CallerAnswer is what a caller is told about a method's error.
type CallerAnswer struct {
	Code, Message string
	// Detailed answers carry the error's diagnostic detail, with Chain,
	// its wrap chain.
	Detailed bool
	Chain    []string
	// Expected is a failure that is ordinary application state (a missing
	// row), answered without a log line or detail.
	Expected bool
}

// CallerError is the one rule for what a caller is told about a method's
// error err: a public error's own code and message (errorsx.Public), a
// missing row as not_found, and any other error's own text under
// method_error (or the code of the sentinel it wraps), with its wrap chain.
// processResults answers a method failure with it, and an outcome method
// that answers a write whose first answer was lost uses it too, so the
// late answer says exactly what the first would have.
func CallerError(err error) CallerAnswer {
	if code, message, ok := errorsx.PublicDetails(err); ok {
		return CallerAnswer{Code: code, Message: message, Detailed: true, Chain: errorsx.Chain(err)}
	}
	if errors.Is(err, sql.ErrNoRows) {
		// Missing history is ordinary application state. Preserve that
		// verdict on every origin without exposing SQL or wrapper paths.
		return CallerAnswer{Code: ErrCodeNotFound, Message: "The requested item no longer exists.", Expected: true}
	}
	answer := CallerAnswer{Code: ErrCodeMethodError, Message: err.Error(), Detailed: true, Chain: errorsx.Chain(err)}
	switch {
	case errors.Is(err, ErrTemporarilyUnavailable):
		answer.Code = ErrCodeTemporarilyUnavailable
	case errors.Is(err, ErrAlreadyHandled):
		answer.Code, answer.Detailed, answer.Chain = ErrCodeAlreadyHandled, false, nil
	}
	return answer
}

// methodErrorDetail is the diagnostic record of m's failure logged under
// cid, with err's wrap chain when there is an error to describe.
func methodErrorDetail(m *Method, cid string, err error) *ErrorDetail {
	detail := &ErrorDetail{Ref: cid, Method: m.Name, At: time.Now().UnixMilli()}
	if err != nil {
		detail.Chain = errorsx.Chain(err)
	}
	return detail
}

// Methods returns a snapshot of registered methods sorted by FQN.
// Stable for tests and for the methodgen integrity gate.
func (d *Dispatcher) Methods() []*Method {
	d.mu.RLock()
	defer d.mu.RUnlock()
	out := make([]*Method, 0, len(d.byID))
	for _, m := range d.byID {
		out = append(out, m)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].FQN < out[j].FQN })
	return out
}

// refuseRemoteOnly answers the refusal for a method that exists only for
// remote access, in a build compiled without it (internal/buildvariant).
func refuseRemoteOnly(methodName string) *FrameError {
	if buildvariant.RemoteAccess || !classify(methodName).Remote {
		return nil
	}
	return &FrameError{Code: ErrCodeMethodError, Message: buildvariant.ErrRemoteAccessUnavailable.Error()}
}
