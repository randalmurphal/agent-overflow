package transport

import "testing"

// What reaches an off-host client is decided by ONE gate now
// (docs/specs/remote-access.md §5). The origin partition this file used
// to freeze — `LocalOnlyMethods`, its `transitionalReachability`
// overrides, and the `preScopeTableLocalOnly` list they were held
// against — is deleted: every off-host connection names a session whose
// binding class permits it (wave 6d1 plus internal/app's
// bindingAdmitsPeer), and `AuthorizeSessionMethod` compares that
// session's grants against the method's scope on every call.
//
// The cases below pin what that gate answers for the two groups the
// override map used to hold, because those are the reachability CHANGES
// the deletion performs rather than incidental consequences of it.

// grantsFor is the scope set a session holding exactly these names has,
// in the shape SessionAuthority.Check answers.
func grantsFor(scopes ...Scope) []string {
	granted := make([]string, 0, len(scopes))
	for _, scope := range scopes {
		granted = append(granted, string(scope))
	}
	return granted
}

// workspaceContentMethods is the old override map's group 3: workspace
// content the spec places in `files:read` (observe) that this tree locked
// to loopback in 2026-05, before the scope table existed. Unlocking them
// for a session granted the scope is what `files:read` is FOR, and it is
// the deliberate reachability change the origin gate's deletion performs.
//
// Three of them read attachment bytes or per-thread review notes and
// carry `threads:read` instead; they moved with the diffs for the same
// reason and are listed with the scope each actually declares.
//
// `GetAttachmentData` is gone (wave 6b) and its successor is here in its
// place. The unlock it recorded did not change: the full-size read still
// answers a session granted `threads:read`, but what that call now returns
// is a single-use URL rather than 10 MiB of base64, and the bytes follow
// on their own connection.
var workspaceContentMethods = map[string]Scope{
	"OpenBranchBaseDiff":           ScopeFilesRead,
	"OpenWorkspaceDiff":            ScopeFilesRead,
	"OpenCommitDiff":               ScopeFilesRead,
	"GetDiffContextLines":          ScopeFilesRead,
	"VerifyEditDiffs":              ScopeFilesRead,
	"HighlightPatchWithContext":    ScopeFilesRead,
	"SearchWorkspaceFiles":         ScopeFilesRead,
	"BrowseDirectory":              ScopeThreadsOperate,
	"GetLocalImage":                ScopeFilesRead,
	"SaveLocalImage":               ScopeAttachmentsWrite,
	"SaveGitBlobImage":             ScopeAttachmentsWrite,
	"ListDiffReviewComments":       ScopeThreadsRead,
	"MintAttachmentDownloadTicket": ScopeThreadsRead,
	"GetAttachmentThumbnail":       ScopeThreadsRead,
}

// bookkeepingMutations is the old override map's group 1: thread and
// project bookkeeping that is execute-tier by any honest
// reading and was wire-reachable before the scope table existed. The
// overrides kept them reachable while "execute implies local-only" was
// the rule; with that rule gone, `threads:operate` is what carries them.
var bookkeepingMutations = []string{
	"ArchiveProject", "UnarchiveProject", "DeleteProject", "RenameProject",
	"UpdateProjectSortPositions", "ArchiveThread", "UnarchiveThread",
	"DeleteThread", "RenameThread", "PinThread", "UnpinThread",
	"SetThreadPinGroup", "MarkThreadReadShown", "MarkThreadsRead", "MarkThreadUnread", "SwitchThread",
	"CreateProposedPlanComment", "UpdateProposedPlanComment",
	"DeleteProposedPlanComment",
}

// TestWorkspaceContentAnswersASessionGrantedTheScope is the unlock,
// asserted at the gate that now decides it. A session holding the scope
// passes; one holding every OTHER declared scope is refused with the
// typed `scope_required` naming what it lacks, so the refusal is the
// grant's absence rather than the caller's address.
//
// hostPresent is false throughout: these are exactly the calls that had
// no answer for an off-host caller before this wave.
func TestWorkspaceContentAnswersASessionGrantedTheScope(t *testing.T) {
	for name, scope := range workspaceContentMethods {
		t.Run(name, func(t *testing.T) {
			if got := classify(name).Scope; got != scope {
				t.Fatalf("scope = %q, want %q; this list records what each method declares", got, scope)
			}
			if fe := AuthorizeSessionMethod(grantsFor(scope), name, CallerProof{}); fe != nil {
				t.Fatalf("a session granted %q was refused: %+v", scope, fe)
			}

			var without []Scope
			for _, other := range Scopes {
				if other != scope {
					without = append(without, other)
				}
			}
			fe := AuthorizeSessionMethod(grantsFor(without...), name, CallerProof{})
			if fe == nil {
				t.Fatalf("a session holding every scope EXCEPT %q was admitted", scope)
			}
			if fe.Code != ErrCodeScopeRequired || fe.Scope != string(scope) {
				t.Fatalf("refusal = {%s, %s}, want {%s, %s}", fe.Code, fe.Scope, ErrCodeScopeRequired, scope)
			}
		})
	}
}

