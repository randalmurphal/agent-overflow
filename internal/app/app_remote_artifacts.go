package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	"agent-overflow/internal/attachedbackends"
	"agent-overflow/internal/errorsx"
	"agent-overflow/internal/remotejobs"
)

const remoteArtifactMaxBytes int64 = 1 << 30
const remoteArtifactChunkBytes = 256 << 10

// agentRemoteFetchBudget bounds a whole artifact or log fetch: up to
// remoteArtifactMaxBytes copied in remoteArtifactChunkBytes calls.
const agentRemoteFetchBudget = 20 * time.Minute

type RemoteArtifactRequest struct {
	Path   string `json:"path"`
	Offset int64  `json:"offset"`
	Stamp  string `json:"stamp,omitempty"`
}
type RemoteArtifactChunk struct {
	Data           []byte `json:"data"`
	Name           string `json:"name"`
	Size           int64  `json:"size"`
	Stamp          string `json:"stamp"`
	SHA256         string `json:"sha256,omitempty"`
	SourceThreadID string `json:"sourceThreadId"`
	// Log describes a fetched command log; file artifacts leave it nil.
	Log *remotejobs.LogInfo `json:"log,omitempty"`
}
type RemoteArtifact struct {
	Path       string `json:"path"`
	Name       string `json:"name"`
	Size       int64  `json:"size"`
	SHA256     string `json:"sha256"`
	ComputerID string `json:"computerId"`
	RequestID  string `json:"requestId"`
}

// RemoteCommandArtifact reads a single regular file confined to the original
// job workspace. The receipt's authenticated owner can retrieve results after
// disabling new jobs. No provider state or filesystem write is involved.
//
//ao:scope terminal:operate
//ao:route selected
//ao:callerbound
func (a *App) RemoteCommandArtifact(ctx context.Context, id string, request RemoteArtifactRequest) (RemoteArtifactChunk, error) {
	job, err := a.RemoteCommandStatus(ctx, id)
	if err != nil {
		return RemoteArtifactChunk{}, err
	}
	result, err := readRemoteArtifactChunk(ctx, job.Workspace, request, "")
	result.SourceThreadID = job.SourceThreadID
	return result, err
}

// readRemoteArtifactChunk reads one chunk of a file under workspace. The
// first chunk carries the file's digest: recorded, the digest a render took
// of a file this computer wrote, when the request pins the stamp the render
// recorded beside it, or else one read of the file as it is now.
func readRemoteArtifactChunk(ctx context.Context, workspace string, request RemoteArtifactRequest, recorded string) (RemoteArtifactChunk, error) {
	fail := func(code, message string, err error) (RemoteArtifactChunk, error) {
		return RemoteArtifactChunk{}, errorsx.Public(code, message, err)
	}
	if err := ctx.Err(); err != nil {
		return fail("remote_artifact_canceled", "Artifact retrieval was canceled; no complete local copy was published.", err)
	}
	name := request.Path
	if filepath.IsAbs(name) {
		var err error
		name, err = filepath.Rel(workspace, name)
		if err != nil {
			return fail("remote_artifact_path", "Choose a file inside the command's original workspace.", err)
		}
	}
	if !filepath.IsLocal(name) || name == "." || strings.ContainsRune(name, 0) || len(name) > 32768 {
		return fail("remote_artifact_path", "Choose a relative file path inside the command's original workspace.", nil)
	}
	if request.Offset < 0 || request.Offset > remoteArtifactMaxBytes || (request.Offset > 0 && request.Stamp == "") {
		return fail("remote_artifact_transfer", "Artifact retrieval lost its transfer position. Retry remote_fetch_artifact for the same file; if this repeats, update both computers.", nil)
	}
	root, err := os.OpenRoot(workspace)
	if err != nil {
		return fail("remote_artifact_workspace", "The command's original workspace is unavailable. Restore or mount it on the destination before retrieving this artifact.", err)
	}
	defer closeRemoteArtifactSource(root, "workspace root")
	file, err := openRemoteArtifact(root, name)
	if err != nil {
		return fail("remote_artifact_unavailable", "The artifact could not be opened. Check that the file exists, is readable, and that symlinks stay inside the command's original workspace.", err)
	}
	defer closeRemoteArtifactSource(file, name)
	info, err := file.Stat()
	if err != nil {
		return fail("remote_artifact_unavailable", "The artifact could not be inspected on the destination. Retry when the file is stable and readable.", err)
	}
	if !info.Mode().IsRegular() {
		return fail("remote_artifact_type", "Only regular files can be retrieved; directories, devices, and pipes are not artifacts.", nil)
	}
	if info.Size() > remoteArtifactMaxBytes {
		return fail("remote_artifact_too_large", "The artifact exceeds the 1 GiB transfer limit. Select a smaller report or split the file explicitly on the destination.", nil)
	}
	stamp := remoteArtifactStamp(info)
	changed := func() (RemoteArtifactChunk, error) {
		return fail("remote_artifact_changed", "The artifact changed during retrieval. Wait for its writer to finish, then retrieve it again; no complete local copy was published.", nil)
	}
	if request.Offset > info.Size() || (request.Stamp != "" && request.Stamp != stamp) {
		return changed()
	}
	result := RemoteArtifactChunk{Name: filepath.Base(name), Size: info.Size(), Stamp: stamp}
	switch {
	case request.Offset != 0:
	case recorded != "" && request.Stamp != "":
		result.SHA256 = recorded
	default:
		hash := sha256.New()
		// Compute once, streamed. The receiver verifies the finished copy against
		// this digest, so a writer restoring timestamps cannot create a mixed file.
		if _, err = io.Copy(hash, &remoteArtifactReader{ctx: ctx, reader: io.NewSectionReader(file, 0, info.Size())}); err != nil {
			return fail("remote_artifact_read", "Reading the artifact failed. Retry when the destination and file are available.", err)
		}
		result.SHA256 = hex.EncodeToString(hash.Sum(nil))
	}
	length := min(int64(remoteArtifactChunkBytes), info.Size()-request.Offset)
	result.Data = make([]byte, int(length))
	if _, err = file.ReadAt(result.Data, request.Offset); err != nil {
		return changed()
	}
	after, err := file.Stat()
	if err != nil || remoteArtifactStamp(after) != stamp {
		return changed()
	}
	return result, nil
}

