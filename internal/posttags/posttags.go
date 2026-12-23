// Package posttags reads the lines a standing assistant marks its output
// with, in the prose of one provider message block. A post is the text
// between an opening line and "</ao:post>"; "<ao:quiet/>" ends a turn
// without one; everything else is scratch.
//
// A control is a whole line at column zero, exactly as written here and
// ended by "\n", "\r\n" or the end of the block:
//
//	<ao:post>
//	<ao:post needs="decision">   (also "review", "problem" and "none")
//	</ao:post>
//	<ao:quiet/>
//
// The opening and quiet lines are controls outside a post, and the closing
// line inside one. Any other line is text of the segment it is in, and so is
// every line inside a fenced code block. The package knows nothing of
// providers, rows or turns: live triage and history reconstruction feed it
// the same text and get the same segments.
package posttags

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

// What an opening line's needs asks of the thread's attention flag.
const (
	NeedsUnset    = ""
	NeedsDecision = "decision"
	NeedsReview   = "review"
	NeedsProblem  = "problem"
	NeedsNone     = "none"
)

const (
	closeLine = "</ao:post>"
	quietLine = "<ao:quiet/>"
)

// openLines maps each opening line to its needs.
var openLines = map[string]string{
	"<ao:post>":                  NeedsUnset,
	`<ao:post needs="decision">`: NeedsDecision,
	`<ao:post needs="review">`:   NeedsReview,
	`<ao:post needs="problem">`:  NeedsProblem,
	`<ao:post needs="none">`:     NeedsNone,
}

// outsideControls are the controls outside a post.
var outsideControls = func() []string {
	lines := []string{quietLine}
	for line := range openLines {
		lines = append(lines, line)
	}
	return lines
}()

var insideControls = []string{closeLine}

// Segment is one run of a block's prose with text a person could read: a
// post, or the scratch between posts. A segment without such text is never
// one, and takes no index.
type Segment struct {
	// Index is the segment's place among the block's segments, from 0.
	Index int
	Post  bool
	// Needs is the opening line's needs, NeedsUnset for none.
	Needs string
	// Closed reports that a post's closing line was read.
	Closed bool
}

// Text is text of a segment, in order. A segment's texts joined are its
// whole text.
type Text struct {
	Segment Segment
	Text    string
}

// Output is what a block says so far, read as though it ended here.
type Output struct {
	// Posts counts the closed posts.
	Posts int
	// Unclosed reports a post with text and no closing line.
	Unclosed bool
	// Quiet reports a quiet line.
	Quiet bool
}

// Any reports whether the block shows the person a post or ends the turn
// quietly.
func (o Output) Any() bool { return o.Posts > 0 || o.Unclosed || o.Quiet }

// Scanner splits one block's prose as it streams. It holds back only what
// the next bytes can still make part of a control: a line's start that
// begins one, the line break before it, and a segment's leading blank text.
// The zero value is ready. A Scanner is a value: a copy scans on from the
// same place without changing the original.
type Scanner struct {
	// current is the open segment; its Index counts only once shown.
	current Segment
	shown   bool
	next    int
	posts   int
	quiet   bool

	// midLine is false at the start of a line, where held can grow into a
	// control.
	midLine bool
	// held is the line's start while it can still become a control.
	held string
	// lineBreak is the line break before the line, or the "\r" that may
	// begin one, not yet text: it goes with the line when that is a
	// control.
	lineBreak string
	// blank is the open segment's leading blank text.
	blank string

	fence fence
}

// Write reads the next chunk and returns the text it settles, in order.
func (s *Scanner) Write(chunk string) []Text {
	var out []Text
	for chunk != "" {
		if s.midLine {
			chunk = s.scanLine(chunk, &out)
		} else {
			chunk = s.scanLineStart(chunk, &out)
		}
	}
	return out
}

// End reads the end of the block and returns the text it settles. A held
// line that is a whole control is one; anything shorter is text. A post left
// open stays unclosed.
func (s *Scanner) End() []Text {
	var out []Text
	if !s.midLine && s.held != "" && !s.control(s.held) {
		s.text(s.lineBreak+s.held, &out)
	} else if s.held == "" {
		s.text(s.lineBreak, &out)
	}
	s.held, s.lineBreak, s.blank = "", "", ""
	return out
}

// Output is what the block says if it ends here. It changes nothing.
func (s Scanner) Output() Output {
	s.End()
	return Output{Posts: s.posts, Unclosed: s.current.Post && s.shown, Quiet: s.quiet}
}

// Split is every segment of a whole block with its text.
func Split(block string) ([]Text, Output) {
	var s Scanner
	var out []Text
	for _, piece := range append(s.Write(block), s.End()...) {
		if last := len(out) - 1; last >= 0 && out[last].Segment.Index == piece.Segment.Index {
			out[last].Text += piece.Text
			continue
		}
		out = append(out, piece)
	}
	output := s.Output()
	for i := range out {
		// Only the block's last post can lack its closing line.
		if out[i].Segment.Post {
			out[i].Segment.Closed = !output.Unclosed || i < len(out)-1
		}
	}
	return out, output
}

// scanLineStart reads a line's start from chunk and returns the rest.
func (s *Scanner) scanLineStart(chunk string, out *[]Text) string {
	if s.fence.open() {
		s.midLine = true
		return chunk
	}
	controls := outsideControls
	if s.current.Post {
		controls = insideControls
	}
	for i := 0; i < len(chunk); i++ {
		line := s.held + chunk[i:i+1]
		if whole, ended := strings.CutSuffix(line, "\n"); ended {
			if s.control(strings.TrimSuffix(whole, "\r")) {
				s.held, s.lineBreak = "", ""
				return chunk[i+1:]
			}
		} else if startsControl(controls, line) {
			s.held = line
			continue
		}
		// The line is text: what was held goes back to be read as such.
		rest := s.held + chunk[i:]
		s.held, s.midLine = "", true
		return rest
	}
	return ""
}

