package contextpolicy

import "testing"

func TestContextLayers(t *testing.T) {
	limits := Limits{Base: 272000, Max: 872000, UsablePercent: 95}
	native := Native{Window: 600000, WindowSource: "config.toml", Tokens: 400000, CompactSource: "config.toml"}
	p := Layers{}
	for _, tt := range []struct {
		set  func()
		send Overrides
		w, c int
		src  string
	}{
		{func() {}, Overrides{}, 600000, 400000, "config.toml"},
		{func() { p.Provider = Preference{Window: "max"} }, Overrides{Window: 872000}, 872000, 400000, "Provider setting"},
		{func() { p.Model = Preference{Compact: "percent", Threshold: 30} }, Overrides{Window: 872000, Percent: 30}, 872000, 261600, "Provider setting"},
		{func() { p.Thread = Preference{Window: "base"} }, Overrides{Window: 272000, Percent: 30}, 272000, 81600, "This thread"},
		{func() { p.Thread = Preference{}; p.Model = Preference{}; p.Provider = Preference{} }, Overrides{}, 600000, 400000, "config.toml"},
	} {
		tt.set()
		r := Resolve("codex", limits, native, p)
		if r.Send != tt.send || r.Window != tt.w || r.Tokens != tt.c || r.WindowSource != tt.src {
			t.Fatalf("%+v => %+v", p, r)
		}
	}
}
func TestUnknownAndChangedModelLimits(t *testing.T) {
	p := Layers{Provider: Preference{Window: "max", Compact: "tokens", Threshold: 700000}}
	for _, size := range []int{0, 450000, 1300000, 0} {
		r := Resolve("codex", Limits{Max: size}, Native{}, p)
		if r.Send.Window != size || r.Capped != (size == 450000) {
			t.Fatalf("%d: %+v", size, r)
		}
	}
}
func TestContextValidation(t *testing.T) {
	for _, tt := range []struct {
		name string
		p    Preference
	}{
		{"codex", Preference{Window: "bad"}}, {"codex", Preference{Size: 1}},
		{"agy", Preference{Window: "max"}}, {"claude", Preference{Window: "tokens", Size: 99999}},
		{"claude", Preference{Compact: "tokens", Threshold: 1}}, {"codex", Preference{Compact: "percent", Threshold: 91}},
		{"agy", Preference{Compact: "tokens", Threshold: -1}}, {"codex", Preference{Threshold: 50}},
	} {
		if tt.p.Validate(tt.name) == nil {
			t.Errorf("accepted %+v", tt)
		}
	}
}

func TestContextInheritedCodexWindowLimitsDisplayOnly(t *testing.T) {
	limits := Limits{Base: 272000, Max: 872000}
	layers := Layers{Thread: Preference{Compact: "tokens", Threshold: 500000}}
	for _, tc := range []struct{ native, want int }{{0, 244800}, {700000, 500000}, {300000, 270000}} {
		r := Resolve("codex", limits, Native{Window: tc.native}, layers)
		if r.Send != (Overrides{Tokens: 500000}) || r.Tokens != tc.want {
			t.Fatalf("native %d: %+v", tc.native, r)
		}
	}
}