// closeRemoteArtifactSource closes a handle an artifact chunk was read
// through. The chunk is already read when it closes, so a close failure is
// logged rather than failing the chunk.
func closeRemoteArtifactSource(source io.Closer, what string) {
	if err := source.Close(); err != nil {
		log.Printf("app: close remote artifact %s: %v", what, err)
	}
}

func remoteArtifactStamp(info os.FileInfo) string {
	sum := sha256.Sum256(fmt.Appendf(nil, "%d:%d:%d", info.Size(), info.ModTime().UnixNano(), info.Mode()))
	return hex.EncodeToString(sum[:])
}

type remoteArtifactReader struct {
	ctx    context.Context
	reader io.Reader
}

func (r *remoteArtifactReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.reader.Read(p)
}

// AgentRemoteFetchArtifact copies one destination artifact into this computer's
// private artifact directory. Only the final verified path reaches the agent.
//
// The ao-remote-tools MCP server calls it in-process (app_remote_mcp.go);
// it is no wire method.
//
//wails:ignore
func (a *App) AgentRemoteFetchArtifact(ctx context.Context, computerID, id, path string) (RemoteArtifact, error) {
	// One call per chunk on one held connection, so the fetch as a whole runs
	// within its budget.
	ctx, cancel := withinBudget(ctx, budgetExceeded{doing: "Fetching the artifact", budget: agentRemoteFetchBudget})
	defer cancel()
	job, err := a.AgentRemoteStatus(ctx, computerID, id)
	if err != nil {
		return RemoteArtifact{}, err
	}
	if a.configDir == "" {
		return RemoteArtifact{}, errorsx.Public("remote_artifact_storage", "Local artifact storage is not ready. Wait for Agent Overflow startup to finish.", nil)
	}
	var result RemoteArtifact
	err = a.backends.HoldAgentPeer(ctx, computerID, func(call attachedbackends.PeerCall) error {
		var err error
		result, err = receiveRemoteArtifact(ctx, filepath.Join(a.configDir, "remote-artifacts"), path, job.SourceThreadID, artifactAnnouncement{},
			heldChunkRead(call, "RemoteCommandArtifact", id, nil))
		return err
	})
	if err != nil {
		return RemoteArtifact{}, a.remoteOperationError("fetch artifact", computerID, id, budgetError(ctx, err))
	}
	result.ComputerID, result.RequestID = computerID, id
	return result, nil
}

// heldChunkRead reads a job's artifact chunk by chunk on one held
// connection to its computer; got, when set, sees each chunk that arrived.
// A chunk read is safe to send again, and a held connection skips the
// liveness check a pooled one gets, so one that died between chunks costs a
// second attempt rather than the copy.
func heldChunkRead(call attachedbackends.PeerCall, method, id string, got func(RemoteArtifactChunk)) func(context.Context, RemoteArtifactRequest) (RemoteArtifactChunk, error) {
	readOnce := func(ctx context.Context, request RemoteArtifactRequest) (RemoteArtifactChunk, error) {
		ctx, cancel := context.WithTimeout(ctx, time.Minute)
		defer cancel()
		var chunk RemoteArtifactChunk
		err := call(ctx, method, &chunk, id, request)
		return chunk, err
	}
	return func(ctx context.Context, request RemoteArtifactRequest) (RemoteArtifactChunk, error) {
		chunk, err := readOnce(ctx, request)
		if attachedbackends.Unanswered(err) {
			chunk, err = readOnce(ctx, request)
		}
		if err == nil && got != nil {
			got(chunk)
		}
		return chunk, err
	}
}