// TestBookkeepingMutationsRideThreadsOperate is the same statement for
// the other group: the reachability these methods had is now a grant a
// session either holds or does not.
func TestBookkeepingMutationsRideThreadsOperate(t *testing.T) {
	for _, name := range bookkeepingMutations {
		t.Run(name, func(t *testing.T) {
			if got := classify(name).Scope; got != ScopeThreadsOperate {
				t.Fatalf("scope = %q, want %q", got, ScopeThreadsOperate)
			}
			if fe := AuthorizeSessionMethod(grantsFor(ScopeThreadsOperate), name, CallerProof{}); fe != nil {
				t.Fatalf("a session granted %q was refused: %+v", ScopeThreadsOperate, fe)
			}
			fe := AuthorizeSessionMethod(grantsFor(ScopeThreadsRead), name, CallerProof{})
			if fe == nil || fe.Code != ErrCodeScopeRequired || fe.Scope != string(ScopeThreadsOperate) {
				t.Fatalf("a read-only session got %+v, want %s naming %s", fe, ErrCodeScopeRequired, ScopeThreadsOperate)
			}
		})
	}
}

// TestHostScopedMethodsStayRefusedForEveryOffHostSession is the floor the
// deletion must not lower. `host` names a call with no remote form, no
// session may be granted it, and holding every OTHER scope changes
// nothing — otherwise deleting the origin gate would have opened the
// host surface rather than moved its key.
func TestHostScopedMethodsStayRefusedForEveryOffHostSession(t *testing.T) {
	everything := grantsFor(Scopes...)
	checked := 0
	for _, method := range GeneratedMethods {
		if method.Scope != ScopeHost {
			continue
		}
		checked++
		fe := AuthorizeSessionMethod(everything, method.Name, CallerProof{})
		if fe == nil {
			t.Errorf("%s is host-scoped and answered a session that is not on this machine", method.Name)
			continue
		}
		if fe.Code != ErrCodeScopeRequired || fe.Scope != string(ScopeHost) {
			t.Errorf("%s refusal = {%s, %s}, want {%s, %s}", method.Name, fe.Code, fe.Scope, ErrCodeScopeRequired, ScopeHost)
		}
	}
	if checked == 0 {
		t.Fatal("no host-scoped method in the generated table; this gate is asserting nothing")
	}
}

// TestStepUpMethodsRefuseAnOffHostSession — §4 puts these calls behind a
// per-call proof, and this phase the proof is host presence. They were
// local-only by derivation before; nothing about the deletion may turn a
// mandatory proof into a standing grant.
//
// A step-up method that is ALSO `host`-scoped is refused for the scope
// first, which is the stricter of the two answers and equally final, so
// both codes count as "refused" here and the case records which.
func TestStepUpMethodsRefuseAnOffHostSession(t *testing.T) {
	everything := grantsFor(Scopes...)
	for _, method := range GeneratedMethods {
		if !method.StepUp {
			continue
		}
		want := ErrCodeStepUpRequired
		if method.Scope == ScopeHost {
			want = ErrCodeScopeRequired
		}
		fe := AuthorizeSessionMethod(everything, method.Name, CallerProof{})
		if fe == nil || fe.Code != want {
			t.Errorf("%s is //ao:stepup and answered %+v for an off-host session, want %s", method.Name, fe, want)
		}
	}
}

// TestEveryGeneratedMethodCarriesADeclaredScope is the runtime-side
// half of the generator's completeness gate. methodgen refuses to emit
// an unannotated method, so this cannot fail from a missing annotation
// — what it catches is a scope that the tier table does not place,
// which would derive as local-only for a reason nobody wrote down.
func TestEveryGeneratedMethodCarriesADeclaredScope(t *testing.T) {
	for _, method := range GeneratedMethods {
		if !method.Scope.Valid() {
			t.Errorf("%s carries scope %q, which internal/transport/scopes.go does not declare", method.Name, method.Scope)
		}
	}
}

