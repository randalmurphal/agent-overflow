package app

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"agent-overflow/internal/attachment"
	"agent-overflow/internal/provider"
	"agent-overflow/internal/store"
	"agent-overflow/internal/testutil/waitfor"

	"github.com/google/uuid"
)

// A `file` attachment is delivered as one line appended to the PROVIDER
// content, never as an image block and never on the persisted row. These
// tests watch the real wire — the outbound `user` envelope written to the
// CLI's stdin — because that line exists nowhere else: the store keeps the
// attachment in `meta`, not as text.
//
// Every entry point shares one envelope (resolveUserMessageEnvelope), so
// what these prove per-path is that each one ships `providerContent` and
// not `content`. The mixed shape (image, file, image) is the one that can
// go wrong quietly: `[Image #N]` markers are numbered over the IMAGE
// subset, so a file between two images must not consume a number.

// capturedUserEnvelopeBlocks returns the content blocks of every outbound
// `user` envelope, as (type, text) pairs — an image block contributes
// ("image", "") so the caller can assert positional binding.
func capturedUserEnvelopeBlocks(t *testing.T, capturePath string) [][][2]string {
	t.Helper()
	raw, err := os.ReadFile(capturePath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		t.Fatalf("read capture: %v", err)
	}
	var out [][][2]string
	for _, line := range strings.Split(string(raw), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var envelope struct {
			Type    string `json:"type"`
			Message struct {
				Content []struct {
					Type string `json:"type"`
					Text string `json:"text"`
				} `json:"content"`
			} `json:"message"`
		}
		if err := json.Unmarshal([]byte(line), &envelope); err != nil || envelope.Type != "user" {
			continue
		}
		blocks := make([][2]string, 0, len(envelope.Message.Content))
		for _, block := range envelope.Message.Content {
			blocks = append(blocks, [2]string{block.Type, block.Text})
		}
		out = append(out, blocks)
	}
	return out
}

func waitForCapturedUserEnvelopes(t *testing.T, capturePath string, want int) [][][2]string {
	t.Helper()
	var envelopes [][][2]string
	waitfor.Until(t, fmt.Sprintf("%d outbound user messages", want), func() bool {
		envelopes = capturedUserEnvelopeBlocks(t, capturePath)
		return len(envelopes) >= want
	})
	return envelopes
}

// mixedTurnFixture seeds an image, a file, and a second image on one
// thread, and returns the ids in that order plus the prompt line the file
// must produce.
func mixedTurnFixture(t *testing.T, app *App, threadID string) (ids []string, fileLine string) {
	t.Helper()
	first := uploadTestAttachment(t, app, threadID, "one.png", "image/png", tinyPNG())
	file := uploadTestAttachment(t, app, threadID, "report.pdf", "application/pdf", []byte("%PDF-1.7\n"))
	second := uploadTestAttachment(t, app, threadID, "two.png", "image/png", tinyPNG())
	_, path, err := app.attachments.PathForThread(threadID, file.ID)
	if err != nil {
		t.Fatalf("PathForThread: %v", err)
	}
	return []string{first.ID, file.ID, second.ID}, attachment.PromptLine(file, path)
}

// assertMixedTurnOnTheWire pins the whole contract for one outbound
// envelope: exactly two image blocks, positioned where the composer put
// the markers, and the file line trailing the text with no marker of its
// own. The markers themselves are consumed by the split.
func assertMixedTurnOnTheWire(t *testing.T, blocks [][2]string, fileLine string) {
	t.Helper()
	var kinds []string
	var text strings.Builder
	for _, block := range blocks {
		kinds = append(kinds, block[0])
		if block[0] == "text" {
			text.WriteString(block[1])
		}
	}
	// "look at [Image #1] and [Image #2]" splits into text/image/text/image;
	// the trailing file line rides a fifth, text block. Three attachments,
	// two image blocks: the file consumed no marker and no slot.
	if want := "text,image,text,image,text"; strings.Join(kinds, ",") != want {
		t.Fatalf("block kinds = %v, want %v (a file must not become an image block)", kinds, want)
	}
	if want := mixedTurnWireText + "\n\n" + fileLine; text.String() != want {
		t.Fatalf("wire text =\n%q\nwant\n%q", text.String(), want)
	}
	if strings.Contains(fileLine, "[Image #") {
		t.Fatal("the file line must carry no image marker")
	}
}

