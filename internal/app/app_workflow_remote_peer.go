package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"path/filepath"

	"github.com/google/uuid"

	"agent-overflow/internal/attachedbackends"
	"agent-overflow/internal/errorsx"
	"agent-overflow/internal/rpcclient"
	"agent-overflow/internal/transport"
	"agent-overflow/internal/workflowhost"
)

// workflowRemotePeer is the initiating half's reach to paired computers: the
// workflow runner's RemotePeer over attachedbackends' workflow surface. Every
// failure is classified by what the runner may assume about it: never sent,
// refused, too old, or possibly received.
type workflowRemotePeer struct {
	app *App
	// hold replaces the paired connection, for a test standing two Apps
	// side by side; nil uses attachedbackends' workflow surface.
	hold func(ctx context.Context, computerID string, use func(attachedbackends.PeerCall) error) error
}

func (p workflowRemotePeer) holdPeer(ctx context.Context, computerID string, use func(attachedbackends.PeerCall) error) error {
	if p.hold != nil {
		return p.hold(ctx, computerID, use)
	}
	if p.app.backends == nil {
		return &workflowhost.RemoteCallError{Kind: workflowhost.RemoteNotSent, Message: "no paired computers are loaded on this computer"}
	}
	return p.app.backends.HoldWorkflowPeer(ctx, computerID, use)
}

var _ workflowhost.RemotePeer = workflowRemotePeer{}

func (p workflowRemotePeer) LocalComputerID() string {
	id, _ := p.app.backendIdentity()
	return id
}

func (p workflowRemotePeer) ComputerName(computerID string) string {
	if name := p.app.remoteComputerNames()[computerID]; name != "" {
		return name
	}
	return "computer " + computerID
}

func (p workflowRemotePeer) RepositoryID(_ context.Context, projectPath string) (string, error) {
	project, err := p.app.store.GetProjectByPath(filepath.Clean(projectPath))
	if err != nil {
		return "", err
	}
	if project.IdentityError != "" {
		return "", nil
	}
	return project.RepositoryID, nil
}

func (p workflowRemotePeer) call(ctx context.Context, computerID, method string, result any, params ...any) error {
	return classifyWorkflowPeerError(p.holdPeer(ctx, computerID, func(call attachedbackends.PeerCall) error {
		return call(ctx, method, result, params...)
	}))
}

func (p workflowRemotePeer) Dispatch(ctx context.Context, computerID string, request workflowhost.RemoteDispatchRequest) (workflowhost.RemoteDispatchReply, error) {
	var reply workflowhost.RemoteDispatchReply
	err := p.call(ctx, computerID, "WorkflowRemoteDispatch", &reply, request)
	return reply, err
}

func (p workflowRemotePeer) Status(ctx context.Context, computerID, dispatchID string) (workflowhost.RemoteReceipt, error) {
	var receipt workflowhost.RemoteReceipt
	err := p.call(ctx, computerID, "WorkflowRemoteStatus", &receipt, dispatchID)
	return receipt, err
}

func (p workflowRemotePeer) Stop(ctx context.Context, computerID, dispatchID string) (workflowhost.RemoteReceipt, error) {
	var receipt workflowhost.RemoteReceipt
	err := p.call(ctx, computerID, "WorkflowRemoteStop", &receipt, dispatchID)
	return receipt, err
}

func (p workflowRemotePeer) Collect(ctx context.Context, computerID, dispatchID string) (workflowhost.RemoteCollectResult, error) {
	var result workflowhost.RemoteCollectResult
	err := p.call(ctx, computerID, "WorkflowRemoteCollect", &result, dispatchID)
	return result, err
}

// SendObjects uploads a pack in chunks on one held connection. A chunk whose
// answer is lost is sent once more: the destination acknowledges a chunk it
// already holds without writing it twice.
func (p workflowRemotePeer) SendObjects(ctx context.Context, computerID, repositoryID string, pack io.Reader) error {
	upload := uuid.NewString()
	digest := sha256.New()
	buffer := make([]byte, workflowRemoteChunkBytes)
	var offset int64
	err := p.holdPeer(ctx, computerID, func(call attachedbackends.PeerCall) error {
		send := func(chunk WorkflowRemoteObjectChunk) error {
			var ack WorkflowRemoteObjectAck
			err := call(ctx, "WorkflowRemoteObjects", &ack, chunk)
			if attachedbackends.Unanswered(err) && ctx.Err() == nil {
				err = call(ctx, "WorkflowRemoteObjects", &ack, chunk)
			}
			if err == nil && ack.Received != chunk.Offset+int64(len(chunk.Data)) {
				return fmt.Errorf("the destination holds %d bytes of the upload, not %d", ack.Received, chunk.Offset+int64(len(chunk.Data)))
			}
			return err
		}
		for {
			n, readErr := io.ReadFull(pack, buffer)
			if n > 0 {
				digest.Write(buffer[:n])
				if err := send(WorkflowRemoteObjectChunk{RepositoryID: repositoryID, Upload: upload, Offset: offset, Data: buffer[:n]}); err != nil {
					return err
				}
				offset += int64(n)
			}
			if errors.Is(readErr, io.EOF) || errors.Is(readErr, io.ErrUnexpectedEOF) {
				break
			}
			if readErr != nil {
				return &workflowhost.RemoteCallError{Kind: workflowhost.RemoteNotSent, Message: "read the committed input pack: " + readErr.Error(), Err: readErr}
			}
		}
		return send(WorkflowRemoteObjectChunk{RepositoryID: repositoryID, Upload: upload, Offset: offset,
			Final: true, Size: offset, SHA256: hex.EncodeToString(digest.Sum(nil))})
	})
	return classifyWorkflowPeerError(err)
}