// artifactAnnouncement is the size and digest a copy was promised before
// its first chunk, as an export's render reports them. A command artifact
// has none: its first chunk announces them.
type artifactAnnouncement struct {
	Size   int64
	SHA256 string
}

// receiveRemoteArtifact copies a file chunk by chunk into a private
// directory and publishes it once its digest matches the announcement, or,
// without one, the digest the first chunk carried.
func receiveRemoteArtifact(ctx context.Context, directory, path, threadID string, announced artifactAnnouncement, read func(context.Context, RemoteArtifactRequest) (RemoteArtifactChunk, error)) (result RemoteArtifact, err error) {
	// Create a private, unique directory: final rename cannot replace a previous
	// download or user file, and cancellation removes every partial byte.
	if err = os.MkdirAll(directory, 0o700); err != nil {
		return result, err
	}
	staging, err := os.MkdirTemp(directory, "artifact-")
	if err != nil {
		return result, err
	}
	complete := false
	defer func() {
		if !complete {
			_ = os.RemoveAll(staging)
		}
	}()
	output, err := os.OpenFile(filepath.Join(staging, ".partial"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return result, err
	}
	// The success path closes output before publishing it; this closes it
	// on every failure path, whose own error is the one returned.
	defer func() {
		if err := output.Close(); err != nil && !errors.Is(err, os.ErrClosed) {
			log.Printf("app: close partial artifact %s: %v", output.Name(), err)
		}
	}()
	hash := sha256.New()
	request := RemoteArtifactRequest{Path: path}
	var expected RemoteArtifactChunk
	for {
		if err = ctx.Err(); err != nil {
			return result, err
		}
		chunk, readErr := read(ctx, request)
		if readErr != nil {
			return result, readErr
		}
		if chunk.SourceThreadID != threadID {
			return result, errorsx.Public("remote_wrong_conversation", "This artifact belongs to another conversation. Retrieve it from the conversation that submitted its job.", nil)
		}
		if request.Offset == 0 {
			if announced.SHA256 != "" {
				if chunk.Size != announced.Size {
					return result, errorsx.Public("remote_artifact_changed", "The destination returned an inconsistent artifact. Wait for its writer to finish and retrieve it again.", nil)
				}
				chunk.SHA256 = announced.SHA256
			}
			digest, decodeErr := hex.DecodeString(chunk.SHA256)
			if chunk.Size < 0 || chunk.Size > remoteArtifactMaxBytes || decodeErr != nil || len(digest) != sha256.Size || chunk.Stamp == "" || !filepath.IsLocal(chunk.Name) || filepath.Base(chunk.Name) != chunk.Name || chunk.Name == ".partial" {
				return result, errors.New("destination returned invalid artifact metadata")
			}
			expected = chunk
			expected.Data = nil
			request.Stamp = chunk.Stamp
		}
		remaining := expected.Size - request.Offset
		if chunk.Stamp != expected.Stamp || chunk.Size != expected.Size || chunk.Name != expected.Name || int64(len(chunk.Data)) != min(int64(remoteArtifactChunkBytes), remaining) {
			return result, errorsx.Public("remote_artifact_changed", "The destination returned an inconsistent artifact. Wait for its writer to finish and retrieve it again.", nil)
		}
		if _, err = output.Write(chunk.Data); err != nil {
			return result, err
		}
		_, _ = hash.Write(chunk.Data)
		request.Offset += int64(len(chunk.Data))
		if request.Offset == expected.Size {
			break
		}
	}
	digest := hex.EncodeToString(hash.Sum(nil))
	if digest != expected.SHA256 {
		return result, errorsx.Public("remote_artifact_changed", "The artifact changed during retrieval. No complete local copy was published. Wait for the writer to finish, then retrieve it again.", nil)
	}
	if err = ctx.Err(); err != nil {
		return result, err
	}
	if err = output.Sync(); err != nil {
		return result, err
	}
	if err = output.Close(); err != nil {
		return result, err
	}
	final := filepath.Join(staging, expected.Name)
	if err = os.Rename(output.Name(), final); err != nil {
		return result, err
	}
	complete = true
	return RemoteArtifact{Path: final, Name: expected.Name, Size: expected.Size, SHA256: digest}, nil
}

// RemoteCommandLogArtifact serves a finished command's retained log through
// the artifact chunk protocol. The receipt owner authorizes it; the log's
// fixed size, retention metadata and digest replace a file's stat stamp.
//
//ao:scope terminal:operate
//ao:route selected
//ao:callerbound
func (a *App) RemoteCommandLogArtifact(ctx context.Context, id string, request RemoteArtifactRequest) (RemoteArtifactChunk, error) {
	if a.remoteJobs == nil {
		return RemoteArtifactChunk{}, errorsx.Public("remote_not_ready", "Remote commands are not ready on this computer.", nil)
	}
	owner, err := a.remoteCommandOwner(ctx)
	if err != nil {
		return RemoteArtifactChunk{}, err
	}
	saved, err := a.remoteJobs.OpenSettledLog(owner, id)
	if err != nil {
		return RemoteArtifactChunk{}, err
	}
	defer closeRemoteArtifactSource(saved, "settled log "+id)
	fail := func(code, message string, err error) (RemoteArtifactChunk, error) {
		return RemoteArtifactChunk{}, errorsx.Public(code, message, err)
	}
	if err := ctx.Err(); err != nil {
		return fail("remote_artifact_canceled", "Log retrieval was canceled; no complete local copy was published.", err)
	}
	stampSource := sha256.Sum256(fmt.Appendf(nil, "log:%d:%d:%t", saved.Info.TotalBytes, saved.Info.RetainedBytes, saved.Info.Truncated))
	stamp := hex.EncodeToString(stampSource[:])
	if request.Offset < 0 || request.Offset > saved.Info.RetainedBytes || (request.Offset > 0 && request.Stamp == "") {
		return fail("remote_artifact_transfer", "Log retrieval lost its transfer position. Retry remote_fetch_log; if this repeats, update both computers.", nil)
	}
	if request.Stamp != "" && request.Stamp != stamp {
		return fail("remote_artifact_changed", "The saved log changed between chunks. Retry remote_fetch_log; no complete local copy was published.", nil)
	}
	info := saved.Info
	result := RemoteArtifactChunk{Name: id + ".log", Size: info.RetainedBytes, Stamp: stamp, SourceThreadID: saved.Receipt.SourceThreadID, Log: &info}
	if request.Offset == 0 {
		hash := sha256.New()
		if _, err = io.Copy(hash, &remoteArtifactReader{ctx: ctx, reader: io.NewSectionReader(saved, 0, info.RetainedBytes)}); err != nil {
			return fail("remote_artifact_read", "Reading the saved log failed. Retry when the destination storage is available.", err)
		}
		result.SHA256 = hex.EncodeToString(hash.Sum(nil))
	}
	length := min(int64(remoteArtifactChunkBytes), info.RetainedBytes-request.Offset)
	result.Data = make([]byte, int(length))
	if length > 0 {
		if _, err = saved.ReadAt(result.Data, request.Offset); err != nil {
			return fail("remote_artifact_read", "Reading the saved log failed. Retry when the destination storage is available.", err)
		}
	}
	return result, nil
}

type RemoteLogArtifact struct {
	RemoteArtifact
	Log remotejobs.LogInfo `json:"log"`
}

// AgentRemoteFetchLog copies a finished command's whole retained log into this
// computer's private artifact directory, for inspection with local tools.
//
// The ao-remote-tools MCP server calls it in-process (app_remote_mcp.go);
// it is no wire method.
//
//wails:ignore
func (a *App) AgentRemoteFetchLog(ctx context.Context, computerID, id string) (RemoteLogArtifact, error) {
	// One call per chunk on one held connection, so the fetch as a whole runs
	// within its budget.
	ctx, cancel := withinBudget(ctx, budgetExceeded{doing: "Fetching the log", budget: agentRemoteFetchBudget})
	defer cancel()
	job, err := a.AgentRemoteStatus(ctx, computerID, id)
	if err != nil {
		return RemoteLogArtifact{}, err
	}
	if a.configDir == "" {
		return RemoteLogArtifact{}, errorsx.Public("remote_artifact_storage", "Local artifact storage is not ready. Wait for Agent Overflow startup to finish.", nil)
	}
	var info remotejobs.LogInfo
	var result RemoteArtifact
	err = a.backends.HoldAgentPeer(ctx, computerID, func(call attachedbackends.PeerCall) error {
		var err error
		result, err = receiveRemoteArtifact(ctx, filepath.Join(a.configDir, "remote-artifacts"), "", job.SourceThreadID, artifactAnnouncement{},
			heldChunkRead(call, "RemoteCommandLogArtifact", id, func(chunk RemoteArtifactChunk) {
				if chunk.Log != nil {
					info = *chunk.Log
				}
			}))
		return err
	})
	if err != nil {
		return RemoteLogArtifact{}, a.remoteOperationError("fetch log", computerID, id, budgetError(ctx, err))
	}
	result.ComputerID, result.RequestID = computerID, id
	return RemoteLogArtifact{RemoteArtifact: result, Log: info}, nil
}
