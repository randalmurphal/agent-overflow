package attachedbackends

import (
	"context"
	"errors"

	"agent-overflow/internal/entityid"
	"agent-overflow/internal/errorsx"
	"agent-overflow/internal/rpcclient"
	"agent-overflow/internal/transport"
)

// workflowPeerMethods is the whole surface a workflow run reaches on a paired
// computer an element is placed on. It is separate from the agent command and
// thread tool surfaces because it carries different authority: the
// destination runs the element under its own policy, authorizing every call
// against the authenticated device's scopes.
var workflowPeerMethods = map[string]struct{}{
	"WorkflowRemoteDispatch": {}, "WorkflowRemoteStatus": {}, "WorkflowRemoteStop": {},
	"WorkflowRemoteCollect": {}, "WorkflowRemoteObjects": {}, "WorkflowRemoteDownload": {},
}

// HoldWorkflowPeer runs use with calls that share one connection to a
// computer advertising transport.CapabilityWorkflowRemote, as the chunks of
// one object pack do. A computer without the capability is refused before
// anything is sent (Unsupported).
//
// There is no originating opt-in. The person who starts a run chose the
// workflow, and its elements are the same work they would run here; what a
// paired computer may run is the destination's decision, made against the
// pairing's scopes on every call.
func (m *Manager) HoldWorkflowPeer(ctx context.Context, id string, use func(PeerCall) error) error {
	if !entityid.Valid(id) {
		return rpcclient.NotSentError{Err: errorsx.Public("workflow_remote_invalid_computer", "The element names a computer that is not a computer ID.", nil)}
	}
	_, err := m.holdPeer(ctx, id, transport.CapabilityWorkflowRemote, "", nil, func(call PeerCall) error {
		return use(func(ctx context.Context, method string, result any, params ...any) error {
			if _, ok := workflowPeerMethods[method]; !ok {
				return rpcclient.NotSentError{Err: errors.New("this method is not available to remote workflow execution")}
			}
			return call(ctx, method, result, params...)
		})
	})
	return err
}

// CallWorkflowPeer makes one call on the remote workflow surface.
func (m *Manager) CallWorkflowPeer(ctx context.Context, id, method string, result any, params ...any) error {
	return m.HoldWorkflowPeer(ctx, id, func(call PeerCall) error { return call(ctx, method, result, params...) })
}