// startsControl reports whether line can still grow into one of controls
// and its line break.
func startsControl(controls []string, line string) bool {
	whole, carriage := strings.CutSuffix(line, "\r")
	for _, control := range controls {
		if carriage && whole == control || !carriage && strings.HasPrefix(control, line) {
			return true
		}
	}
	return false
}

// control applies line when it is a control where the scanner is.
func (s *Scanner) control(line string) bool {
	if s.current.Post {
		if line != closeLine {
			return false
		}
		if s.shown {
			s.posts++
		}
		s.begin(Segment{})
		return true
	}
	if line == quietLine {
		// It ends the scratch before it, so the text around it does not
		// join into one line.
		s.quiet = true
		s.begin(Segment{})
		return true
	}
	needs, opens := openLines[line]
	if opens {
		s.begin(Segment{Post: true, Needs: needs})
	}
	return opens
}

func (s *Scanner) begin(segment Segment) {
	s.current, s.shown, s.blank = segment, false, ""
}

// scanLine reads the rest of a text line from chunk, its line break
// included, and returns what follows.
func (s *Scanner) scanLine(chunk string, out *[]Text) string {
	if s.lineBreak != "" && s.lineBreak != "\r" {
		// The break before a line that turned out to be text.
		s.text(s.lineBreak, out)
		s.lineBreak = ""
	}
	if s.lineBreak == "\r" {
		s.lineBreak = ""
		if chunk[0] == '\n' {
			return s.endLine("\r\n", chunk[1:])
		}
		s.fence.read("\r")
		s.text("\r", out)
		return chunk
	}
	end := strings.IndexByte(chunk, '\n')
	line, rest := chunk, ""
	if end >= 0 {
		line, rest = chunk[:end], chunk[end+1:]
	}
	body, carriage := strings.CutSuffix(line, "\r")
	s.fence.read(body)
	s.text(body, out)
	switch {
	case end >= 0 && carriage:
		return s.endLine("\r\n", rest)
	case end >= 0:
		return s.endLine("\n", rest)
	case carriage:
		s.lineBreak = "\r"
	}
	return rest
}

func (s *Scanner) endLine(lineBreak, rest string) string {
	s.fence.endLine()
	s.lineBreak, s.midLine = lineBreak, false
	return rest
}

// text adds text to the open segment, which shows once it holds more than
// blank text.
func (s *Scanner) text(text string, out *[]Text) {
	if text == "" {
		return
	}
	if !s.shown {
		text = s.blank + text
		if isBlank(text) {
			s.blank = text
			return
		}
		s.blank, s.shown = "", true
		s.current.Index = s.next
		s.next++
	}
	if last := len(*out) - 1; last >= 0 && (*out)[last].Segment.Index == s.current.Index {
		(*out)[last].Text += text
		return
	}
	*out = append(*out, Text{Segment: s.current, Text: text})
}

// isBlank reports whether text is white space alone. A character cut short
// at the end counts as blank until the rest of it arrives.
func isBlank(text string) bool {
	for i, r := range text {
		if r == utf8.RuneError && !utf8.FullRuneInString(text[i:]) {
			return true
		}
		if !unicode.IsSpace(r) {
			return false
		}
	}
	return true
}

// fence tracks fenced code blocks line by line: up to three spaces, then
// three or more backticks or tildes, closed by a line of at least as many of
// the same and nothing after but spaces and tabs. A backtick fence's opening
// line holds no backtick after the run.
type fence struct {
	// mark and size are the open fence's; size is 0 with none open.
	mark byte
	size int

	// The line being read.
	phase  fencePhase
	indent int
	char   byte
	run    int
	// tail reports text after the run that a closing line cannot have, and
	// tick a backtick after it.
	tail, tick bool
}

type fencePhase uint8

const (
	fenceIndent fencePhase = iota
	fenceRun
	fenceTail
	// notFence: the line cannot open or close a fence.
	notFence
)

func (f *fence) open() bool { return f.size > 0 }

func (f *fence) read(text string) {
	for i := 0; i < len(text) && f.phase != notFence; i++ {
		c := text[i]
		switch f.phase {
		case fenceIndent:
			switch {
			case c == ' ' && f.indent < 3:
				f.indent++
			case c == '`' || c == '~':
				f.phase, f.char, f.run = fenceRun, c, 1
			default:
				f.phase = notFence
			}
		case fenceRun:
			if c == f.char {
				f.run++
				continue
			}
			if f.run < 3 {
				f.phase = notFence
				continue
			}
			f.phase = fenceTail
			f.readTail(c)
		case fenceTail:
			f.readTail(c)
		case notFence:
		}
	}
}

func (f *fence) readTail(c byte) {
	f.tail = f.tail || c != ' ' && c != '\t'
	f.tick = f.tick || c == '`'
}

// endLine applies the line read and starts the next.
func (f *fence) endLine() {
	marks := f.run >= 3 && f.phase != notFence
	switch {
	case !marks:
	case f.open():
		if f.char == f.mark && f.run >= f.size && !f.tail {
			f.mark, f.size = 0, 0
		}
	case f.char != '`' || !f.tick:
		f.mark, f.size = f.char, f.run
	}
	*f = fence{mark: f.mark, size: f.size}
}
