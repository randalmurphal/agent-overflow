package agy

import (
	"bytes"
	"encoding/binary"
	"errors"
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

// readProtoBytesField reads the last top-level length-delimited field with
// targetField from a protobuf wire message (matching proto3 singular-field
// last-wins semantics). Returns (nil, false, nil) when buf is empty or omits
// targetField, and an error when buf is not a valid protobuf message.
func readProtoBytesField(buf []byte, targetField uint64) ([]byte, bool, error) {
	if len(buf) == 0 {
		return nil, false, nil
	}
	if len(buf) > maxProtoParseBytes {
		return nil, false, errors.New("protobuf message exceeds size limit")
	}
	var found []byte
	var ok bool
	if !walkProtoFieldsChecked(buf, func(fieldNum uint64, wireType byte, _ uint64, data []byte) {
		if fieldNum == targetField && wireType == protoWireBytes {
			found = data
			ok = true
		}
	}) {
		return nil, false, errors.New("corrupt protobuf message")
	}
	return found, ok, nil
}

// replaceProtoBytesField replaces every top-level length-delimited occurrence
// of targetField in buf with replacement while preserving all other fields
// byte-for-byte. If buf is empty or does not contain targetField (or already
// matches replacement), changed is false and buf is returned unchanged.
func replaceProtoBytesField(buf []byte, targetField uint64, replacement []byte) (out []byte, changed bool, err error) {
	if len(buf) == 0 {
		return buf, false, nil
	}
	if len(buf) > maxProtoParseBytes {
		return nil, false, errors.New("protobuf message exceeds size limit")
	}
	var rebuilt bytes.Buffer
	rebuilt.Grow(len(buf) + len(replacement))
	i := 0
	fields := 0
	for i < len(buf) {
		fieldStart := i
		tag, n := binary.Uvarint(buf[i:])
		if n <= 0 {
			return nil, false, errors.New("corrupt protobuf message")
		}
		i += n
		fieldNum := tag >> 3
		wireType := byte(tag & 7)
		if fieldNum == 0 || fieldNum > maxProtoFieldNum {
			return nil, false, errors.New("corrupt protobuf message")
		}
		switch wireType {
		case protoWireVarint:
			_, m := binary.Uvarint(buf[i:])
			if m <= 0 {
				return nil, false, errors.New("corrupt protobuf message")
			}
			i += m
			rebuilt.Write(buf[fieldStart:i])
		case protoWireFixed64:
			if i+8 > len(buf) {
				return nil, false, errors.New("corrupt protobuf message")
			}
			i += 8
			rebuilt.Write(buf[fieldStart:i])
		case protoWireBytes:
			length, m := binary.Uvarint(buf[i:])
			if m <= 0 || length > uint64(len(buf)-i-m) {
				return nil, false, errors.New("corrupt protobuf message")
			}
			payloadStart := i + m
			payloadEnd := payloadStart + int(length)
			i = payloadEnd
			if fieldNum == targetField && !bytes.Equal(buf[payloadStart:payloadEnd], replacement) {
				var header [2 * binary.MaxVarintLen64]byte
				k := binary.PutUvarint(header[:], tag)
				k += binary.PutUvarint(header[k:], uint64(len(replacement)))
				rebuilt.Write(header[:k])
				rebuilt.Write(replacement)
				changed = true
			} else {
				rebuilt.Write(buf[fieldStart:payloadEnd])
			}
		case protoWireFixed32:
			if i+4 > len(buf) {
				return nil, false, errors.New("corrupt protobuf message")
			}
			i += 4
			rebuilt.Write(buf[fieldStart:i])
		default:
			return nil, false, errors.New("corrupt protobuf message")
		}
		fields++
	}
	if fields == 0 {
		return nil, false, errors.New("corrupt protobuf message")
	}
	if !changed {
		return buf, false, nil
	}
	return rebuilt.Bytes(), true, nil
}
