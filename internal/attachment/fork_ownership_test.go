package attachment

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"agent-overflow/internal/store"
)

// TestForkAttachmentsFollowTheHistoryThatShowsThem pins attachment access
// through pointer forks. A fork and a fork of it read the attachment a
// source message carries without owning it, and a thread outside the
// lineage cannot. The file belongs to the source's history: a delete of
// the source or of the fork between keeps it, with the message, as the
// holder the grandchild reads, at its native path. The grandchild's delete
// releases the holders, and their deletes remove the file.
func TestForkAttachmentsFollowTheHistoryThatShowsThem(t *testing.T) {
	for _, file := range []bool{false, true} {
		for _, generated := range []bool{false, true} {
			t.Run(fmt.Sprint("file=", file, "/generated=", generated), func(t *testing.T) {
				s, meta := newTestStores(t)
				for _, id := range []string{"source", "foreign"} {
					seedThread(t, meta, id)
				}
				data, name, mime := []byte("document bytes"), "report.txt", "text/plain"
				if !file {
					data = realPNG(t)
					name = "image.png"
					mime = "image/png"
				}
				a, err := uploadBytes(s, "source", name, mime, data, 1)
				if err != nil {
					t.Fatal(err)
				}
				_, originalPath, err := s.PathForThread("source", a.ID)
				if err != nil {
					t.Fatal(err)
				}
				item := store.Item{ThreadID: "source", ID: "prompt", Kind: "user_text", Role: "user", Status: "completed", Summary: "attachment", Meta: fmt.Sprintf(`{"attachments":[{"id":%q,"threadId":"source","filename":%q,"mimeType":%q,"size":%d}]}`, a.ID, name, mime, len(data)), CreatedAt: 1, UpdatedAt: 1}
				// A generated reference arrives through imported history.
				if generated {
					item.Kind = "assistant_text"
					item.Role = "assistant"
					if err := meta.ApplyImportBatch("source", store.ImportBatch{Rows: []store.ImportRow{{Item: item}}}); err != nil {
						t.Fatal(err)
					}
				} else if err := meta.InsertItem(item); err != nil {
					t.Fatal(err)
				}
				for _, pair := range [][2]string{{"source", "fork"}, {"fork", "grandchild"}} {
					fork, err := meta.GetThread(pair[0])
					if err != nil {
						t.Fatal(err)
					}
					fork.ID, fork.ForkedFromThreadID = pair[1], pair[0]
					if err := meta.CreatePointerFork(fork, mustLiveSession(t, meta, pair[0]), store.ForkCut{}, func(summary string) string { return summary }, 2); err != nil {
						t.Fatal(err)
					}
				}
				// Upload private post-cut attachments (both image and file) to
				// source after the fork cut. Neither the fork nor grandchild may
				// gain access to source's top-level thread dir or these post-cut
				// per-attachment directories.
				postCutFile, err := uploadBytes(s, "source", "post-cut-secret.txt", "text/plain", []byte("post-cut secret"), 3)
				if err != nil {
					t.Fatal(err)
				}
				postCutImg, err := uploadBytes(s, "source", "post-cut.png", "image/png", realPNG(t), 3)
				if err != nil {
					t.Fatal(err)
				}
				_, postCutFilePath, err := s.PathForThread("source", postCutFile.ID)
				if err != nil {
					t.Fatal(err)
				}
				_, postCutImgPath, err := s.PathForThread("source", postCutImg.ID)
				if err != nil {
					t.Fatal(err)
				}
				sourceThreadDir := filepath.Join(s.Root(), "source")
				for _, id := range []string{"fork", "grandchild"} {
					if _, path, err := s.PathForThread(id, a.ID); err != nil || path != originalPath {
						t.Fatalf("%s reads %q, %v; want the source's file", id, path, err)
					}
					if owned, err := meta.ListAttachments(id); err != nil || len(owned) != 0 {
						t.Fatalf("%s owns %d attachments err=%v; a pointer fork owns none", id, len(owned), err)
					}
					dirs, err := s.ReadableDirsForThread(id)
					if err != nil {
						t.Fatalf("ReadableDirsForThread(%s): %v", id, err)
					}
					if !slices.Contains(dirs, filepath.Dir(originalPath)) {
						t.Fatalf("ReadableDirsForThread(%s) = %v, missing inherited dir %s", id, dirs, filepath.Dir(originalPath))
					}
					for _, forbidden := range []string{s.Root(), sourceThreadDir, filepath.Dir(postCutFilePath), filepath.Dir(postCutImgPath)} {
						if slices.Contains(dirs, forbidden) {
							t.Fatalf("ReadableDirsForThread(%s) = %v, leaked forbidden dir %s", id, dirs, forbidden)
						}
					}
				}
				if _, _, err := s.PathForThread("foreign", a.ID); err == nil {
					t.Fatal("unrelated thread gained attachment access")
				}
				foreignDirs, err := s.ReadableDirsForThread("foreign")
				if err != nil {
					t.Fatalf("ReadableDirsForThread(foreign): %v", err)
				}
				if slices.Contains(foreignDirs, filepath.Dir(originalPath)) || slices.Contains(foreignDirs, s.Root()) {
					t.Fatalf("ReadableDirsForThread(foreign) = %v, leaked source dir or root", foreignDirs)
				}
				deleteThread := func(id string) {
					t.Helper()
					if err := s.DeleteThreadDir(id); err != nil {
						t.Fatal(err)
					}
					if err := meta.DeleteThread(id); err != nil {
						t.Fatal(err)
					}
				}
				for _, id := range []string{"source", "fork"} {
					deleteThread(id)
				}
				_, path, err := s.PathForThread("grandchild", a.ID)
				if err != nil || path != originalPath {
					t.Fatalf("grandchild reads %q, %v; want the source's file", path, err)
				}
				gcDirs, err := s.ReadableDirsForThread("grandchild")
				if err != nil {
					t.Fatalf("ReadableDirsForThread(grandchild) after source+fork delete: %v", err)
				}
				if !slices.Contains(gcDirs, filepath.Dir(originalPath)) {
					t.Fatalf("ReadableDirsForThread(grandchild) = %v, missing retained holder dir %s", gcDirs, filepath.Dir(originalPath))
				}
				if record, found, err := meta.GetAttachment(a.ID); err != nil || !found || record.ThreadID != "source" {
					t.Fatalf("attachment record = %+v found=%v err=%v; want the holder's", record, found, err)
				}
				got, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				if string(got) != string(data) {
					t.Fatal("attachment bytes changed")
				}
				if !file {
					if _, _, err := s.Thumbnail("grandchild", a.ID); err != nil {
						t.Fatal(err)
					}
				}
				deleteThread("grandchild")
				released, err := meta.ListReleasedHolders()
				if err != nil {
					t.Fatal(err)
				}
				slices.Sort(released)
				if !slices.Equal(released, []string{"fork", "source"}) {
					t.Fatalf("released holders = %v, want fork and source", released)
				}
				if _, err := os.Stat(path); err != nil {
					t.Fatalf("a released holder's file went before its delete: %v", err)
				}
				for _, id := range released {
					deleteThread(id)
				}
				if _, err := os.Stat(path); !os.IsNotExist(err) {
					t.Fatalf("last owner retained attachment file: %v", err)
				}
				if _, found, err := meta.GetAttachment(a.ID); err != nil || found {
					t.Fatalf("last owner retained metadata: found=%v err=%v", found, err)
				}
			})
		}
	}
}