func (p workflowRemotePeer) FetchObjects(ctx context.Context, computerID, dispatchID string, haves []string, into io.Writer) error {
	_, err := p.download(ctx, computerID, WorkflowRemoteDownloadRequest{DispatchID: dispatchID, Kind: workflowRemoteDownloadObjects, Haves: haves}, into)
	return err
}

func (p workflowRemotePeer) FetchArtifact(ctx context.Context, computerID, dispatchID, name string, into io.Writer) (workflowhost.RemoteArtifact, error) {
	return p.download(ctx, computerID, WorkflowRemoteDownloadRequest{DispatchID: dispatchID, Kind: workflowRemoteDownloadArtifact, Name: name}, into)
}

// download reads one file chunk by chunk on one held connection and verifies
// the whole against the size and digest every chunk announces.
func (p workflowRemotePeer) download(ctx context.Context, computerID string, request WorkflowRemoteDownloadRequest, into io.Writer) (workflowhost.RemoteArtifact, error) {
	digest := sha256.New()
	var announced WorkflowRemoteChunk
	err := p.holdPeer(ctx, computerID, func(call attachedbackends.PeerCall) error {
		for {
			var chunk WorkflowRemoteChunk
			err := call(ctx, "WorkflowRemoteDownload", &chunk, request)
			if attachedbackends.Unanswered(err) && ctx.Err() == nil {
				err = call(ctx, "WorkflowRemoteDownload", &chunk, request)
			}
			if err != nil {
				return err
			}
			if request.Offset == 0 {
				announced = chunk
			} else if chunk.Size != announced.Size || chunk.SHA256 != announced.SHA256 {
				return errors.New("the file changed on the destination during the download")
			}
			if int64(len(chunk.Data)) > announced.Size-request.Offset || (len(chunk.Data) == 0 && request.Offset < announced.Size) {
				return errors.New("the destination sent a chunk that does not fit the file")
			}
			digest.Write(chunk.Data)
			if _, err := into.Write(chunk.Data); err != nil {
				return &workflowhost.RemoteCallError{Kind: workflowhost.RemoteNotSent, Message: "write the download: " + err.Error(), Err: err}
			}
			request.Offset += int64(len(chunk.Data))
			if request.Offset >= announced.Size {
				break
			}
		}
		if hex.EncodeToString(digest.Sum(nil)) != announced.SHA256 {
			return errors.New("the download does not match the digest the destination announced")
		}
		return nil
	})
	return workflowhost.RemoteArtifact{Name: request.Name, Size: announced.Size, SHA256: announced.SHA256}, classifyWorkflowPeerError(err)
}

// classifyWorkflowPeerError says what the runner may assume about a failed
// call.
func classifyWorkflowPeerError(err error) error {
	if err == nil {
		return nil
	}
	var classified *workflowhost.RemoteCallError
	if errors.As(err, &classified) {
		return err
	}
	message, code := err.Error(), ""
	if publicCode, public, ok := errorsx.PublicDetails(err); ok {
		message, code = public, publicCode
	}
	if mismatch, ok := transport.AsProtocolMismatch(err); ok {
		if mismatch.Compatibility == transport.ProtocolPeerOutdated {
			return &workflowhost.RemoteCallError{Kind: workflowhost.RemoteUnsupported, Message: message, Err: err}
		}
		return &workflowhost.RemoteCallError{Kind: workflowhost.RemoteRefused, Code: "protocol_mismatch", Message: message, Err: err}
	}
	if rpcclient.NotSent(err) && (code == "remote_not_paired" || code == "remote_pairing_expired") {
		return &workflowhost.RemoteCallError{Kind: workflowhost.RemoteNotPaired, Code: code, Message: message, Err: err}
	}
	var answered *rpcclient.Error
	if errors.As(err, &answered) {
		if answered.Code == "method_not_found" {
			return &workflowhost.RemoteCallError{Kind: workflowhost.RemoteUnsupported, Code: answered.Code, Message: answered.Error(), Err: err}
		}
		return &workflowhost.RemoteCallError{Kind: workflowhost.RemoteRefused, Code: answered.Code, Message: answered.Error(), Err: err}
	}
	if rpcclient.NotSent(err) {
		return &workflowhost.RemoteCallError{Kind: workflowhost.RemoteNotSent, Message: message, Err: err}
	}
	return &workflowhost.RemoteCallError{Kind: workflowhost.RemoteUnanswered, Message: message, Err: err}
}
