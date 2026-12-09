package stringsx

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestClipRunes(t *testing.T) {
	cases := []struct {
		name     string
		in       string
		maxBytes int
		want     string
	}{
		{"shorter than max", "hello", 10, "hello"},
		{"equal to max", "hello", 5, "hello"},
		{"longer than max truncates", "hello world", 5, "hello"},
		{"empty string", "", 5, ""},
		{"zero max", "hello", 0, ""},
		{"negative max", "hello", -1, ""},
		// "é" is two bytes: a cut at 1 or 3 lands mid-rune and must back
		// off to the boundary below it.
		{"cut inside the first rune", "éa", 1, ""},
		{"cut on a rune boundary", "éa", 2, "é"},
		{"cut inside the second rune", "aéb", 2, "a"},
		{"three-byte rune backs off", "日本", 4, "日"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := ClipRunes(tc.in, tc.maxBytes)
			if got != tc.want {
				t.Errorf("ClipRunes(%q, %d) = %q, want %q", tc.in, tc.maxBytes, got, tc.want)
			}
		})
	}
}

func TestTailRunes(t *testing.T) {
	cases := []struct {
		name     string
		in       string
		maxBytes int
		want     string
	}{
		{"shorter than max", "hello", 10, "hello"},
		{"equal to max", "hello", 5, "hello"},
		{"longer than max keeps the end", "hello world", 5, "world"},
		{"empty string", "", 5, ""},
		{"zero max", "hello", 0, ""},
		{"negative max", "hello", -1, ""},
		{"cut inside the last rune", "aé", 1, ""},
		{"cut on a rune boundary", "aé", 2, "é"},
		{"three-byte rune advances", "日本", 4, "本"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := TailRunes(tc.in, tc.maxBytes)
			if got != tc.want {
				t.Errorf("TailRunes(%q, %d) = %q, want %q", tc.in, tc.maxBytes, got, tc.want)
			}
		})
	}
}

// TestClipAndTailRunesNeverTearRunes sweeps every byte offset of a
// three-byte-per-rune string: both cuts must stay valid UTF-8 and must
// never exceed the byte budget they were given.
func TestClipAndTailRunesNeverTearRunes(t *testing.T) {
	s := strings.Repeat("日", 10)
	for n := -1; n <= len(s)+1; n++ {
		clipped := ClipRunes(s, n)
		if !utf8.ValidString(clipped) {
			t.Fatalf("ClipRunes(%d) = %q is not valid UTF-8", n, clipped)
		}
		if n < len(s) && len(clipped) > max(n, 0) {
			t.Fatalf("ClipRunes(%d) returned %d bytes", n, len(clipped))
		}
		tail := TailRunes(s, n)
		if !utf8.ValidString(tail) {
			t.Fatalf("TailRunes(%d) = %q is not valid UTF-8", n, tail)
		}
		if n < len(s) && len(tail) > max(n, 0) {
			t.Fatalf("TailRunes(%d) returned %d bytes", n, len(tail))
		}
	}
}

func TestCompleteRunePrefix(t *testing.T) {
	t.Parallel()
	euro := []byte("€") // three bytes
	for name, tc := range map[string]struct {
		in   []byte
		want int
	}{
		"empty":            {nil, 0},
		"ascii":            {[]byte("abc"), 3},
		"whole rune":       {append([]byte("a"), euro...), 4},
		"one byte of rune": {append([]byte("a"), euro[:1]...), 1},
		"two bytes":        {append([]byte("a"), euro[:2]...), 1},
		"only partial":     {euro[:2], 0},
		"invalid tail":     {[]byte{'a', 0xff}, 2},
	} {
		if got := CompleteRunePrefix(tc.in); got != tc.want {
			t.Errorf("%s: CompleteRunePrefix(%q) = %d, want %d", name, tc.in, got, tc.want)
		}
		if got := CompleteRunePrefix(string(tc.in)); got != tc.want {
			t.Errorf("%s: CompleteRunePrefix(string %q) = %d, want %d", name, tc.in, got, tc.want)
		}
	}
}

func TestTruncateRunes(t *testing.T) {
	cases := []struct {
		name   string
		in     string
		n      int
		suffix string
		want   string
	}{
		{"shorter than n", "hello", 10, "...", "hello"},
		{"exactly n runes", "hello", 5, "...", "hello"},
		{"longer than n gets the suffix", "hello world", 5, "...", "hello..."},
		{"empty suffix is a plain cut", "hello world", 5, "", "hello"},
		{"counts runes not bytes", "日本語テキスト", 3, "…", "日本語…"},
		{"multi-byte input of n runes is kept", "日本語", 3, "...", "日本語"},
		{"empty string", "", 3, "...", ""},
		{"zero n", "hello", 0, "...", ""},
		{"negative n", "hello", -1, "...", ""},
		{"an invalid byte counts as one rune", "a\xffbc", 2, "", "a\xff"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := TruncateRunes(tc.in, tc.n, tc.suffix); got != tc.want {
				t.Fatalf("TruncateRunes(%q, %d, %q) = %q, want %q", tc.in, tc.n, tc.suffix, got, tc.want)
			}
		})
	}
}
