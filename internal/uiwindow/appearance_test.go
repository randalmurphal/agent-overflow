package uiwindow

import (
	"errors"
	"maps"
	"testing"

	"github.com/wailsapp/wails/v3/pkg/application"
)

func TestWindowBackgroundAndCreationTheme(t *testing.T) {
	for _, tc := range []struct {
		hex    string
		mode   application.Theme
		bg, fg uint32
	}{
		{"", application.Dark, 0x1e1616, 0xffffff},
		{"corrupt", application.Dark, 0x1e1616, 0xffffff},
		{"#00212b", application.Dark, 0x2b2100, 0xffffff},
		{"#fdf6e3", application.Light, 0xe3f6fd, 0},
		{"#757575", application.Dark, 0x757575, 0xffffff},
		{"#767676", application.Light, 0x767676, 0},
		{"#0000ff", application.Dark, 0xff0000, 0xffffff},
		{"#00ff00", application.Light, 0x00ff00, 0},
	} {
		opts := application.WebviewWindowOptions{BackgroundColour: BackgroundColour(tc.hex)}
		seedCaption(&opts, 21999)
		if opts.BackgroundColour.Alpha != 255 || opts.Windows.Theme != tc.mode || opts.Windows.CustomTheme != (application.ThemeSettings{}) {
			t.Fatalf("%q: Win10 theme = %+v", tc.hex, opts.Windows)
		}
		seedCaption(&opts, 22000)
		theme := opts.Windows.CustomTheme
		for _, c := range []*application.WindowTheme{theme.DarkModeActive, theme.DarkModeInactive, theme.LightModeActive, theme.LightModeInactive} {
			if opts.Windows.Theme != tc.mode || c == nil || *c.TitleBarColour != tc.bg || *c.BorderColour != tc.bg || *c.TitleTextColour != tc.fg {
				t.Fatalf("%q: Win11 theme = %+v", tc.hex, opts.Windows)
			}
		}
	}
}

func TestCaptionAttributesAcrossBuildsAndHighContrast(t *testing.T) {
	ground := captionFor(BackgroundColour("#00212b"))
	for _, tc := range []struct {
		build    uint32
		contrast bool
		want     map[uint32]uint32
	}{
		{18984, false, nil},
		{18985, false, map[uint32]uint32{20: 1}},
		{21999, true, map[uint32]uint32{20: 0}},
		{22000, false, map[uint32]uint32{20: 1, 34: 0x2b2100, 35: 0x2b2100, 36: 0xffffff}},
		{22000, true, map[uint32]uint32{20: 0, 34: 0xffffffff, 35: 0xffffffff, 36: 0xffffffff}},
		{22621, false, map[uint32]uint32{20: 1, 34: 0x2b2100, 35: 0x2b2100, 36: 0xffffff}},
	} {
		got := map[uint32]uint32{}
		failure := errors.New("DWM failed")
		err := ground.apply(tc.build, tc.contrast, func(attr, value uint32) error {
			got[attr] = value
			if attr == 35 {
				return failure
			}
			return nil
		})
		if !maps.Equal(got, tc.want) || errors.Is(err, failure) != (tc.build >= 22000) {
			t.Fatalf("build %d contrast %t: attributes = %x, error = %v", tc.build, tc.contrast, got, err)
		}
	}
}
