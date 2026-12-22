package boot

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"agent-overflow/internal/appdirs"
	"agent-overflow/internal/kerneltest"
	"agent-overflow/internal/supervise"
	"agent-overflow/internal/testutil/mockexec"
)

const restoreBootDirEnv = "AO_TEST_RESTORE_BOOT_DIR"

// TestRestoreBootProcess is the re-executed boot: the launcher's backend as
// far as its bootstrap line. It does nothing in an ordinary run.
func TestRestoreBootProcess(t *testing.T) {
	root := os.Getenv(restoreBootDirEnv)
	if root == "" {
		return
	}
	dataDirRoot, assets = root, testAssets
	srv := bootTransport(newApp(), "127.0.0.1:0", bootTransportOptions{IgnorePersistedNetwork: true, NoPortPin: true})
	if err := writeBootstrap(0, srv); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	os.Exit(0)
}

// A boot that finishes an interrupted restore says so on stderr before its
// bootstrap line, which the Windows launcher waits for as long as the backend
// keeps writing.
func TestABootReportsTheRestoreItFinishesBeforeItsBootstrap(t *testing.T) {
	kerneltest.IsolateSpawns(t)
	root := t.TempDir()
	dataDir := filepath.Join(root, appdirs.DirName)
	if err := os.MkdirAll(dataDir, appdirs.PrivateDirPerm); err != nil {
		t.Fatal(err)
	}
	db := filepath.Join(dataDir, supervise.DatabaseFiles()[0])
	mockexec.WriteFile(t, db, []byte("live"), 0o600)
	layout, err := supervise.NewAppUpdateLayout(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := supervise.TakeSnapshot(layout, dataDir, time.Unix(0, 0), supervise.SnapshotOptions{UpdateID: "u1"}); err != nil {
		t.Fatal(err)
	}
	mockexec.WriteFile(t, db, []byte("half a restore"), 0o600)
	marker := fmt.Sprintf(`{"updateId":"u1","dataDir":%q,"reason":"stopped","writtenAtMs":1}`, dataDir)
	mockexec.WriteFile(t, layout.MarkerPath(), []byte(marker), 0o600)

	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, executable, "-test.run=^TestRestoreBootProcess$")
	cmd.Env = append(os.Environ(), restoreBootDirEnv+"="+root)
	// One writer for both streams keeps the order they were written in.
	var output bytes.Buffer
	cmd.Stdout, cmd.Stderr = &output, &output
	if err := cmd.Run(); err != nil {
		t.Fatalf("boot: %v\n%s", err, output.String())
	}
	restoring := strings.Index(output.String(), "finishing an interrupted restore of the database: 1 MB of 1 MB copied")
	bootstrap := strings.Index(output.String(), bootstrapStdoutPrefix)
	if restoring < 0 || bootstrap < 0 || restoring > bootstrap {
		t.Fatalf("restore line at %d, bootstrap at %d; want the restore reported first:\n%s", restoring, bootstrap, output.String())
	}
	if got, err := os.ReadFile(db); err != nil || string(got) != "live" {
		t.Fatalf("database = %q, %v; want the restore finished", got, err)
	}
}
