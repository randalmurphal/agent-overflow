package posttags

import (
	"fmt"
	"runtime"
	"slices"
	"strings"
	"testing"
)

// want is a segment as a case writes it: "s:" scratch, "p:" a closed post,
// "u:" one left open, with its needs after a slash.
func render(segments []Text) []string {
	out := []string{}
	for _, segment := range segments {
		kind := "s"
		if segment.Segment.Post {
			kind = "u"
			if segment.Segment.Closed {
				kind = "p"
			}
		}
		if segment.Segment.Needs != "" {
			kind += "/" + segment.Segment.Needs
		}
		out = append(out, kind+":"+segment.Text)
	}
	return out
}

var cases = []struct {
	name, block string
	want        []string
	output      Output
}{
	{"empty", "", nil, Output{}},
	{"scratch alone", "just notes", []string{"s:just notes"}, Output{}},
	{"trailing break kept", "notes\n", []string{"s:notes\n"}, Output{}},
	{"one post", "<ao:post>\nHello\n</ao:post>\n", []string{"p:Hello"}, Output{Posts: 1}},
	{"closing line at the end", "<ao:post>\nHello\n</ao:post>", []string{"p:Hello"}, Output{Posts: 1}},
	{"crlf", "a\r\n<ao:post>\r\nHello\r\nthere\r\n</ao:post>\r\nb\r\n", []string{"s:a", "p:Hello\r\nthere", "s:b\r\n"}, Output{Posts: 1}},
	{"scratch around posts", "one\n<ao:post>\nA\n</ao:post>\ntwo\n<ao:post>\nB\n</ao:post>\nthree", []string{"s:one", "p:A", "s:two", "p:B", "s:three"}, Output{Posts: 2}},
	{"blank text between posts", "\n\n<ao:post>\nA\n</ao:post>\n \n\t\n<ao:post>\nB\n</ao:post>\n\n", []string{"p:A", "p:B"}, Output{Posts: 2}},
	{"needs", "<ao:post needs=\"decision\">\nA\n</ao:post>\n<ao:post needs=\"review\">\nB\n</ao:post>\n<ao:post needs=\"problem\">\nC\n</ao:post>\n<ao:post needs=\"none\">\nD\n</ao:post>",
		[]string{"p/decision:A", "p/review:B", "p/problem:C", "p/none:D"}, Output{Posts: 4}},
	{"empty and blank posts", "<ao:post>\n</ao:post>\n<ao:post needs=\"review\">\n \n\t\n</ao:post>\n", nil, Output{}},
	{"indentation, blank lines and hard breaks", "<ao:post>\n\n    code\n\n\nline  \nnext  \n\n</ao:post>", []string{"p:\n    code\n\n\nline  \nnext  \n"}, Output{Posts: 1}},
	{"unclosed post", "<ao:post needs=\"decision\">\nHello\nmore", []string{"u/decision:Hello\nmore"}, Output{Unclosed: true}},
	{"unclosed empty post", "a\n<ao:post>", []string{"s:a"}, Output{}},
	{"closed then unclosed", "<ao:post>\nA\n</ao:post>\n<ao:post>\nB", []string{"p:A", "u:B"}, Output{Posts: 1, Unclosed: true}},
	{"quiet", "<ao:quiet/>\n", nil, Output{Quiet: true}},
	{"quiet at the end", "nothing new\n<ao:quiet/>", []string{"s:nothing new"}, Output{Quiet: true}},
	{"quiet twice after a post", "<ao:post>\nA\n</ao:post>\n<ao:quiet/>\n<ao:quiet/>", []string{"p:A"}, Output{Posts: 1, Quiet: true}},
	{"quiet inside a post is text", "<ao:post>\n<ao:quiet/>\n</ao:post>", []string{"p:<ao:quiet/>"}, Output{Posts: 1}},
	{"no nesting", "<ao:post>\n<ao:post>\nA\n</ao:post>\n</ao:post>", []string{"p:<ao:post>\nA", "s:</ao:post>"}, Output{Posts: 1}},
	{"closing line outside a post", "</ao:post>\n", []string{"s:</ao:post>\n"}, Output{}},
	{"invalid needs", "<ao:post needs=\"maybe\">\nA\n</ao:post>", []string{"s:<ao:post needs=\"maybe\">\nA\n</ao:post>"}, Output{}},
	{"near misses", " <ao:post>\n<ao:post> \n<AO:POST>\n<ao:post  needs=\"none\">\n<ao:quiet />\n<ao:quiet/>.\n<ao:post>x\nsay <ao:quiet/>\n&lt;ao:quiet/&gt;",
		[]string{"s: <ao:post>\n<ao:post> \n<AO:POST>\n<ao:post  needs=\"none\">\n<ao:quiet />\n<ao:quiet/>.\n<ao:post>x\nsay <ao:quiet/>\n&lt;ao:quiet/&gt;"}, Output{}},
	{"near misses in a post", "<ao:post>\n</ao:post> \n </ao:post>\n</ao:post>x\n</ao:pos", []string{"u:</ao:post> \n </ao:post>\n</ao:post>x\n</ao:pos"}, Output{Unclosed: true}},
	{"unfinished control is text", "a\n<ao:quie", []string{"s:a\n<ao:quie"}, Output{}},
	{"control before a lone carriage return", "<ao:quiet/>\r", []string{"s:<ao:quiet/>\r"}, Output{}},
	{"lone carriage returns", "a\rb\r<ao:quiet/>\n", []string{"s:a\rb\r<ao:quiet/>\n"}, Output{}},
	{"backtick fence", "<ao:post>\n```xml\n</ao:post>\n```\nafter\n</ao:post>", []string{"p:```xml\n</ao:post>\n```\nafter"}, Output{Posts: 1}},
	{"tilde fence in scratch", "~~~\n<ao:post>\n```\n~~\n~~~~ \t\n<ao:quiet/>", []string{"s:~~~\n<ao:post>\n```\n~~\n~~~~ \t"}, Output{Quiet: true}},
	{"crlf fence", "```\r\n<ao:quiet/>\r\n```\r\n<ao:quiet/>\r\n", []string{"s:```\r\n<ao:quiet/>\r\n```"}, Output{Quiet: true}},
	{"longer fence needs a longer closer", "````\n```\n<ao:quiet/>\n````\n<ao:quiet/>", []string{"s:````\n```\n<ao:quiet/>\n````"}, Output{Quiet: true}},
	{"closer with text after it", "```\n``` no\n<ao:quiet/>", []string{"s:```\n``` no\n<ao:quiet/>"}, Output{}},
	{"backtick in a backtick info string", "``` a`b\n<ao:quiet/>", []string{"s:``` a`b"}, Output{Quiet: true}},
	{"backtick in a tilde info string", "~~~ a`b\n<ao:quiet/>", []string{"s:~~~ a`b\n<ao:quiet/>"}, Output{}},
	{"indented three spaces", "   ```\n<ao:quiet/>\n   ```\n<ao:quiet/>", []string{"s:   ```\n<ao:quiet/>\n   ```"}, Output{Quiet: true}},
	{"indented four spaces", "    ```\n<ao:quiet/>", []string{"s:    ```"}, Output{Quiet: true}},
	{"two marks", "``\n<ao:quiet/>", []string{"s:``"}, Output{Quiet: true}},
	{"unclosed fence in a post", "<ao:post>\n```\ncode\n</ao:post>\n", []string{"u:```\ncode\n</ao:post>\n"}, Output{Unclosed: true}},
	{"multibyte text", "日本\n<ao:post>\n\u00a0é 🎉\n</ao:post>\n\u2003", []string{"s:日本", "p:\u00a0é 🎉"}, Output{Posts: 1}},
}

