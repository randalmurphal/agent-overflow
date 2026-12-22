package wsllauncher

import (
	"encoding/binary"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"
	"testing/iotest"
	"unicode/utf16"
	"unicode/utf8"
)

// utf16LE is text as wsl.exe writes it, without a BOM.
func utf16LE(text string) string {
	var out []byte
	for _, unit := range utf16.Encode([]rune(text)) {
		out = binary.LittleEndian.AppendUint16(out, unit)
	}
	return string(out)
}

const (
	utf16BOM      = "\xFF\xFE"
	testBootstrap = `__AO_BOOTSTRAP__: {"port":54321,"token":"s3cret-token","pageUrl":"http://127.0.0.1:54321/"}` + "\n"
)

// readsOf is the ways one stream can arrive.
var readsOf = map[string]func(io.Reader) io.Reader{
	"whole":          func(r io.Reader) io.Reader { return r },
	"byte by byte":   iotest.OneByteReader,
	"data with EOF":  iotest.DataErrReader,
	"in half buffer": iotest.HalfReader,
}

func TestWSLStreamLinesDecodeWhateverEncodingEachWasWrittenIn(t *testing.T) {
	for _, tc := range []struct {
		name, stream string
		want         []string
		// wholeOnly is a stream whose first line cannot be told from UTF-8
		// before all of it arrived.
		wholeOnly bool
	}{
		{name: "UTF-8", stream: "one\r\n\ntwo é\nthree", want: []string{"one", "", "two é", "three"}},
		{name: "UTF-16 with CRLF", stream: utf16LE("The Windows Subsystem for Linux\r\n\r\nError code: 0x80072746\r\n"),
			want: []string{"The Windows Subsystem for Linux", "", "Error code: 0x80072746"}},
		{name: "UTF-16 with a BOM", stream: utf16BOM + utf16LE("first\r\nsecond\r\n"), want: []string{"first", "second"}},
		{name: "UTF-16 with LF alone", stream: utf16LE("first\n\nsecond\n"), want: []string{"first", "", "second"}},
		{name: "UTF-16 without a last line ending", stream: utf16LE("first\r\nlast"), want: []string{"first", "last"}},
		{name: "UTF-16 cut inside its last code unit", stream: strings.TrimSuffix(utf16LE("first\r\nlast"), "\x00"),
			want: []string{"first", "las"}},
		// U+4E0A and U+0A05 each hold a 0A byte that ends no line.
		{name: "UTF-16 characters that hold a 0A byte", stream: utf16LE("wsl: 在此系统上 \u0A05\r\nnext\r\n"),
			want: []string{"wsl: 在此系统上 \u0A05", "next"}},
		{name: "UTF-16 with no ASCII before a 0A byte", stream: utf16LE("在此系统上\r\nnext\r\n") + "after\n",
			want: []string{"在此系统上", "next", "after"}, wholeOnly: true},
		{name: "UTF-16 before UTF-8", stream: utf16LE("wsl: a warning\r\n") + "ready\nset\n", want: []string{"wsl: a warning", "ready", "set"}},
		{name: "UTF-8 before UTF-16", stream: "ready\n" + utf16LE("wsl: a warning\r\n") + "set\n", want: []string{"ready", "wsl: a warning", "set"}},
		{name: "an unfinished UTF-16 line before a protocol line", stream: utf16LE("wsl: a warning") + "\n__AO_UPDATE__:{}\n",
			want: []string{"wsl: a warning", "__AO_UPDATE__:{}"}},
		{name: "a protocol line inside a UTF-16 line feed", stream: strings.TrimSuffix(utf16LE("wsl: a warning\r\n"), "\x00") + "__AO_UPDATE__:{}\n\x00after\n",
			want: []string{"wsl: a warning", "__AO_UPDATE__:{}", "after"}},
		{name: "neither encoding", stream: "caf\xe9\nnext\n", want: []string{"caf\uFFFD", "next"}},
	} {
		for how, reads := range readsOf {
			if tc.wholeOnly && how != "whole" {
				continue
			}
			t.Run(tc.name+", "+how, func(t *testing.T) {
				var got []string
				scanner := newStreamScanner(reads(strings.NewReader(tc.stream)))
				for scanner.Scan() {
					got = append(got, scanner.Text())
				}
				if err := scanner.Err(); err != nil {
					t.Fatal(err)
				}
				if !slices.Equal(got, tc.want) {
					t.Fatalf("lines = %q, want %q", got, tc.want)
				}
			})
		}
	}
}

// A protocol line is read whole wherever the diagnostic before it was cut,
// while the stream stays open, and so is the one after the rest of the
// diagnostic. A cut after one byte is left out: that byte is all there is of
// the diagnostic, and nothing tells it from UTF-8.
func TestADiagnosticCutAtAnyByteDoesNotCostAProtocolLine(t *testing.T) {
	const (
		started = `__AO_UPDATE__:{"type":"started","pid":7}`
		result  = `__AO_UPDATE__:{"type":"result","outcome":"ok"}`
	)
	diagnostic := utf16LE("wsl: a warning\r\n")
	for cut := 2; cut <= len(diagnostic); cut++ {
		// rest is what follows the first protocol line: the other half of
		// the diagnostic, or nothing.
		for how, rest := range map[string]string{"split": diagnostic[cut:], "cut short": ""} {
			t.Run(fmt.Sprintf("%s at %d", how, cut), func(t *testing.T) {
				r, w := io.Pipe()
				defer closeForTest(t, r)
				scanner := newStreamScanner(r)
				for _, tc := range []struct{ before, line string }{{diagnostic[:cut], started}, {rest, result}} {
					go func() { _, _ = io.WriteString(w, tc.before+tc.line+"\n") }()
					for scanner.Scan() && scanner.Text() != tc.line {
						if strings.Contains(scanner.Text(), protocolPrefix) {
							t.Fatalf("read %q, want the line %q", scanner.Text(), tc.line)
						}
					}
					if scanner.Text() != tc.line {
						t.Fatalf("the stream ended without %q: %v", tc.line, scanner.Err())
					}
				}
			})
		}
	}
}

