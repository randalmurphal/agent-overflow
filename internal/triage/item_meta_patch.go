package triage

import (
	"encoding/json"
	"strings"
)

// itemMetaPatch edits an items.meta JSON blob decoded at most once and
// encodes it once, so several patches to one row cost one round trip.
// Each step has the semantics of its one-call helper below, and a sequence
// of steps gives the blob the same sequence of one-call helpers would.
//
// An empty, whitespace, `null` or malformed blob is edited as `{}`. A blob
// no step changed is returned verbatim; one a patch reached is re-encoded
// even when no value differs, as the one-call merge always did.
type itemMetaPatch struct {
	existing string
	// fields is the decoded blob, nil until a step needs it.
	fields  map[string]json.RawMessage
	changed bool
}

func newItemMetaPatch(existing string) *itemMetaPatch {
	return &itemMetaPatch{existing: existing}
}

func (p *itemMetaPatch) decoded() map[string]json.RawMessage {
	if p.fields == nil {
		p.fields = decodeItemMetaObject(json.RawMessage(p.existing))
	}
	return p.fields
}

// merge deep-merges a JSON object into the blob: a key whose old and new
// values are both objects merges recursively, any other key is replaced.
// An empty or malformed patch is skipped.
func (p *itemMetaPatch) merge(incoming json.RawMessage) {
	if len(incoming) == 0 {
		return
	}
	var next map[string]json.RawMessage
	if json.Unmarshal(incoming, &next) != nil || next == nil {
		return
	}
	mergeJSONObjectInto(p.decoded(), next)
	p.changed = true
}

// setCorrelation writes the non-empty correlation fields whose stored
// value differs.
func (p *itemMetaPatch) setCorrelation(fields itemMetaCorrelationFields) error {
	for _, field := range [...]struct{ key, value string }{
		{"task_id", fields.TaskID},
		{"subagent_model", fields.SubagentModel},
		{"parent_tool_use_id", fields.ParentToolUseID},
	} {
		if field.value == "" {
			continue
		}
		changed, err := setStringFieldIfChanged(p.decoded(), field.key, field.value)
		if err != nil {
			return err
		}
		p.changed = p.changed || changed
	}
	return nil
}

// encode returns the edited blob, or the original when no step changed it
// or encoding fails.
func (p *itemMetaPatch) encode() (string, error) {
	if !p.changed {
		return p.existing, nil
	}
	out, err := json.Marshal(p.fields)
	if err != nil {
		return p.existing, err
	}
	return string(out), nil
}

// mergeItemMetaJSON deep-merges each patch into an items.meta blob in
// order (itemMetaPatch.merge). Returns existing unchanged when every patch
// is empty or malformed.
func mergeItemMetaJSON(existing string, patches ...json.RawMessage) string {
	patch := newItemMetaPatch(existing)
	for _, incoming := range patches {
		patch.merge(incoming)
	}
	out, _ := patch.encode()
	return out
}

// mergeItemMetaCorrelationFields merges optional correlation fields into
// an existing items.meta JSON blob, preserving every other field. Returns
// the original string unchanged when none of the supplied values would
// change the blob, so callers can skip an unnecessary upsert.
func mergeItemMetaCorrelationFields(existing string, fields itemMetaCorrelationFields) (string, error) {
	patch := newItemMetaPatch(existing)
	if err := patch.setCorrelation(fields); err != nil {
		return existing, err
	}
	return patch.encode()
}

// decodeItemMetaObject decodes a JSON object, reading anything else as empty.
func decodeItemMetaObject(raw json.RawMessage) map[string]json.RawMessage {
	var fields map[string]json.RawMessage
	if strings.TrimSpace(string(raw)) != "" {
		if json.Unmarshal(raw, &fields) != nil {
			fields = nil
		}
	}
	if fields == nil {
		fields = map[string]json.RawMessage{}
	}
	return fields
}

func mergeJSONObjectInto(dst, next map[string]json.RawMessage) {
	for key, value := range next {
		if existingValue, ok := dst[key]; ok {
			if nested, nestedOK := mergeJSONObjectBytes(existingValue, value); nestedOK {
				dst[key] = nested
				continue
			}
		}
		dst[key] = value
	}
}

// mergeJSONObjectBytes deep-merges incoming into existing and encodes the
// result. An empty incoming leaves the decoded existing; a malformed one
// fails.
func mergeJSONObjectBytes(existing, incoming json.RawMessage) (json.RawMessage, bool) {
	merged := decodeItemMetaObject(existing)
	if len(incoming) > 0 {
		var next map[string]json.RawMessage
		if json.Unmarshal(incoming, &next) != nil || next == nil {
			return nil, false
		}
		mergeJSONObjectInto(merged, next)
	}
	out, err := json.Marshal(merged)
	if err != nil {
		return nil, false
	}
	return out, true
}

// setStringFieldIfChanged writes value into fields[key] when the existing
// value differs (or is absent or not a string) and reports whether it did.
func setStringFieldIfChanged(fields map[string]json.RawMessage, key, value string) (bool, error) {
	if raw, ok := fields[key]; ok {
		var current string
		if json.Unmarshal(raw, &current) == nil && current == value {
			return false, nil
		}
	}
	encoded, err := json.Marshal(value)
	if err != nil {
		return false, err
	}
	fields[key] = encoded
	return true, nil
}