func TestSplit(t *testing.T) {
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			segments, output := Split(tc.block)
			if got := render(segments); !slices.Equal(got, tc.want) {
				t.Errorf("segments = %q, want %q", got, tc.want)
			}
			if output != tc.output {
				t.Errorf("output = %+v, want %+v", output, tc.output)
			}
			for i, segment := range segments {
				if segment.Segment.Index != i {
					t.Errorf("segment %d has index %d", i, segment.Segment.Index)
				}
			}
		})
	}
}

// joined is what a stream shows, segment by segment.
func joined(chunks []string) ([]Text, Output) {
	var s Scanner
	var out []Text
	add := func(pieces []Text) {
		for _, piece := range pieces {
			if last := len(out) - 1; last >= 0 && out[last].Segment.Index == piece.Segment.Index {
				out[last].Text += piece.Text
			} else {
				out = append(out, piece)
			}
		}
	}
	for _, chunk := range chunks {
		add(s.Write(chunk))
	}
	seen := s.Output()
	add(s.End())
	if after := s.Output(); after != seen {
		panic(fmt.Sprintf("Output before End = %+v, after = %+v", seen, after))
	}
	return out, seen
}

// Every way to cut a block in two, and one byte at a time, gives the
// segments of the whole.
func TestEverySplitPointReadsTheSame(t *testing.T) {
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			whole, output := Split(tc.block)
			check := func(what string, chunks []string) {
				t.Helper()
				got, gotOutput := joined(chunks)
				texts := func(segments []Text) (out []string) {
					for _, segment := range segments {
						segment.Segment.Closed = false
						out = append(out, fmt.Sprintf("%+v", segment))
					}
					return out
				}
				if !slices.Equal(texts(got), texts(whole)) {
					t.Errorf("%s: segments = %q, want %q", what, texts(got), texts(whole))
				}
				if gotOutput != output {
					t.Errorf("%s: output = %+v, want %+v", what, gotOutput, output)
				}
			}
			for i := range len(tc.block) + 1 {
				check(fmt.Sprintf("cut at %d", i), []string{tc.block[:i], tc.block[i:]})
			}
			check("bytes", strings.Split(tc.block, ""))
			single := make([]string, len(tc.block))
			for i := range len(tc.block) {
				single[i] = tc.block[i : i+1]
			}
			check("single bytes", single)
		})
	}
}

