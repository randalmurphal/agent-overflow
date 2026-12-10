//go:build nogui

package main

import "agent-overflow/internal/boot"

// desktopConfig is empty: the nogui build opens no window.
func desktopConfig() boot.DesktopConfig { return boot.DesktopConfig{} }
