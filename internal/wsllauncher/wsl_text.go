package wsllauncher

import (
	"bytes"
	"strings"
	"unicode/utf8"
)

// wsl.exe relays its Linux command's UTF-8 output, and writes its own
// diagnostics to the same streams in UTF-16LE, usually without a BOM. A
// UTF-16LE line ends in 0A 00, so a byte-wise line scan splits that code
// unit and leaves every later line one byte out of step.

// protocolPrefix starts every line a backend addresses to the launcher:
// DefaultBootstrapPrefix and supervise.UpdateEventPrefix. It is always
// UTF-8. Inside a UTF-16LE line it is a boundary wherever it is, because a
// diagnostic can stop at any byte: with no line feed, or half of one, or a
// whole one that is out of step with the line.
const protocolPrefix = "__AO_"

// wslLines splits one of wsl.exe's output streams into lines, each decoded
// from the encoding it was written in to valid UTF-8 without its line
// ending. split is a bufio.SplitFunc, so a line may arrive over any number
// of reads. A UTF-8 line is returned as soon as its line feed arrives.
type wslLines struct {
	// afterLF is set when the last line ended with the last byte read. A
	// NUL that arrives next is the other half of a UTF-16LE line feed.
	afterLF bool
}

func (s *wslLines) split(data []byte, atEOF bool) (advance int, line []byte, err error) {
	skipped := 0
	if s.afterLF && len(data) > 0 {
		s.afterLF = false
		if data[0] == 0 {
			skipped, data = 1, data[1:]
		}
	}
	if len(data) == 0 {
		return skipped, nil, nil
	}
	lf := bytes.IndexByte(data, '\n')
	first := data
	if lf >= 0 {
		first = data[:lf]
	}
	if startsUTF16(data, first) {
		end, next := utf16LineFeed(data), 2
		if at := bytes.Index(data, []byte(protocolPrefix)); at >= 0 && (end < 0 || at < end) {
			end, next = at, 0
		}
		switch {
		case end >= 0:
			return skipped + end + next, utf16Line(data[:end]), nil
		case atEOF:
			return skipped + len(data), utf16Line(data), nil
		}
		return skipped, nil, nil
	}
	if lf < 0 {
		if !atEOF {
			return skipped, nil, nil
		}
		return skipped + len(data), utf8Line(data), nil
	}
	advance = lf + 1
	switch {
	case advance == len(data):
		s.afterLF = true
	case data[advance] == 0:
		advance++
	}
	return skipped + advance, utf8Line(first), nil
}

// startsUTF16 reports whether data starts with a UTF-16LE line. first is
// data up to its first 0A byte, which in UTF-16LE need not be a line feed.
func startsUTF16(data, first []byte) bool {
	if bytes.HasPrefix(data, []byte(protocolPrefix)) {
		return false
	}
	if bytes.HasPrefix(first, []byte{0xFF, 0xFE}) {
		return true
	}
	// The high byte of an ASCII character, which every diagnostic has, if
	// only in its line ending.
	for i := 1; i < len(first); i += 2 {
		if first[i] == 0 {
			return true
		}
	}
	if len(first) == len(data) {
		return false
	}
	// No ASCII before the first 0A: a line feed that ends a line of other
	// characters, or half of one, such as U+4E0A.
	end := utf16LineFeed(data)
	return end >= 0 && (end == len(first) || !utf8.Valid(first))
}

// utf16LineFeed is the offset of the first UTF-16LE line feed in data, -1
// when there is none.
func utf16LineFeed(data []byte) int {
	for from := 0; ; {
		at := bytes.Index(data[from:], []byte{'\n', 0})
		if at < 0 {
			return -1
		}
		if at += from; at%2 == 0 {
			return at
		}
		from = at + 1
	}
}

func utf16Line(raw []byte) []byte {
	text, err := decodeUTF16LE(raw[:len(raw)&^1])
	if err != nil {
		return utf8Line(raw)
	}
	return []byte(strings.TrimRight(text, "\r\n"))
}

func utf8Line(raw []byte) []byte {
	raw = bytes.TrimSuffix(raw, []byte{'\r'})
	return bytes.ToValidUTF8(bytes.ReplaceAll(raw, []byte{0}, nil), []byte("\uFFFD"))
}

// DecodeWSLText decodes the output of a finished wsl.exe for a log line or an
// error: its lines as wslLines reads them, without a bootstrap record.
func DecodeWSLText(raw []byte) string {
	var (
		lines wslLines
		text  []string
	)
	for len(raw) > 0 {
		advance, line, _ := lines.split(raw, true)
		text = append(text, withoutBootstrap(string(line)))
		raw = raw[advance:]
	}
	return strings.TrimSpace(strings.Join(text, "\n"))
}

// withoutBootstrap is line with the bootstrap record cut out: it holds the
// backend's session token, which no log or error may.
func withoutBootstrap(line string) string {
	before, _, found := strings.Cut(line, DefaultBootstrapPrefix)
	if !found {
		return line
	}
	return before + DefaultBootstrapPrefix + " (record not logged)"
}
