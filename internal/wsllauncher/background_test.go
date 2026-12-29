package wsllauncher

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"agent-overflow/internal/appidentity"
	"agent-overflow/internal/eventchan"
	"agent-overflow/internal/notify"

	"github.com/coder/websocket"
)

func TestBackgroundCacheIsolationAndRecovery(t *testing.T) {
	dir := t.TempDir()
	cache := NewBackgroundCache(dir, appidentity.ModeProd, "Ubuntu")
	check := func(c BackgroundCache, want string) {
		t.Helper()
		if got, err := c.Load(); err != nil || got != want {
			t.Fatalf("load %s = %q, %v, want %q", c.path, got, err, want)
		}
	}
	check(cache, "")
	if err := cache.Save("#123456"); err != nil {
		t.Fatal(err)
	}
	check(NewBackgroundCache(dir, appidentity.ModeProd, "ubuntu"), "#123456")
	for _, other := range []BackgroundCache{
		NewBackgroundCache(dir, appidentity.ModeProd, "../Debian"),
		NewBackgroundCache(dir, appidentity.ModeSoak, "Ubuntu"),
	} {
		check(other, "")
		if filepath.Dir(other.path) != dir {
			t.Fatalf("distro escaped config directory: %s", other.path)
		}
		if err := other.Save("#ffffff"); err != nil {
			t.Fatal(err)
		}
	}
	if err := cache.Save("red"); err == nil {
		t.Fatal("accepted invalid background")
	}
	check(cache, "#123456")
	for _, bad := range []string{"{", `"red"`} {
		if err := os.WriteFile(cache.path, []byte(bad), 0600); err != nil {
			t.Fatal(err)
		}
		if got, err := cache.Load(); got != "" || err == nil {
			t.Fatalf("corrupt cache: got %q, %v", got, err)
		}
	}
	if err := cache.Save("#abcdef"); err != nil {
		t.Fatal(err)
	}
	check(cache, "#abcdef")
	for _, name := range []string{"wsl.json", "window.json"} {
		if _, err := os.Stat(filepath.Join(dir, name)); !os.IsNotExist(err) {
			t.Fatalf("unexpected %s: %v", name, err)
		}
	}
}

func TestBackgroundCacheSkipsReplaysAndRetriesFailedWrites(t *testing.T) {
	dir := t.TempDir()
	cache := NewBackgroundCache(dir, appidentity.ModeProd, "Ubuntu")
	if err := cache.Save("#abcdef"); err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(cache.path)
	if err != nil {
		t.Fatal(err)
	}
	reopened := NewBackgroundCache(dir, appidentity.ModeProd, "Ubuntu")
	if _, err := reopened.Load(); err != nil {
		t.Fatal(err)
	}
	for _, c := range []*BackgroundCache{&cache, &reopened} {
		if err := c.Save("#ABCDEF"); err != nil {
			t.Fatal(err)
		}
		after, err := os.Stat(c.path)
		if err != nil || !os.SameFile(before, after) {
			t.Fatalf("unchanged color replaced the cache: %v", err)
		}
	}
	// A directory in place of the file makes the atomic rename fail.
	if err := os.Remove(cache.path); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(cache.path, 0700); err != nil {
		t.Fatal(err)
	}
	if err := cache.Save("#00212b"); err == nil {
		t.Fatal("expected failed write")
	}
	if err := os.Remove(cache.path); err != nil {
		t.Fatal(err)
	}
	if err := cache.Save("#00212b"); err != nil {
		t.Fatal(err)
	}
	if got, err := cache.Load(); err != nil || got != "#00212b" {
		t.Fatalf("retry saved %q, %v", got, err)
	}
}

func TestWindowBackgroundRejectsInvalidDirectives(t *testing.T) {
	var paints []string
	client, err := NewNotificationClient(NotificationClientConfig{
		WSURL: "ws://127.0.0.1/ws", Token: "test-token",
		Present:                func(notify.Send) error { return nil },
		HandleWindowBackground: func(hex string) { paints = append(paints, hex) },
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, raw := range []string{`"#fdf6e3"`, `null`, `{"hex":"#16161e"}`, `"#12345g"`, `" #abcdef"`, `"red"`, `{`} {
		if err := client.handleEvent(notificationEvent{
			Channel: string(eventchan.WindowBackground), Data: json.RawMessage(raw),
		}); err != nil {
			t.Fatal(err)
		}
		client.handlers.Wait()
	}
	if err := client.handleEvent(notificationEvent{
		Channel: string(eventchan.WindowBackground), Gap: true, Data: json.RawMessage(`"#ffffff"`),
	}); err != nil {
		t.Fatal(err)
	}
	client.handlers.Wait()
	if !slices.Equal(paints, []string{"#fdf6e3"}) {
		t.Fatalf("paints = %v", paints)
	}
}

func TestWindowBackgroundReconnectOrdersLiveBeforeReplayCompletion(t *testing.T) {
	const channel = string(eventchan.WindowBackground)
	wsURL := startBridgeStub(t, func(ctx context.Context, conn *websocket.Conn, connection int) error {
		sub, err := readClientFrame(ctx, conn)
		if err != nil {
			return err
		}
		if sub.Type != "subscribe" || !slices.Contains(sub.Channels, channel) {
			return fmt.Errorf("subscription = %+v", sub)
		}
		replay, err := readClientFrame(ctx, conn)
		if err != nil {
			return err
		}
		if seq, ok := replay.LastSeqByChannel[channel]; replay.Type != "replay" || !ok || seq != 0 {
			return fmt.Errorf("replay = %+v", replay)
		}
		// An older replay batch may follow the live color. On reconnect
		// the backend may have restarted with a lower sequence.
		if connection == 1 {
			if err := writeServerFrame(ctx, conn, notificationServerFrame{Type: "event", notificationEvent: notificationEvent{
				Channel: channel, Seq: 5, Data: json.RawMessage(`"#16161e"`),
			}}); err != nil {
				return err
			}
		}
		if err := writeServerFrame(ctx, conn, notificationServerFrame{Type: "batch", Events: []notificationEvent{
			{Channel: channel, Seq: 1, Data: json.RawMessage(`"#fdf6e3"`)},
		}}); err != nil {
			return err
		}
		return writeServerFrame(ctx, conn, notificationServerFrame{Type: "replay"})
	})
	var last string
	client, err := NewNotificationClient(NotificationClientConfig{
		WSURL: wsURL, Token: "test-token", Present: func(notify.Send) error { return nil },
		HandleWindowBackground: func(hex string) { last = hex },
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	for i, want := range []string{"#16161e", "#fdf6e3"} {
		connected, err := client.runConnection(ctx)
		client.handlers.Wait()
		if !connected || last != want {
			t.Fatalf("connection %d last color = %q, want %q (exit %v)", i+1, last, want, err)
		}
	}
}
