package agy

import (
	"encoding/binary"
	"unicode"
	"unicode/utf8"
)

const (
	protoWireVarint  byte = 0
	protoWireFixed64 byte = 1
	protoWireBytes   byte = 2
	protoWireFixed32 byte = 5

	maxProtoFieldNum   = (1 << 29) - 1
	maxProtoParseBytes = 1 << 20 // 1 MiB safety bound for recursive wire inspection
	maxProtoDepth      = 16
	maxProtoStrings    = 512
)

// walkProtoFields iterates protobuf wire-format fields in buf, stopping at the
// first malformed or truncated field.
func walkProtoFields(buf []byte, fn func(fieldNum uint64, wireType byte, varint uint64, data []byte)) {
	_ = walkProtoFieldsChecked(buf, fn)
}

// isValidProtoMessage reports whether buf is a non-empty, structurally valid
// protobuf wire message whose fields consume all bytes up to len(buf).
func isValidProtoMessage(buf []byte) bool {
	if len(buf) == 0 || len(buf) > maxProtoParseBytes {
		return false
	}
	return walkProtoFieldsChecked(buf, nil)
}

func walkProtoFieldsChecked(buf []byte, fn func(fieldNum uint64, wireType byte, varint uint64, data []byte)) bool {
	i := 0
	fields := 0
	for i < len(buf) {
		tag, n := binary.Uvarint(buf[i:])
		if n <= 0 {
			return false
		}
		i += n
		fieldNum := tag >> 3
		wireType := byte(tag & 7)
		if fieldNum == 0 || fieldNum > maxProtoFieldNum {
			return false
		}
		switch wireType {
		case protoWireVarint:
			val, m := binary.Uvarint(buf[i:])
			if m <= 0 {
				return false
			}
			i += m
			if fn != nil {
				fn(fieldNum, wireType, val, nil)
			}
		case protoWireFixed64:
			if i+8 > len(buf) {
				return false
			}
			val := binary.LittleEndian.Uint64(buf[i : i+8])
			i += 8
			if fn != nil {
				fn(fieldNum, wireType, val, nil)
			}
		case protoWireBytes:
			length, m := binary.Uvarint(buf[i:])
			if m <= 0 {
				return false
			}
			i += m
			if length > uint64(len(buf)-i) {
				return false
			}
			end := i + int(length)
			if fn != nil {
				fn(fieldNum, wireType, 0, buf[i:end])
			}
			i = end
		case protoWireFixed32:
			if i+4 > len(buf) {
				return false
			}
			val := uint64(binary.LittleEndian.Uint32(buf[i : i+4]))
			i += 4
			if fn != nil {
				fn(fieldNum, wireType, val, nil)
			}
		default:
			return false
		}
		fields++
	}
	return fields > 0
}

// extractProtoStrings decodes leaf UTF-8 string fields from a protobuf wire
// message without leaking field tags or length varints into the values. Returns
// (nil, false) when buf is not a valid protobuf message, or when a printable
// plain-text payload accidentally validates as a field-only message with no
// decoded strings (for example 9-byte "INTERNAL." parsing as a fixed64 field).
func extractProtoStrings(buf []byte) ([]string, bool) {
	if !isValidProtoMessage(buf) {
		return nil, false
	}
	var out []string
	collectProtoStrings(buf, 0, &out)
	if len(out) == 0 && isPrintableProtoText(buf) {
		return nil, false
	}
	return out, true
}

func collectProtoStrings(buf []byte, depth int, out *[]string) {
	walkProtoFields(buf, func(_ uint64, wireType byte, _ uint64, data []byte) {
		if wireType != protoWireBytes || len(data) == 0 || len(*out) >= maxProtoStrings {
			return
		}
		if depth < maxProtoDepth && isValidProtoMessage(data) {
			before := len(*out)
			collectProtoStrings(data, depth+1, out)
			if len(*out) > before {
				return
			}
		}
		if isPrintableProtoText(data) {
			*out = append(*out, string(data))
		}
	})
}

func isPrintableProtoText(data []byte) bool {
	if len(data) == 0 || !utf8.Valid(data) {
		return false
	}
	for _, r := range string(data) {
		if r == '\n' || r == '\r' || r == '\t' || unicode.IsPrint(r) || unicode.Is(unicode.Zs, r) || unicode.Is(unicode.Cf, r) {
			continue
		}
		return false
	}
	return true
}