// TestStepUpMethodsAreTheSpecSet pins the step-up annotations to §4's
// list. Step-up is mandatory-or-nothing there: these are the calls that
// re-key the system or re-route every prompt, so one dropped //ao:stepup
// turns a required per-call proof into an ambient standing grant, and
// nothing else in the tree would notice.
func TestStepUpMethodsAreTheSpecSet(t *testing.T) {
	want := map[string]string{
		"OpenComputerPairing":           "opening a nearby/address pairing window that may mint one invitation",
		"MintDevicePairing":             "minting a pairing link",
		"MintOwnDevicePairing":          "personal group enrollment from a console",
		"MintOwnDevicePairingOnNetwork": "personal group enrollment on a selected network",
		"OpenOwnComputerPairing":        "nearby personal group enrollment",
		"MintDevicePairingOnNetwork":    "minting a pairing link on an explicitly selected network",
		"PairAgentComputer":             "enrolling this computer with another computer for agent commands",
		"SetNetworkSettings":            "network bind / exposure change",
		"SetProviderCustomEnvVar":       "provider custom-env write",
		"DeleteProviderCustomEnvVar":    "provider custom-env write",
		"SetThreadMcpServerEnabled":     "MCP config write",
		"SetWorkspaceMcpServerEnabled":  "MCP config write",
		"SetWSLDistroPreference":        "WSL distro preference",
		"SetWebviewGPUVsyncDisabled":    "launcher WebView2 flag write: changes how the next launch renders",
		"SetProjectWorktreeSetup":       "worktree-setup recipe write: stores argv that runs unattended on every worktree cut",
		"BeginPasskeyRegistration":      "registering a credential that admits a future caller, on the same argument as minting a pairing link",
		"MintPasskeySetupPairing":       "minting a full-access browser pairing invitation for passkey enrollment on a live passkey host",
		"RequestServiceUpdate": "replacing the code this machine runs: §7's remote update trigger, " +
			"which the spec admits precisely on the condition that it rides step-up",
		"RunProviderUpdate":         "replacing the provider CLI this machine runs, the same class of act as RequestServiceUpdate",
		"SetPushSenderCredential":   "installing the service-account key this backend wakes phones with",
		"ClearPushSenderCredential": "withdrawing it, which stops every registered phone being woken",
	}
	// FinishPasskeyRegistration is deliberately absent, and it is the one
	// omission in this table worth stating rather than inferring: it is
	// unreachable without a ceremony handle that only a step-up-proven
	// begin mints, so the registration IS proved — once, which is the
	// granularity. Its own doc comment carries the rest of the argument,
	// including why a second proof made a remote registration fail.
	got := map[string]bool{}
	for _, method := range GeneratedMethods {
		if method.StepUp {
			got[method.Name] = true
		}
	}
	for name, why := range want {
		if !got[name] {
			t.Errorf("%s lost its //ao:stepup annotation (%s, docs/specs/remote-access.md §4)", name, why)
		}
	}
	for name := range got {
		if _, ok := want[name]; !ok {
			t.Errorf("%s is annotated //ao:stepup and §4 does not list it; widen the spec set here deliberately or drop the directive", name)
		}
	}
}

// TestSessionFloorAdmitsASessionThatWasGrantedNothing — the floor is the
// method half of §6's device rule. `session` says "a live session named
// this call", which every connection this gate judges has by definition,
// so an EMPTY grant set passes and the real answer is decided past the
// gate: per key in requireSettingsTier, or by the bucket uiStateScope
// resolves for this connection and no other.
//
// hostPresent is false, because the whole point is the device that is not
// here.
func TestSessionFloorAdmitsASessionThatWasGrantedNothing(t *testing.T) {
	floored := 0
	for _, method := range GeneratedMethods {
		if method.Scope != ScopeSession {
			continue
		}
		floored++
		if fe := AuthorizeSessionMethod(nil, method.Name, CallerProof{}); fe != nil {
			t.Errorf("%s is at the session floor and refused a session holding nothing: %+v", method.Name, fe)
		}
	}
	if floored == 0 {
		t.Fatal("no method at the session floor; this gate is asserting nothing")
	}
}