// The same for a line feed that is whole but out of step with its line,
// which lost a byte.
func TestALineFeedOutOfStepDoesNotCostTheProtocolLineAfterIt(t *testing.T) {
	const line = `__AO_UPDATE__:{"type":"result","outcome":"ok"}`
	diagnostic := utf16LE("wsl: a warning\r\n")
	for lost := 2; lost < len(diagnostic)-2; lost++ {
		r, w := io.Pipe()
		go func() { _, _ = io.WriteString(w, diagnostic[:lost]+diagnostic[lost+1:]+line+"\n") }()
		scanner := newStreamScanner(r)
		for scanner.Scan() && !strings.Contains(scanner.Text(), protocolPrefix) {
		}
		if scanner.Text() != line {
			t.Errorf("without byte %d: read %q, want %q", lost, scanner.Text(), line)
		}
		closeForTest(t, r)
	}
}

// A line that is misread, because half of it had arrived and looked like a
// UTF-8 line, costs that line only: the protocol line after it is read.
func TestAMisreadWSLLineDoesNotCostTheProtocolLineAfterIt(t *testing.T) {
	stream := utf16LE("在此系统上\r\n") + testBootstrap
	bs, err := readBootstrapLine(t.Context(), iotest.OneByteReader(strings.NewReader(stream)), DefaultBootstrapPrefix, func(line string) {
		if !utf8.ValidString(line) || strings.ContainsRune(line, 0) {
			t.Errorf("logged %q", line)
		}
	})
	if err != nil || bs.Port != 54321 {
		t.Fatalf("bootstrap = %+v, %v", bs, err)
	}
}

// The line that decides a boot is returned while the stream stays open.
func TestAUTF8LineIsReadWithoutWaitingForTheNext(t *testing.T) {
	r, w := io.Pipe()
	defer closeForTest(t, r)
	go func() { _, _ = io.WriteString(w, utf16LE("wsl: a warning\r\n")+testBootstrap) }()
	bs, err := readBootstrapLine(t.Context(), r, DefaultBootstrapPrefix, nil)
	if err != nil || bs.Token != "s3cret-token" {
		t.Fatalf("bootstrap = %+v, %v", bs, err)
	}
}

func closeForTest(t *testing.T, c io.Closer) {
	t.Helper()
	if err := c.Close(); err != nil {
		t.Errorf("close: %v", err)
	}
}

func TestDecodeWSLText(t *testing.T) {
	for _, tc := range []struct{ name, raw, want string }{
		{"empty", "", ""},
		{"UTF-8 of an even length", "sh: not found\n", "sh: not found"},
		{"UTF-16", utf16LE("There is no distribution\r\nwith the supplied name.\r\n"), "There is no distribution\nwith the supplied name."},
		{"UTF-16 with a BOM, then UTF-8", utf16BOM + utf16LE("wsl: a warning\r\n") + "cp: no space left\n", "wsl: a warning\ncp: no space left"},
		{"a bootstrap record", "x\n" + testBootstrap, "x\n__AO_BOOTSTRAP__: (record not logged)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := DecodeWSLText([]byte(tc.raw)); got != tc.want {
				t.Fatalf("DecodeWSLText = %q, want %q", got, tc.want)
			}
		})
	}
}

// The session token reaches neither an error nor a log line, on any path
// that quotes what the child wrote.
func TestTheBootstrapTokenIsNeverQuoted(t *testing.T) {
	const token = "s3cret-token"
	for _, record := range []string{
		`{"token":"s3cret-token"`,
		`"s3cret-token"`,
		`{"token":"s3cret-token","pageUrl":"http://127.0.0.1:1/"}`,
	} {
		_, err := readBootstrapLine(t.Context(), strings.NewReader(DefaultBootstrapPrefix+" "+record+"\n"), DefaultBootstrapPrefix, nil)
		if err == nil || strings.Contains(err.Error(), token) {
			t.Errorf("the error of record %s = %v, want one without the token", record, err)
		}
	}

	const redacted = "__AO_BOOTSTRAP__: (record not logged)"
	sink := newLineSink()
	stdout := "chatter " + testBootstrap + testBootstrap + testBootstrap
	if _, err := readBootstrapLine(t.Context(), strings.NewReader(stdout), DefaultBootstrapPrefix, sink.drop); err != nil {
		t.Fatal(err)
	}
	drainStderr(strings.NewReader(testBootstrap), sink.drop)
	got := []string{sink.next(t), sink.next(t), sink.next(t)}
	slices.Sort(got)
	if want := []string{redacted, redacted, "chatter " + redacted}; !slices.Equal(got, want) {
		t.Fatalf("logged %q, want %q", got, want)
	}
}