// newMixedTurnApp is the flush-queue-capable App plus an attachment store,
// which the queue fixture does not wire on its own.
func newMixedTurnApp(t *testing.T) *App {
	t.Helper()
	app, _ := newAppForFlushQueueRPC(t)
	attStore, err := attachment.NewStore(attachment.Config{RootDir: filepath.Join(t.TempDir(), "attachments")}, app.store)
	if err != nil {
		t.Fatalf("attachment.NewStore: %v", err)
	}
	app.attachments = attStore
	return app
}

func newMixedTurnThread(t *testing.T, app *App, id string) (store.Thread, string) {
	t.Helper()
	thread := newClaudeThreadForProviderCommandTest(t, app, id)
	capturePath := filepath.Join(t.TempDir(), "stdin.ndjson")
	installCapturingClaudeSession(t, app, thread, capturePath)
	return thread, capturePath
}

const mixedTurnMessage = "look at [Image #1] and [Image #2]"

// mixedTurnWireText is mixedTurnMessage after the marker split consumes
// both markers — what actually reaches the CLI as text.
const mixedTurnWireText = "look at  and "

func TestSendMessage_MixedAttachmentTurnReachesTheWire(t *testing.T) {
	t.Parallel()
	app := newMixedTurnApp(t)
	thread, capturePath := newMixedTurnThread(t, app, "thread-mixed-send")
	ids, fileLine := mixedTurnFixture(t, app, thread.ID)

	if _, err := app.SendMessageWithOptions(context.Background(), thread.ID, mixedTurnMessage, SendMessageOptions{SendID: uuid.NewString(), AttachmentIDs: ids}); err != nil {
		t.Fatalf("SendMessage: %v", err)
	}
	acknowledgeMockClaudeSend(t, app, thread.ID)
	envelopes := waitForCapturedUserEnvelopes(t, capturePath, 1)
	assertMixedTurnOnTheWire(t, envelopes[0], fileLine)

	// The persisted row carries the attachment in meta, not as text.
	items, err := app.store.ListItems(thread.ID)
	if err != nil {
		t.Fatalf("ListItems: %v", err)
	}
	var userItem store.Item
	for _, item := range items {
		if item.Role == "user" {
			userItem = item
			break
		}
	}
	if userItem.ID == "" {
		t.Fatal("expected a persisted user item")
	}
	if userItem.Summary != mixedTurnMessage {
		t.Fatalf("persisted summary = %q, want the typed text with no file line", userItem.Summary)
	}
	meta, err := usermessageMetaFromItem(userItem)
	if err != nil {
		t.Fatalf("decode meta: %v", err)
	}
	if len(meta.Attachments) != 3 {
		t.Fatalf("meta attachments = %d, want 3", len(meta.Attachments))
	}
	if meta.Attachments[1].Kind != store.AttachmentKindFile {
		t.Fatalf("meta attachment 1 kind = %q, want file", meta.Attachments[1].Kind)
	}
}

// The queued-flush dispatch re-runs the envelope from the queue payload,
// so it is its own chance to ship `content` instead of `providerContent`.
func TestQueuedFlush_MixedAttachmentTurnReachesTheWire(t *testing.T) {
	t.Parallel()
	app := newMixedTurnApp(t)
	thread, capturePath := newMixedTurnThread(t, app, "thread-mixed-flush")
	ids, fileLine := mixedTurnFixture(t, app, thread.ID)

	// An open turn is what makes the message queue rather than send.
	if err := app.triageRouter().Handle(provider.ProviderEvent{
		Kind:      provider.EventTurnStart,
		ThreadID:  thread.ID,
		TurnIndex: 0,
		Timestamp: time.Now(),
	}); err != nil {
		t.Fatalf("EventTurnStart: %v", err)
	}
	if _, err := app.RegisterQueueItem(context.Background(), thread.ID, mixedTurnMessage, SendMessageOptions{AttachmentIDs: ids}); err != nil {
		t.Fatalf("RegisterQueueItem: %v", err)
	}
	envelopes := waitForCapturedUserEnvelopes(t, capturePath, 1)
	assertMixedTurnOnTheWire(t, envelopes[0], fileLine)
}

