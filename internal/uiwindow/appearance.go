package uiwindow

import (
	"errors"
	"fmt"

	"agent-overflow/internal/theme"

	"github.com/wailsapp/wails/v3/pkg/application"
)

// BackgroundColour resolves a cached ground for window construction.
// A missing or corrupt cache uses the same dark fallback in both shells.
func BackgroundColour(hex string) application.RGBA {
	r, g, b, err := theme.ParseHexColor(hex)
	if err != nil {
		return application.NewRGBA(22, 22, 30, 255)
	}
	return application.NewRGBA(r, g, b, 255)
}

type caption struct {
	dark             bool
	background, text uint32 // Windows COLORREF (0x00BBGGRR)
}

func captionFor(c application.RGBA) caption {
	result := caption{background: uint32(c.Red) | uint32(c.Green)<<8 | uint32(c.Blue)<<16}
	if theme.DarkBackground(c.Red, c.Green, c.Blue) {
		result.dark = true
		result.text = 0xffffff
	}
	return result
}

const (
	immersiveBuild     = 18985
	captionColourBuild = 22000
)

func seedCaption(opts *application.WebviewWindowOptions, build uint32) {
	c := captionFor(opts.BackgroundColour)
	// SystemDefault would let Wails overwrite live app colors on OS changes.
	opts.Windows.Theme = application.Light
	if c.dark {
		opts.Windows.Theme = application.Dark
	}
	if build < captionColourBuild {
		return
	}
	colors := &application.WindowTheme{
		TitleBarColour: &c.background, TitleTextColour: &c.text, BorderColour: &c.background,
	}
	opts.Windows.CustomTheme = application.ThemeSettings{
		DarkModeActive: colors, DarkModeInactive: colors,
		LightModeActive: colors, LightModeInactive: colors,
	}
}

// DWM values are four-byte BOOLs or COLORREFs. Try every supported
// attribute even if a previous one failed, especially on a contrast reset.
func (c caption) apply(build uint32, contrast bool, write func(uint32, uint32) error) error {
	const (
		immersiveDarkMode = 20
		borderColor       = 34
		captionColor      = 35
		textColor         = 36
		useDefault        = 0xffffffff
	)
	if build < immersiveBuild {
		return nil
	}
	var err error
	set := func(attr, value uint32) {
		if failure := write(attr, value); failure != nil {
			err = errors.Join(err, fmt.Errorf("DwmSetWindowAttribute(%d): %w", attr, failure))
		}
	}
	var dark uint32
	if c.dark && !contrast {
		dark = 1
	}
	set(immersiveDarkMode, dark)
	if build >= captionColourBuild {
		if contrast {
			c.background, c.text = useDefault, useDefault
		}
		set(captionColor, c.background)
		set(textColor, c.text)
		set(borderColor, c.background)
	}
	return err
}