// TestSessionFloorMethodsAreTheSpecSet pins WHICH methods sit at the
// floor, because the floor is the one scope that admits everybody: an
// annotation that drifted onto a method whose authority is decided by its
// NAME would be an ungated surface, and nothing else in the tree would
// notice. §6 names two — the settings patch, gated per key, and the
// ui_state read, which reaches only the calling connection's own
// bucket. §4's step-up ceremony adds two, for the reason spelled out
// beside them.
func TestSessionFloorMethodsAreTheSpecSet(t *testing.T) {
	want := map[string]string{
		"UpdateSettings":       "all three settings tiers on one method; requireSettingsTier decides per key",
		"SyncDeviceSettings":   "writes only valid TierDevice keys into the calling connection's own device bucket; never touches host or user tiers",
		"GetUIState":           "reads the calling connection's own bucket and no other",
		"GetClientPreferences": "reads the calling connection's own client-preferences blob and no other",
		"SetClientPreferences": "writes the calling connection's own bounded client-preferences blob and no other",
		// The two step-up ceremony calls. The floor is not a relaxation
		// here, it is the only scope that works: this pair is how a session
		// SATISFIES the gate that just refused it, so any grant requirement
		// would leave step-up reachable only to sessions already holding
		// something — and the calls behind step-up are the ones no standing
		// grant opens. Neither discloses anything either: the challenge is
		// random, the session is the connection's own, and the token they
		// end in requires a signature from a credential on this account.
		"BeginPasskeyStepUp":    "starts a proof for the calling connection's own session and no other",
		"FinishPasskeyStepUp":   "ends a proof for the session its own ceremony recorded, not one this call names",
		"BeginDeviceStepUp":     "starts a hardware biometric proof for the calling connection's own session and no other",
		"FinishDeviceStepUp":    "ends a hardware biometric proof for the session its own ceremony recorded, not one this call names",
		"DeviceStepUpStatus":    "reads only the calling session's own device step-up key status",
		"RemoveDeviceStepUpKey": "clears only the calling session's own device step-up key",
		"VerifyBrowserUnlock":   "consumes fresh proof for the current session without issuing credentials or changing grants",
		// The two push registrations, on the ui_state argument exactly: each
		// reaches the CALLING session's own device row and no other, because
		// the device is derived from the session rather than named by a
		// parameter. A session granted nothing still owns its own phone.
		"RegisterPushToken":           "writes the calling session's own device registration and no other",
		"UnregisterPushToken":         "deletes the calling session's own device registration and no other",
		"GetDeviceName":               "reads display metadata already advertised in bootstrap and hello",
		"GetComputerRoutes":           "reads the public route snapshot already advertised in authenticated bootstrap and hello",
		"UpdateClientDeviceName":      "changes only the calling session's device label and platform, never its identity or grants",
		"ListOwnDevices":              "returns public membership only for an admitted personal session",
		"RegisterOwnDevice":           "registers only the caller's own proven key with active-generation fencing",
		"SyncOwnDevices":              "requires the caller's independently recorded active personal membership under the mutation lock",
		"MintOwnDeviceIntroduction":   "requires active sponsor and target generations, binds redemption to the target key",
		"IntroduceOwnDevice":          "derives the recipient key from the admitted caller and uses only an active group destination",
		"AcceptOwnDeviceIntroduction": "requires personal membership and catalog-bound target identity/address/pin; target verifies this host's key",
		// Review-diff handles are connection-owned, and each records the
		// scope its Open method required; a read requires it again.
		"ReadReviewDiff":    "reads only a handle the calling connection opened, under the scope its Open required",
		"ReleaseReviewDiff": "releases only a handle the calling connection opened",
	}
	got := map[string]bool{}
	for _, method := range GeneratedMethods {
		if method.Scope == ScopeSession {
			got[method.Name] = true
		}
	}
	for name, why := range want {
		if !got[name] {
			t.Errorf("%s left the session floor (%s, docs/specs/remote-access.md §6)", name, why)
		}
	}
	for name := range got {
		if _, ok := want[name]; !ok {
			t.Errorf("%s is at the session floor and §6 does not list it; a method whose authority its NAME decides must carry that scope instead", name)
		}
	}
}

// TestSessionFloorIsNeverAGrant is the `host` rule restated for the other
// value that is not one. Nothing may put it in a grant set: it would name
// an authority the gate never reads, and a session row carrying it would
// suggest one session holds a floor another does not.
func TestSessionFloorIsNeverAGrant(t *testing.T) {
	// The floor admits with an empty grant set, so the assertion that
	// means anything is the reverse: holding it changes no OTHER answer.
	if fe := AuthorizeSessionMethod(grantsFor(ScopeSession), "OpenInEditor", CallerProof{}); fe == nil {
		t.Error("a grant set naming the session floor reached a host-scoped method")
	}
	if fe := AuthorizeSessionMethod(grantsFor(ScopeSession), "ArchiveThread", CallerProof{}); fe == nil {
		t.Error("a grant set naming the session floor reached an execute-tier method")
	}
	if ScopeSession.Tier() != TierSession {
		t.Errorf("the floor resolved to tier %d, want its own tier below observe", ScopeSession.Tier())
	}
}
