package contextpolicy

import "strconv"

// Limits are evidence for one exact model. Zero means unknown.
type Limits struct {
	Base          int `json:"base"`
	Max           int `json:"max"`
	UsablePercent int `json:"usablePercent"`
}

type Native struct {
	Window        int    `json:"window"`
	WindowSource  string `json:"windowSource"`
	Percent       int    `json:"percent"`
	Tokens        int    `json:"tokens"`
	CompactSource string `json:"compactSource"`
}

// Overrides contains only the fields AO owns at launch. Codex resolves a
// percentage against its workspace config when no window is pinned.
type Overrides struct{ Window, Percent, Tokens int }

type Resolution struct {
	Window        int       `json:"window"`
	WindowSource  string    `json:"windowSource"`
	Percent       int       `json:"percent"`
	Tokens        int       `json:"tokens"`
	CompactSource string    `json:"compactSource"`
	Capped        bool      `json:"capped"`
	Send          Overrides `json:"-"`
}

type Layers struct {
	Provider, Model, Thread Preference
}

func Resolve(name string, limits Limits, native Native, prefs Layers) Resolution {
	r := Resolution{Window: native.Window, WindowSource: native.WindowSource, Percent: native.Percent, Tokens: native.Tokens, CompactSource: native.CompactSource}
	if r.Window == 0 {
		r.Window = limits.Base
	}
	for _, layer := range []struct {
		p      Preference
		source string
	}{{prefs.Provider, "Provider setting"}, {prefs.Model, "Model override"}, {prefs.Thread, "This thread"}} {
		p := layer.p
		var w int
		switch p.Window {
		case "base":
			w = limits.Base
		case "max":
			if limits.Max > limits.Base {
				w = limits.Max
			}
		case "tokens":
			w = p.Size
		}
		if w > 0 {
			r.Window = w
			r.WindowSource = layer.source
			r.Send.Window = w
		}
		switch p.Compact {
		case "percent":
			r.Percent, r.Tokens = p.Threshold, 0
			r.Send.Percent, r.Send.Tokens = p.Threshold, 0
			r.CompactSource = layer.source
		case "tokens":
			r.Tokens, r.Percent = p.Threshold, 0
			r.Send.Tokens, r.Send.Percent = p.Threshold, 0
			r.CompactSource = layer.source
		}
	}
	if limits.Max > 0 && r.Window > limits.Max {
		r.Window = limits.Max
		r.Capped = true
		r.Send.Window = min(r.Send.Window, r.Window)
	}
	if name == "codex" && r.Percent == 0 && r.Tokens == 0 && r.Window > 0 {
		r.Percent = 90
	}
	if r.Percent > 0 {
		r.Tokens = r.Window * r.Percent / 100
	}
	if r.Window > 0 {
		limit := r.Window
		if name == "codex" {
			limit = limit * 90 / 100
		}
		if r.Tokens > limit {
			r.Capped = true
			r.Tokens = limit
			if name != "codex" || r.Send.Window > 0 {
				r.Send.Tokens = min(r.Send.Tokens, limit)
			}
		}
	}
	return r
}

func (o Overrides) AgyValue() string {
	if o.Percent > 0 {
		return strconv.Itoa(o.Percent) + "%"
	}
	if o.Tokens > 0 {
		return strconv.Itoa(o.Tokens)
	}
	return ""
}