// Edit-and-resend rebuilds the turn from the edited text plus the same
// attachment ids and dispatches it through sendMessageLocked — the third
// entry point, and the one that reaches the provider from inside the
// thread-action lock. It runs on the saga's own fixture (a sliceable
// session file and an idle two-turn thread) with the capturing CLI
// installed as the binary the resend spawns.
func TestRevertAndResend_MixedAttachmentTurnReachesTheWire(t *testing.T) {
	t.Parallel()
	app, _ := newResendTestApp(t)
	thread, _ := seedResendThread(t, app, "t-resend-mixed")

	capturePath := filepath.Join(t.TempDir(), "stdin.ndjson")
	if _, err := app.settings.Update(map[string]any{
		"claudeBinaryPath": writeStdinCapturingClaudeBinary(t, capturePath),
	}); err != nil {
		t.Fatalf("install capturing claude binary: %v", err)
	}

	ids, fileLine := mixedTurnFixture(t, app, thread.ID)
	if err := revertAndResendForTest(app, context.Background(), thread.ID, "user:1", RevertAndResendOptions{
		Content:       mixedTurnMessage,
		AttachmentIDs: ids,
	}); err != nil {
		t.Fatalf("RevertConversationAndResendMessage: %v", err)
	}
	envelopes := waitForCapturedUserEnvelopes(t, capturePath, 1)
	assertMixedTurnOnTheWire(t, envelopes[0], fileLine)
}

// The provider slice is the image subset by construction, so neither
// provider's turn builder can ever be handed a file. This is the tripwire
// for that: it asserts on the resolve, which is the one place a file could
// be let into the slice.
func TestResolveSendMessageAttachments_NeverPutsAFileInTheProviderSlice(t *testing.T) {
	t.Parallel()
	app := newMixedTurnApp(t)
	thread := newClaudeThreadForProviderCommandTest(t, app, "thread-no-file-in-slice")
	ids, _ := mixedTurnFixture(t, app, thread.ID)

	resolved, err := app.resolveSendMessageAttachments(thread.ID, ids)
	if err != nil {
		t.Fatalf("resolveSendMessageAttachments: %v", err)
	}
	if len(resolved.images) != 2 {
		t.Fatalf("images = %d, want 2", len(resolved.images))
	}
	for _, image := range resolved.images {
		if !strings.HasPrefix(image.MimeType, "image/") {
			t.Fatalf("provider slice carries a non-image: %+v", image)
		}
	}
	if len(resolved.files) != 1 {
		t.Fatalf("files = %d, want 1", len(resolved.files))
	}
	if len(resolved.records) != 3 {
		t.Fatalf("records = %d, want 3 (the meta keeps both kinds)", len(resolved.records))
	}
}

// usermessageMetaFromItem is the decode the timeline does.
func usermessageMetaFromItem(item store.Item) (userMessageMeta, error) {
	var meta userMessageMeta
	err := json.Unmarshal([]byte(item.Meta), &meta)
	return meta, err
}

