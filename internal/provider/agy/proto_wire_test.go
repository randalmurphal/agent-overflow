package agy

import (
	"strings"
	"testing"

	"agent-overflow/internal/provider"
)

func TestExtractReadableErrorTextDecodesProtobufFraming(t *testing.T) {
	t.Parallel()

	const want = "UNAVAILABLE (code 503): No capacity available for model gemini-4-neon-xhigh on the server"
	// len(want) == 89 == 0x59 ('Y'); field 9 wire-type 2 tag is 0x4A ('J');
	// field 10 wire-type 2 tag is 0x52 ('R'). A raw printable-ASCII regex
	// previously glued these bytes into "JY<want>R".
	if len(want) != 0x59 {
		t.Fatalf("test invariant broken: len(want) = %d, want 89 (0x59 'Y')", len(want))
	}

	var topLevel []byte
	topLevel = appendProtoVarintField(topLevel, 1, 503)
	topLevel = appendProtoBytesField(topLevel, 9, []byte(want))
	topLevel = appendProtoBytesField(topLevel, 10, []byte("upstream"))

	if got := extractReadableErrorText(topLevel); got != want {
		t.Fatalf("top-level extractReadableErrorText = %q, want %q", got, want)
	}
	override := classifyErrorStepPayload(topLevel)
	if override == nil || override.ErrorMessage != want || override.Failure == nil ||
		override.Failure.Code != "upstream_error" || override.Failure.Class != provider.FailureTransientAfterRetry {
		t.Fatalf("classifyErrorStepPayload = %+v, want upstream_error with clean message", override)
	}

	// Nested message whose entire serialized body is printable ASCII ("JY<want>").
	innerPrintable := appendProtoBytesField(nil, 9, []byte(want))
	nested := appendProtoBytesField(nil, 1, innerPrintable)
	nested = appendProtoBytesField(nested, 2, []byte("type.googleapis.com/google.rpc.ErrorInfo"))
	if got := extractReadableErrorText(nested); got != want {
		t.Fatalf("nested printable-body extractReadableErrorText = %q, want %q", got, want)
	}

	// Non-breaking space (\u00A0) and ZWJ emoji (\u200D) must not cause valid
	// protobuf diagnostic text to be discarded.
	unicodeErr := "UNAVAILABLE (code 503): No capacity\u00a0available \U0001f469\u200d\U0001f4bb"
	unicodeRaw := appendProtoBytesField(nil, 9, []byte(unicodeErr))
	if override := classifyErrorStepPayload(unicodeRaw); override == nil ||
		override.ErrorMessage != unicodeErr || override.Failure == nil || override.Failure.Code != "upstream_error" {
		t.Fatalf("unicode classifyErrorStepPayload = %+v, want upstream_error with preserved text", override)
	}

	// 9-byte plain text starting with 'I' (0x49 = field 9 fixed64 tag) validates
	// as a zero-string protobuf message; it must fall back to plain-text parsing.
	if override := classifyErrorStepPayload([]byte("INTERNAL.")); override == nil ||
		override.ErrorMessage != "INTERNAL." || override.Failure == nil || override.Failure.Code != "upstream_error" {
		t.Fatalf("plain-text INTERNAL. classifyErrorStepPayload = %+v, want upstream_error", override)
	}
}

func TestExtractReadableErrorTextTruncatesUTF8Safely(t *testing.T) {
	t.Parallel()

	msg := "UNAVAILABLE (code 503): " + strings.Repeat("é", 350)
	raw := appendProtoBytesField(nil, 9, []byte(msg))
	got := extractReadableErrorText(raw)
	if !strings.HasSuffix(got, "...") {
		t.Fatalf("expected truncated ellipsis, got %q", got)
	}
	if len([]rune(got)) != 320 {
		t.Fatalf("rune length = %d, want 320", len([]rune(got)))
	}
}

func TestContainsToolCallIDTokenDecodesProtobufBoundaries(t *testing.T) {
	t.Parallel()

	// 48-byte call ID: protobuf length varint is 0x30 ('0', a call-ID byte),
	// followed by field 10 whose tag is 0x52 ('R', also a call-ID byte).
	callID := "call_" + strings.Repeat("a", 43)
	if len(callID) != 0x30 {
		t.Fatalf("test invariant broken: len(callID) = %d, want 48 (0x30 '0')", len(callID))
	}

	var inner []byte
	inner = appendProtoBytesField(inner, 1, []byte(callID))
	inner = appendProtoBytesField(inner, 10, []byte("run_command"))
	metaBlob := appendProtoBytesField(nil, 5, inner)

	if !containsToolCallIDToken(metaBlob, callID) {
		t.Fatalf("containsToolCallIDToken missed exact 48-byte call ID in protobuf blob")
	}
	if containsToolCallIDToken(metaBlob, callID[:10]) {
		t.Fatalf("containsToolCallIDToken matched prefix of call ID")
	}
	if containsToolCallIDToken(metaBlob, callID+"x") {
		t.Fatalf("containsToolCallIDToken matched superstring of call ID")
	}
}

func TestExtractFileURIDecodesProtobufWithoutTagLeakOrSpaceTruncation(t *testing.T) {
	t.Parallel()

	const wantURI = "file:///Users/randy/Library/Application Support/agent-overflow/task-12.log"
	var taskBlob []byte
	taskBlob = appendProtoBytesField(taskBlob, 1, []byte("sess/task-12"))
	taskBlob = appendProtoBytesField(taskBlob, 2, []byte(wantURI))
	// Field 10 tag is 0x52 ('R') followed by printable ASCII length/value.
	taskBlob = appendProtoBytesField(taskBlob, 10, []byte("logs"))

	if got := extractFileURI(taskBlob); got != wantURI {
		t.Fatalf("extractFileURI = %q, want %q", got, wantURI)
	}

	// Documented task-log prose line inside protobuf preserves paths with spaces.
	const proseURI = "file:///tmp/Application Support/task-9.log"
	proseBlob := appendProtoBytesField(nil, 1, []byte("Task logs are available at: "+proseURI+"\n"))
	if got := extractFileURI(proseBlob); got != proseURI {
		t.Fatalf("embedded extractFileURI = %q, want %q", got, proseURI)
	}
}
