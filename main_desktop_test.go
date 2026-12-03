//go:build !nogui

package main

import (
	"runtime"
	"strings"
	"testing"

	"github.com/wailsapp/wails/v3/pkg/application"
)

// macOS must quit when the last window closes, matching the Wails default
// on Linux/Windows. The framework defaults this to FALSE on macOS; without
// the override, closing the window leaves a headless backend (transport
// server, SQLite handle, provider subprocesses) running with no tray, menu,
// or reopenable window -- ServiceShutdown never fires until Force Quit.
func TestDesktopApplicationOptionsQuitOnLastWindowClosed(t *testing.T) {
	opts := desktopApplicationOptions("Agent Overflow")
	if !opts.Mac.ApplicationShouldTerminateAfterLastWindowClosed {
		t.Fatal("Mac.ApplicationShouldTerminateAfterLastWindowClosed must be true: closing the last window on macOS would otherwise leave a zombie headless backend")
	}
	if opts.Name != "Agent Overflow" {
		t.Fatalf("Name = %q, want %q", opts.Name, "Agent Overflow")
	}
}

func TestInstallDesktopMenuStripsNativeZoomOnDarwin(t *testing.T) {
	for _, goos := range []string{"linux", "windows"} {
		var elsewhere recordedMenus
		installDesktopMenu(&elsewhere, goos)
		if len(elsewhere.set) != 0 {
			t.Fatalf("installDesktopMenu(%q) set %d menus, want 0", goos, len(elsewhere.set))
		}
	}

	if runtime.GOOS == "darwin" {
		// macOS's default AppMenu reads the application name, which desktop
		// entry points create via application.New before installing the menu.
		application.New(application.Options{
			Name:                        "Agent Overflow",
			DisableDefaultSignalHandler: true,
		})
	}
	var menus recordedMenus
	installDesktopMenu(&menus, "darwin")
	if len(menus.set) != 1 {
		t.Fatalf("installDesktopMenu(\"darwin\") set %d menus, want 1", len(menus.set))
	}
	menu := menus.set[0]

	for _, role := range []application.Role{application.ResetZoom, application.ZoomIn, application.ZoomOut} {
		if item := menu.FindByRole(role); item != nil {
			t.Errorf("macOS application menu still contains native zoom role %v (%q)", role, item.Label())
		}
	}

	forbiddenAccels := map[string]bool{
		"cmd+0":  true,
		"cmd++":  true,
		"cmd+=":  true,
		"cmd+-":  true,
		"ctrl+0": true,
		"ctrl++": true,
		"ctrl+=": true,
		"ctrl+-": true,
	}
	walkMenu(menu, func(item *application.MenuItem) {
		accel := strings.ToLower(item.GetAccelerator())
		if forbiddenAccels[accel] {
			t.Errorf("macOS application menu item %q still claims zoom accelerator %q", item.Label(), item.GetAccelerator())
		}
	})

	wantRoles := []application.Role{
		application.FileMenu,
		application.EditMenu,
		application.ViewMenu,
		application.WindowMenu,
		application.HelpMenu,
		application.Reload,
		application.ToggleFullscreen,
		application.Copy,
		application.Paste,
		application.Quit,
	}
	if runtime.GOOS == "darwin" {
		wantRoles = append(wantRoles, application.AppMenu)
	}
	for _, role := range wantRoles {
		if menu.FindByRole(role) == nil {
			t.Errorf("macOS application menu missing expected role %v", role)
		}
	}

	view := menu.FindByRole(application.ViewMenu)
	if view == nil || view.GetSubmenu() == nil {
		t.Fatal("View submenu missing")
	}
	prevSep := false
	for i := 0; ; i++ {
		item := view.GetSubmenu().ItemAt(i)
		if item == nil {
			break
		}
		if item.IsSeparator() && prevSep {
			t.Fatalf("View submenu has adjacent separators at index %d", i)
		}
		prevSep = item.IsSeparator()
	}
}

func walkMenu(menu *application.Menu, visit func(*application.MenuItem)) {
	if menu == nil {
		return
	}
	for i := 0; ; i++ {
		item := menu.ItemAt(i)
		if item == nil {
			return
		}
		visit(item)
		if sub := item.GetSubmenu(); sub != nil {
			walkMenu(sub, visit)
		}
	}
}
