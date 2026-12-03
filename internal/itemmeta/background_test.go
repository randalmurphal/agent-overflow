package itemmeta

import "testing"

func TestIsWireOnly(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		raw  string
		want bool
	}{
		{name: "empty", raw: "", want: false},
		{name: "absent", raw: `{"source":"user"}`, want: false},
		{name: "false", raw: `{"wire_only":false}`, want: false},
		{name: "true", raw: `{"wire_only":true}`, want: true},
		{name: "true with siblings", raw: `{"wire_only":true,"agent_message":{"sender":"a"}}`, want: true},
		{name: "wrong type", raw: `{"wire_only":"true"}`, want: false},
		{name: "null", raw: `null`, want: false},
		{name: "array", raw: `["wire_only"]`, want: false},
		{name: "invalid json", raw: `{"wire_only":true`, want: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := IsWireOnly(tc.raw); got != tc.want {
				t.Fatalf("IsWireOnly(%q) = %v, want %v", tc.raw, got, tc.want)
			}
		})
	}
}

func TestDecodeBackground(t *testing.T) {
	t.Parallel()

	t.Run("empty and whitespace return zero value", func(t *testing.T) {
		t.Parallel()
		for _, raw := range []string{"", "   \n\t"} {
			got, err := DecodeBackground(raw)
			if err != nil {
				t.Fatalf("DecodeBackground(%q) unexpected error: %v", raw, err)
			}
			if got.WatchTask || got.ToolUseID != "" || got.OutputFile != "" || got.LiveBackgroundActive != nil || got.IsLiveBackgroundActive() {
				t.Fatalf("DecodeBackground(%q) = %+v, want zero value", raw, got)
			}
		}
	})

	t.Run("decodes full fields and ignores unknown sibling payload", func(t *testing.T) {
		t.Parallel()
		raw := `{"watch_task":true,"tool_use_id":"toolu_123","output_file":"/tmp/out.log","live_background_active":true,"input":{"huge":"ignored"}}`
		got, err := DecodeBackground(raw)
		if err != nil {
			t.Fatalf("DecodeBackground error: %v", err)
		}
		if !got.WatchTask || got.ToolUseID != "toolu_123" || got.OutputFile != "/tmp/out.log" {
			t.Fatalf("DecodeBackground fields = %+v", got)
		}
		if got.LiveBackgroundActive == nil || !*got.LiveBackgroundActive || !got.IsLiveBackgroundActive() {
			t.Fatalf("LiveBackgroundActive = %v, want true", got.LiveBackgroundActive)
		}
	})

	t.Run("distinguishes explicit false from absent live_background_active", func(t *testing.T) {
		t.Parallel()
		absent, err := DecodeBackground(`{"watch_task":true}`)
		if err != nil {
			t.Fatalf("absent error: %v", err)
		}
		if absent.LiveBackgroundActive != nil || absent.IsLiveBackgroundActive() {
			t.Fatalf("absent LiveBackgroundActive = %v, want nil", absent.LiveBackgroundActive)
		}

		explicitFalse, err := DecodeBackground(`{"live_background_active":false}`)
		if err != nil {
			t.Fatalf("explicitFalse error: %v", err)
		}
		if explicitFalse.LiveBackgroundActive == nil || *explicitFalse.LiveBackgroundActive || explicitFalse.IsLiveBackgroundActive() {
			t.Fatalf("explicitFalse LiveBackgroundActive = %v, want non-nil false", explicitFalse.LiveBackgroundActive)
		}
	})

	t.Run("returns error on malformed json", func(t *testing.T) {
		t.Parallel()
		if _, err := DecodeBackground(`{invalid`); err == nil {
			t.Fatal("DecodeBackground({invalid) returned nil error, want error")
		}
	})
}
