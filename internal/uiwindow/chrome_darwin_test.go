package uiwindow

import (
	"strings"
	"testing"
)

func TestChromeFollowsLiveFullscreenOncePerChange(t *testing.T) {
	var c macChrome
	var scripts []string
	exec := func(js string) { scripts = append(scripts, js) }
	c.update(false, true, exec) // restored before the page is ready
	if len(scripts) != 0 {
		t.Fatal("queued chrome for a document that is not ready")
	}
	c.update(true, true, exec)
	c.update(true, true, exec) // ticket retry
	c.update(false, true, exec)
	c.update(false, false, exec)
	c.update(false, false, exec)
	c.update(false, true, exec)
	if len(scripts) != 3 || !strings.Contains(scripts[0], "fullscreen:true") ||
		!strings.Contains(scripts[1], "fullscreen:false") || scripts[2] != scripts[0] {
		t.Fatalf("unexpected deliveries: %v", scripts)
	}
}