// Claude gets `--add-dir <attachmentsRoot>/<threadID>` on every spawn so a
// Read of a file attached to that thread never raises a permission prompt,
// while two distinct threads receive distinct per-thread directories rather
// than the shared attachments root.
func TestStartSession_ClaudeGetsAddDirForTheAttachmentsRoot(t *testing.T) {
	t.Parallel()
	app, _ := setupE2EApp(t)

	root := filepath.Join(t.TempDir(), "attachments")
	attStore, err := attachment.NewStore(attachment.Config{RootDir: root}, app.store)
	if err != nil {
		t.Fatalf("attachment.NewStore: %v", err)
	}
	app.attachments = attStore

	workspace := t.TempDir()
	threadA, err := createTestThread(t, app, string(provider.Claude), workspace, "claude-opus-4-7", "chat")
	if err != nil {
		t.Fatalf("CreateThread(A): %v", err)
	}
	threadB, err := createTestThread(t, app, string(provider.Claude), workspace, "claude-opus-4-7", "chat")
	if err != nil {
		t.Fatalf("CreateThread(B): %v", err)
	}

	spawnAndReadArgv := func(threadID string) []string {
		t.Helper()
		argvPath := filepath.Join(t.TempDir(), "argv.txt")
		binary := writeArgvRecordingClaude(t, argvPath)
		if _, err := app.settings.Update(map[string]any{"claudeBinaryPath": binary}); err != nil {
			t.Fatalf("set binary: %v", err)
		}
		if err := app.startSessionTakingLock(context.Background(), threadID); err != nil {
			t.Fatalf("StartSession(%s): %v", threadID, err)
		}
		t.Cleanup(func() { stopSessionChecked(t, app, threadID) })
		return spawnedClaudeArgv(t, argvPath)
	}

	argvA := spawnAndReadArgv(threadA.ID)
	argvB := spawnAndReadArgv(threadB.ID)

	dirA := filepath.Join(root, threadA.ID)
	dirB := filepath.Join(root, threadB.ID)

	if !hasArgPair(argvA, "--add-dir", dirA) {
		t.Fatalf("thread A argv has no `--add-dir %s`: %v", dirA, argvA)
	}
	if hasArgPair(argvA, "--add-dir", root) || hasArgPair(argvA, "--add-dir", dirB) {
		t.Fatalf("thread A argv exposes shared root or thread B dir: %v", argvA)
	}
	if !hasArgPair(argvB, "--add-dir", dirB) {
		t.Fatalf("thread B argv has no `--add-dir %s`: %v", dirB, argvB)
	}
	if hasArgPair(argvB, "--add-dir", root) || hasArgPair(argvB, "--add-dir", dirA) {
		t.Fatalf("thread B argv exposes shared root or thread A dir: %v", argvB)
	}
	for _, dir := range []string{dirA, dirB} {
		info, err := os.Stat(dir)
		if err != nil || !info.IsDir() {
			t.Fatalf("per-thread attachment dir %s missing: %v", dir, err)
		}
	}
}

