package agy

import (
	"bytes"
	"encoding/binary"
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

func TestReadAndReplaceProtoBytesField(t *testing.T) {
	t.Parallel()

	// Build a realistic trajectory_metadata_blob with varint, fixed64, fixed32,
	// nested message, and field 6 (root_conversation_id).
	var msg []byte
	nested := appendProtoBytesField(nil, 6, []byte("nested-field-6-must-stay"))
	msg = appendProtoBytesField(msg, 1, nested)
	msg = appendProtoBytesField(msg, 3, []byte("09a90a48-3128-4df4-9a23-4e1c1550768b"))
	msg = appendProtoBytesField(msg, 6, []byte("old-root-id"))
	msg = appendProtoBytesField(msg, 7, []byte("file:///Users/randy/repos/agent-overflow"))
	msg = binary.AppendUvarint(msg, (8<<3)|uint64(protoWireFixed64))
	msg = binary.LittleEndian.AppendUint64(msg, 0x0102030405060708)
	msg = binary.AppendUvarint(msg, (9<<3)|uint64(protoWireFixed32))
	msg = binary.LittleEndian.AppendUint32(msg, 0x0a0b0c0d)
	msg = appendProtoVarintField(msg, 25, 1)

	got, ok, err := readProtoBytesField(msg, 6)
	if err != nil || !ok || string(got) != "old-root-id" {
		t.Fatalf("readProtoBytesField(6) = (%q, %v, %v), want (old-root-id, true, nil)", got, ok, err)
	}

	// Replace with a longer value so the length varint changes too.
	const newRoot = "16806e9b-bd87-4be9-904e-f6355ce92b5a"
	rewritten, changed, err := replaceProtoBytesField(msg, 6, []byte(newRoot))
	if err != nil || !changed {
		t.Fatalf("replaceProtoBytesField = (changed=%v, err=%v), want (true, nil)", changed, err)
	}
	got, ok, err = readProtoBytesField(rewritten, 6)
	if err != nil || !ok || string(got) != newRoot {
		t.Fatalf("readProtoBytesField after replace = (%q, %v, %v), want (%q, true, nil)", got, ok, err, newRoot)
	}
	// Nested field 6 inside field 1 and all sibling fields must be preserved verbatim.
	gotNested, ok, err := readProtoBytesField(rewritten, 1)
	if err != nil || !ok || !bytes.Equal(gotNested, nested) {
		t.Fatalf("field 1 altered: got %x, want %x (err=%v)", gotNested, nested, err)
	}
	gotURI, ok, err := readProtoBytesField(rewritten, 7)
	if err != nil || !ok || string(gotURI) != "file:///Users/randy/repos/agent-overflow" {
		t.Fatalf("field 7 altered: got %q, err=%v", gotURI, err)
	}

	// Replacing with the same value is a no-op.
	again, changed, err := replaceProtoBytesField(rewritten, 6, []byte(newRoot))
	if err != nil || changed || !bytes.Equal(again, rewritten) {
		t.Fatalf("idempotent replace = (changed=%v, err=%v), want (false, nil)", changed, err)
	}

	// Absent field is a no-op.
	noField6 := appendProtoBytesField(nil, 1, []byte("only-field-1"))
	unchanged, changed, err := replaceProtoBytesField(noField6, 6, []byte(newRoot))
	if err != nil || changed || !bytes.Equal(unchanged, noField6) {
		t.Fatalf("absent field replace = (changed=%v, err=%v), want (false, nil)", changed, err)
	}

	// Corrupt protobuf returns an explicit error instead of silently mutating.
	corrupt := []byte{0x32, 0x7f, 'a', 'b'}
	if _, _, err := readProtoBytesField(corrupt, 6); err == nil {
		t.Fatal("readProtoBytesField accepted truncated protobuf")
	}
	if _, _, err := replaceProtoBytesField(corrupt, 6, []byte(newRoot)); err == nil {
		t.Fatal("replaceProtoBytesField accepted truncated protobuf")
	}

	// Malformed trailing field after a valid field 6 must be rejected.
	trailingCorrupt := append(appendProtoBytesField(nil, 6, []byte("old-root-id")), 0x3a, 0x7f, 'x')
	if _, _, err := readProtoBytesField(trailingCorrupt, 6); err == nil {
		t.Fatal("readProtoBytesField accepted malformed trailing field")
	}
	if _, _, err := replaceProtoBytesField(trailingCorrupt, 6, []byte(newRoot)); err == nil {
		t.Fatal("replaceProtoBytesField accepted malformed trailing field")
	}

	// Repeated top-level occurrences: read returns last-wins, replace updates every occurrence.
	var repeated []byte
	repeated = appendProtoBytesField(repeated, 6, []byte("first-root"))
	repeated = appendProtoBytesField(repeated, 7, []byte("keep-sibling"))
	repeated = appendProtoBytesField(repeated, 6, []byte("second-root"))
	got, ok, err = readProtoBytesField(repeated, 6)
	if err != nil || !ok || string(got) != "second-root" {
		t.Fatalf("readProtoBytesField(repeated) = (%q, %v, %v), want (second-root, true, nil)", got, ok, err)
	}
	rewrittenRepeated, changed, err := replaceProtoBytesField(repeated, 6, []byte(newRoot))
	if err != nil || !changed {
		t.Fatalf("replaceProtoBytesField(repeated) = (changed=%v, err=%v), want (true, nil)", changed, err)
	}
	var seenRoots []string
	if !walkProtoFieldsChecked(rewrittenRepeated, func(fieldNum uint64, wireType byte, _ uint64, data []byte) {
		if fieldNum == 6 && wireType == protoWireBytes {
			seenRoots = append(seenRoots, string(data))
		}
	}) {
		t.Fatal("rewritten repeated message failed protobuf validation")
	}
	if len(seenRoots) != 2 || seenRoots[0] != newRoot || seenRoots[1] != newRoot {
		t.Fatalf("repeated field 6 occurrences = %v, want [%q %q]", seenRoots, newRoot, newRoot)
	}

	// Varint length boundary: 127 bytes (1-byte varint) <-> 128 bytes (2-byte varint).
	len127 := strings.Repeat("a", 127)
	len128 := strings.Repeat("b", 128)
	var boundaryMsg []byte
	boundaryMsg = appendProtoBytesField(boundaryMsg, 6, []byte(len127))
	boundaryMsg = appendProtoBytesField(boundaryMsg, 7, []byte("tail"))
	grown, changed, err := replaceProtoBytesField(boundaryMsg, 6, []byte(len128))
	if err != nil || !changed {
		t.Fatalf("127->128 replace = (changed=%v, err=%v), want (true, nil)", changed, err)
	}
	if len(grown) != len(boundaryMsg)+2 {
		t.Fatalf("127->128 length delta = %d, want +2 (1 payload byte + 1 varint byte)", len(grown)-len(boundaryMsg))
	}
	if got, ok, err := readProtoBytesField(grown, 6); err != nil || !ok || string(got) != len128 {
		t.Fatalf("read 128-byte field 6 = (%d bytes, %v, %v), want 128 bytes", len(got), ok, err)
	}
	if got, ok, err := readProtoBytesField(grown, 7); err != nil || !ok || string(got) != "tail" {
		t.Fatalf("sibling field after 127->128 = (%q, %v, %v), want tail", got, ok, err)
	}
	shrunk, changed, err := replaceProtoBytesField(grown, 6, []byte(len127))
	if err != nil || !changed || !bytes.Equal(shrunk, boundaryMsg) {
		t.Fatalf("128->127 round-trip failed: changed=%v err=%v equal=%v", changed, err, bytes.Equal(shrunk, boundaryMsg))
	}

	// Size boundary: reject >1 MiB inputs and replacements that would push the rebuilt message >1 MiB.
	oversized := appendProtoBytesField(nil, 6, bytes.Repeat([]byte("x"), maxProtoParseBytes+1))
	if _, _, err := readProtoBytesField(oversized, 6); err == nil {
		t.Fatal("readProtoBytesField accepted >1 MiB message")
	}
	if _, _, err := replaceProtoBytesField(oversized, 6, []byte("small")); err == nil {
		t.Fatal("replaceProtoBytesField accepted >1 MiB message")
	}
	var nearLimit []byte
	nearLimit = appendProtoBytesField(nearLimit, 1, bytes.Repeat([]byte("p"), maxProtoParseBytes-32))
	nearLimit = appendProtoBytesField(nearLimit, 6, []byte("a"))
	if _, _, err := replaceProtoBytesField(nearLimit, 6, bytes.Repeat([]byte("z"), 64)); err == nil {
		t.Fatal("replaceProtoBytesField allowed rebuilt message to exceed 1 MiB limit")
	}
}