// Legacy databases may contain flat image rows (`<source>/<id>.png`) stored
// directly inside the ancestor's thread directory. ReadableDirsForThread must
// never grant the ancestor's top-level thread directory (`<root>/<source>`),
// which would expose post-cut siblings.
func TestReadableDirsForThreadNeverGrantsAncestorTopLevelDirForLegacyFlatImage(t *testing.T) {
	s, meta := newTestStores(t)
	seedThread(t, meta, "source")
	sourceDir := filepath.Join(s.Root(), "source")
	if err := os.MkdirAll(sourceDir, 0o700); err != nil {
		t.Fatal(err)
	}
	legacyRel := "source/legacy-img.png"
	png := realPNG(t)
	if err := os.WriteFile(filepath.Join(s.Root(), legacyRel), png, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := meta.InsertAttachment(store.Attachment{
		ID:           "legacy-img",
		ThreadID:     "source",
		Filename:     "legacy.png",
		MimeType:     "image/png",
		Size:         int64(len(png)),
		RelativePath: legacyRel,
		CreatedAt:    1,
		Kind:         store.AttachmentKindImage,
	}); err != nil {
		t.Fatal(err)
	}
	if err := meta.InsertItem(store.Item{
		ThreadID:  "source",
		ID:        "prompt",
		Kind:      "user_text",
		Role:      "user",
		Status:    "completed",
		Summary:   "legacy image",
		Meta:      fmt.Sprintf(`{"attachments":[{"id":"legacy-img","threadId":"source","filename":"legacy.png","mimeType":"image/png","size":%d}]}`, len(png)),
		CreatedAt: 1,
		UpdatedAt: 1,
	}); err != nil {
		t.Fatal(err)
	}
	fork, err := meta.GetThread("source")
	if err != nil {
		t.Fatal(err)
	}
	fork.ID, fork.ForkedFromThreadID = "fork", "source"
	if err := meta.CreatePointerFork(fork, mustLiveSession(t, meta, "source"), store.ForkCut{}, func(summary string) string { return summary }, 2); err != nil {
		t.Fatal(err)
	}
	dirs, files, err := s.ReadableAccessForThread("fork")
	if err != nil {
		t.Fatalf("ReadableAccessForThread(fork): %v", err)
	}
	if slices.Contains(dirs, sourceDir) || slices.Contains(dirs, s.Root()) {
		t.Fatalf("ReadableAccessForThread(fork) dirs = %v, must not grant ancestor thread dir %s or root", dirs, sourceDir)
	}
	wantLegacyPath := filepath.Join(s.Root(), legacyRel)
	if !slices.Equal(files, []string{wantLegacyPath}) {
		t.Fatalf("ReadableAccessForThread(fork) files = %v, want [%s]", files, wantLegacyPath)
	}
}

// mustLiveSession reads the session threadID runs now.
func mustLiveSession(t testing.TB, s *store.Store, threadID string) store.LiveSession {
	t.Helper()
	live, err := s.LiveSession(threadID)
	if err != nil {
		t.Fatal(err)
	}
	return live
}