// Pointer forks and grandchildren inherit ancestor attachments at their
// original path rather than copying them into the child's directory. Both
// headless Claude and Claude TUI must pass the inherited attachment directory
// via `--add-dir` for the fork and grandchild while keeping unrelated threads
// isolated.
func TestStartSession_ClaudePointerForkAndGrandchildKeepInheritedAttachmentAddDir(t *testing.T) {
	t.Parallel()
	for _, prov := range []string{string(provider.Claude), string(provider.ClaudeTUI)} {
		t.Run(prov, func(t *testing.T) {
			t.Parallel()
			app, _ := setupE2EApp(t)

			root := filepath.Join(t.TempDir(), "attachments")
			attStore, err := attachment.NewStore(attachment.Config{RootDir: root}, app.store)
			if err != nil {
				t.Fatalf("attachment.NewStore: %v", err)
			}
			app.attachments = attStore

			workspace := t.TempDir()
			source, err := createTestThread(t, app, prov, workspace, "claude-opus-4-7", "chat")
			if err != nil {
				t.Fatalf("CreateThread(source): %v", err)
			}
			foreign, err := createTestThread(t, app, prov, workspace, "claude-opus-4-7", "chat")
			if err != nil {
				t.Fatalf("CreateThread(foreign): %v", err)
			}

			const payload = "inherited report bytes"
			rec, err := attStore.Upload(source.ID, "report.txt", "text/plain", int64(len(payload)), strings.NewReader(payload), time.Now().UnixMilli())
			if err != nil {
				t.Fatalf("Upload file: %v", err)
			}
			_, origFilePath, err := attStore.PathForThread(source.ID, rec.ID)
			if err != nil {
				t.Fatalf("PathForThread(file): %v", err)
			}
			inheritedFileDir := filepath.Dir(origFilePath)

			pngBytes := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 0, 0, 0, 0}
			imgRec, err := attStore.Upload(source.ID, "shot.png", "image/png", int64(len(pngBytes)), bytes.NewReader(pngBytes), time.Now().UnixMilli())
			if err != nil {
				t.Fatalf("Upload image: %v", err)
			}
			_, origImgPath, err := attStore.PathForThread(source.ID, imgRec.ID)
			if err != nil {
				t.Fatalf("PathForThread(image): %v", err)
			}
			inheritedImgDir := filepath.Dir(origImgPath)

			if err := app.store.InsertItem(store.Item{
				ThreadID:  source.ID,
				ID:        "prompt-" + uuid.NewString(),
				Kind:      "user_text",
				Role:      "user",
				Status:    "completed",
				Summary:   "attached",
				Meta:      fmt.Sprintf(`{"attachments":[{"id":%q,"threadId":%q,"filename":"report.txt","mimeType":"text/plain","size":%d},{"id":%q,"threadId":%q,"filename":"shot.png","mimeType":"image/png","size":%d}]}`, rec.ID, source.ID, len(payload), imgRec.ID, source.ID, len(pngBytes)),
				CreatedAt: 1,
				UpdatedAt: 1,
			}); err != nil {
				t.Fatalf("InsertItem: %v", err)
			}

			forkThread := source
			forkThread.ID = "fork-" + uuid.NewString()
			forkThread.ForkedFromThreadID = source.ID
			if err := app.store.CreatePointerFork(forkThread, mustLiveSession(t, app.store, source.ID), store.ForkCut{}, func(s string) string { return s }, 2); err != nil {
				t.Fatalf("CreatePointerFork(fork): %v", err)
			}
			grandchild := forkThread
			grandchild.ID = "grandchild-" + uuid.NewString()
			grandchild.ForkedFromThreadID = forkThread.ID
			if err := app.store.CreatePointerFork(grandchild, mustLiveSession(t, app.store, forkThread.ID), store.ForkCut{}, func(s string) string { return s }, 3); err != nil {
				t.Fatalf("CreatePointerFork(grandchild): %v", err)
			}

			// Add post-cut private siblings (both file and image) to the ancestor
			// thread. Forks and grandchildren must never get `--add-dir` for the
			// ancestor's whole thread directory or these post-cut directories.
			const secretPayload = "post-cut private secret"
			postCutFile, err := attStore.Upload(source.ID, "secret.txt", "text/plain", int64(len(secretPayload)), strings.NewReader(secretPayload), time.Now().UnixMilli())
			if err != nil {
				t.Fatalf("Upload post-cut file: %v", err)
			}
			_, postCutFilePath, err := attStore.PathForThread(source.ID, postCutFile.ID)
			if err != nil {
				t.Fatalf("PathForThread(post-cut file): %v", err)
			}
			postCutImg, err := attStore.Upload(source.ID, "private.png", "image/png", int64(len(pngBytes)), bytes.NewReader(pngBytes), time.Now().UnixMilli())
			if err != nil {
				t.Fatalf("Upload post-cut image: %v", err)
			}
			_, postCutImgPath, err := attStore.PathForThread(source.ID, postCutImg.ID)
			if err != nil {
				t.Fatalf("PathForThread(post-cut image): %v", err)
			}
			sourceThreadDir := filepath.Join(root, source.ID)

			spawnArgv := func(threadID string) []string {
				t.Helper()
				argvPath := filepath.Join(t.TempDir(), "argv.txt")
				binary := writeArgvRecordingClaude(t, argvPath)
				if _, err := app.settings.Update(map[string]any{"claudeBinaryPath": binary}); err != nil {
					t.Fatalf("set binary: %v", err)
				}
				if err := app.startSessionTakingLock(context.Background(), threadID); err != nil {
					t.Fatalf("StartSession(%s): %v", threadID, err)
				}
				t.Cleanup(func() { stopSessionChecked(t, app, threadID) })
				return spawnedClaudeArgv(t, argvPath)
			}

			for _, id := range []string{forkThread.ID, grandchild.ID} {
				argv := spawnArgv(id)
				ownDir := filepath.Join(root, id)
				for _, want := range []string{ownDir, inheritedFileDir, inheritedImgDir} {
					if !hasArgPair(argv, "--add-dir", want) {
						t.Fatalf("%s argv missing expected --add-dir %s: %v", id, want, argv)
					}
				}
				for _, forbidden := range []string{root, sourceThreadDir, filepath.Dir(postCutFilePath), filepath.Dir(postCutImgPath)} {
					if hasArgPair(argv, "--add-dir", forbidden) {
						t.Fatalf("%s argv leaked forbidden --add-dir %s: %v", id, forbidden, argv)
					}
				}
			}

			foreignArgv := spawnArgv(foreign.ID)
			for _, forbidden := range []string{root, sourceThreadDir, inheritedFileDir, inheritedImgDir} {
				if hasArgPair(foreignArgv, "--add-dir", forbidden) {
					t.Fatalf("unrelated thread argv leaked forbidden --add-dir %s: %v", forbidden, foreignArgv)
				}
			}

			// Legacy flat image (`<source>/<id>.png`) stored directly under the
			// ancestor's thread dir: forks must receive an exact-file Read allow
			// rule in `--settings` for ONLY that legacy image without granting
			// `--add-dir` on `<source>` or exposing a post-cut flat sibling.
			legacyRel := filepath.ToSlash(filepath.Join(source.ID, "legacy-precut.png"))
			legacyAbs := filepath.Join(root, filepath.FromSlash(legacyRel))
			if err := os.WriteFile(legacyAbs, pngBytes, 0o600); err != nil {
				t.Fatalf("write legacy flat image: %v", err)
			}
			postCutFlatAbs := filepath.Join(root, source.ID, "post-cut-flat.png")
			if err := os.WriteFile(postCutFlatAbs, pngBytes, 0o600); err != nil {
				t.Fatalf("write post-cut flat sibling: %v", err)
			}
			if err := app.store.InsertAttachment(store.Attachment{
				ID:           "legacy-precut",
				ThreadID:     source.ID,
				Filename:     "legacy.png",
				MimeType:     "image/png",
				Size:         int64(len(pngBytes)),
				RelativePath: legacyRel,
				CreatedAt:    1,
				Kind:         store.AttachmentKindImage,
			}); err != nil {
				t.Fatalf("InsertAttachment(legacy): %v", err)
			}
			if err := app.store.InsertItem(store.Item{
				ThreadID:  source.ID,
				ID:        "prompt-legacy-" + uuid.NewString(),
				TurnIndex: 1,
				Kind:      "user_text",
				Role:      "user",
				Status:    "completed",
				Summary:   "legacy flat image",
				Meta:      fmt.Sprintf(`{"attachments":[{"id":"legacy-precut","threadId":%q,"filename":"legacy.png","mimeType":"image/png","size":%d}]}`, source.ID, len(pngBytes)),
				CreatedAt: 1,
				UpdatedAt: 1,
			}); err != nil {
				t.Fatalf("InsertItem(legacy): %v", err)
			}
			legacyFork := source
			legacyFork.ID = "legacy-fork-" + uuid.NewString()
			legacyFork.ForkedFromThreadID = source.ID
			if err := app.store.CreatePointerFork(legacyFork, mustLiveSession(t, app.store, source.ID), store.ForkCut{}, func(s string) string { return s }, 4); err != nil {
				t.Fatalf("CreatePointerFork(legacyFork): %v", err)
			}

			legacyArgv := spawnArgv(legacyFork.ID)
			if hasArgPair(legacyArgv, "--add-dir", sourceThreadDir) || hasArgPair(legacyArgv, "--add-dir", root) {
				t.Fatalf("legacy fork argv leaked ancestor thread dir or root: %v", legacyArgv)
			}
			var settingsJSON string
			for i := 0; i+1 < len(legacyArgv); i++ {
				if legacyArgv[i] == "--settings" {
					settingsJSON = legacyArgv[i+1]
					break
				}
			}
			wantRule := "Read(//" + strings.TrimPrefix(filepath.ToSlash(filepath.Clean(legacyAbs)), "/") + ")"
			if !strings.Contains(settingsJSON, wantRule) {
				t.Fatalf("legacy fork --settings = %q, want exact Read rule %q", settingsJSON, wantRule)
			}
			if strings.Contains(settingsJSON, "post-cut-flat.png") {
				t.Fatalf("legacy fork --settings leaked post-cut flat sibling: %q", settingsJSON)
			}
		})
	}
}