// Prose streams as it comes: only a possible control, the break before it
// and a segment's leading blank text wait.
func TestWriteHoldsBackOnlyWhatCanBeAControl(t *testing.T) {
	var s Scanner
	for _, step := range []struct{ chunk, want string }{
		{"Look", "Look"},
		{"ing at", "ing at"},
		{" it\n", " it"},
		{"<", ""},
		{"b>", "\n<b>"},
		{"\n<ao:post", ""},
		{"er>", "\n<ao:poster>"},
		{"\n", ""},
		{"\n", "\n"},
		{"n", "\nn"},
		{"\n<ao:post>\n", ""},
		{"  \n", ""},
		{"  H", "  \n  H"},
		{"i\r", "i"},
		{"\n</ao:post>", ""},
		{"\n", ""},
		{"\n", ""},
	} {
		got := ""
		for _, piece := range s.Write(step.chunk) {
			got += piece.Text
		}
		if got != step.want {
			t.Errorf("Write(%q) = %q, want %q", step.chunk, got, step.want)
		}
	}
	if got := s.Output(); got != (Output{Posts: 1}) {
		t.Errorf("output = %+v", got)
	}
}

// Reading the output does not end the block.
func TestOutputLeavesTheScannerOpen(t *testing.T) {
	var s Scanner
	s.Write("<ao:quiet/>")
	if !s.Output().Quiet {
		t.Fatal("a quiet line at the end was not read")
	}
	if got := s.Write("!"); len(got) != 1 || got[0].Text != "<ao:quiet/>!" {
		t.Errorf("the line that went on = %+v", got)
	}
	if s.Output().Quiet {
		t.Error("a line that went on still reads as quiet")
	}
}

// Reading the output while a post's blank start is held changes neither what
// is held nor what follows it.
func TestOutputKeepsTheHeldBlankText(t *testing.T) {
	var s Scanner
	s.Write("<ao:post>\n")
	for range 20 {
		s.Write(" \n")
		if s.Output().Any() {
			t.Fatal("a blank post reads as output")
		}
		s.Write("\t")
	}
	got := s.Write("x")
	if want := strings.Repeat(" \n\t", 20) + "x"; len(got) != 1 || got[0].Text != want {
		t.Errorf("the post = %+v, want %q", got, want)
	}
}

// Reading a block allocates in proportion to its size, whole or in deltas,
// however many lines it has and whatever they start with.
func TestReadingGrowsWithTheBlock(t *testing.T) {
	stream := func(block string) {
		var s Scanner
		for chunk := range slices.Chunk([]byte(block), 16) {
			s.Write(string(chunk))
		}
		s.End()
	}
	whole := func(block string) { Split(block) }
	allocated := func(read func(string), block string) uint64 {
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		read(block)
		runtime.ReadMemStats(&after)
		return after.TotalAlloc - before.TotalAlloc
	}
	for name, tc := range map[string]struct {
		read  func(string)
		block string
	}{
		"text lines":                   {whole, "a line of text\n"},
		"lines that start as a tag":    {whole, "<b>bold</b>\n"},
		"blank lines":                  {whole, " \t \n"},
		"blank lines in deltas":        {stream, " \t \n"},
		"text lines in deltas":         {stream, "a line of text\n"},
		"a blank post's lines in tags": {whole, "<ao:post>\n \n</ao:post>\n"},
	} {
		small := allocated(tc.read, strings.Repeat(tc.block, 1000))
		if large := allocated(tc.read, strings.Repeat(tc.block, 16000)); large > 32*small {
			t.Errorf("%s: 16 times the block allocates %d bytes, %d for one", name, large, small)
		}
	}
}

func FuzzSplit(f *testing.F) {
	for _, tc := range cases {
		f.Add(tc.block, 3)
	}
	f.Fuzz(func(t *testing.T, block string, cut int) {
		if cut < 0 || cut > len(block) {
			t.Skip()
		}
		whole, output := Split(block)
		got, gotOutput := joined([]string{block[:cut], block[cut:]})
		if gotOutput != output || len(got) != len(whole) {
			t.Fatalf("cut at %d: %+v %+v, want %+v %+v", cut, got, gotOutput, whole, output)
		}
		for i := range got {
			if got[i].Text != whole[i].Text {
				t.Fatalf("cut at %d: segment %d = %q, want %q", cut, i, got[i].Text, whole[i].Text)
			}
		}
	})
}
