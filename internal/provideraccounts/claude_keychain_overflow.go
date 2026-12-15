package provideraccounts

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"unicode/utf16"
)

// security -w renders binary passwords as hex. Claude expects to parse
// its output as JSON, so use printable ASCII for file migrations too.
// Preserve already printable bytes, including spaces, for digest checks.
func claudeKeychainJSON(data []byte) ([]byte, error) {
	if len(data) > 0 && data[0] != '{' {
		if decoded, err := hex.DecodeString(string(data)); err == nil && bytes.HasPrefix(bytes.TrimSpace(decoded), []byte("{")) && json.Valid(decoded) {
			data = decoded
		}
	}
	if bytes.IndexFunc(data, func(r rune) bool { return r < 0x20 || r > 0x7e }) < 0 {
		return data, validateClaudeKeychainWrite(data)
	}
	var compact, out bytes.Buffer
	if err := json.Compact(&compact, data); err != nil {
		return nil, errors.New("provideraccounts: invalid Claude Keychain JSON")
	}
	for _, r := range compact.String() {
		if r <= 0x7e {
			out.WriteByte(byte(r))
			continue
		}
		for _, unit := range utf16.Encode([]rune{r}) {
			fmt.Fprintf(&out, "\\u%04x", unit)
		}
	}
	return out.Bytes(), validateClaudeKeychainWrite(out.Bytes())
}

// Claude Code 2.1.336 may store some fields, including the OAuth login,
// in a second encrypted item. Keep its ciphertext intact. The snapshot
// exposes the login for identity and expiry checks, and carries the two
// native items without their location. Only the adapter sees the split.
type splitClaudeCredential struct {
	Login   json.RawMessage            `json:"claudeAiOauth,omitempty"`
	Primary map[string]json.RawMessage `json:"keychainOverflow"`
	Sealed  string                     `json:"sealed"`
}

type overflowPointer struct {
	Slot  string `json:"slot"`
	Key   string `json:"key"`
	Login string `json:"login"`
	Org   string `json:"organizationUuid"`
}

var errIncompleteLogin = errors.New("provideraccounts: cannot read the complete Claude Keychain login")

func claudeOverflow(data []byte) (*overflowPointer, error) {
	if !bytes.Contains(data, []byte("keychainOverflow")) {
		return nil, nil
	}
	var main struct {
		Pointer *overflowPointer `json:"keychainOverflow"`
	}
	if json.Unmarshal(data, &main) != nil {
		return nil, errIncompleteLogin
	}
	p := main.Pointer
	if p != nil && (p.Slot != "a" && p.Slot != "b" || p.Key == "") {
		return nil, errIncompleteLogin
	}
	return p, nil
}

func (p overflowPointer) snapshot(primary, sealed []byte) ([]byte, error) {
	key, err := base64.StdEncoding.DecodeString(p.Key)
	if err != nil || len(key) != 32 {
		return nil, errIncompleteLogin
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, errIncompleteLogin
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	raw, err := base64.StdEncoding.DecodeString(string(sealed))
	if err != nil || len(raw) < gcm.NonceSize()+gcm.Overhead() {
		return nil, errIncompleteLogin
	}
	parts, err := gcm.Open(nil, raw[:gcm.NonceSize()], raw[gcm.NonceSize():], nil)
	if err != nil {
		return nil, errIncompleteLogin
	}
	var extra struct {
		Login json.RawMessage `json:"claudeAiOauth"`
	}
	var snapshot splitClaudeCredential
	if json.Unmarshal(parts, &extra) != nil || json.Unmarshal(primary, &snapshot.Primary) != nil {
		return nil, errIncompleteLogin
	}
	snapshot.Login = snapshot.Primary["claudeAiOauth"]
	if len(snapshot.Login) == 0 && len(extra.Login) != 0 {
		// A displaced login belongs only to the organization named on both items.
		var org string
		if p.Login == "" || json.Unmarshal(snapshot.Primary["organizationUuid"], &org) != nil || p.Org != org {
			return nil, errIncompleteLogin
		}
		snapshot.Login = extra.Login
	}
	snapshot.Sealed = string(sealed)
	// A move may alternate slots. Slot choice is not part of identity.
	if err := snapshot.setSlot(""); err != nil {
		return nil, err
	}
	data, err := json.Marshal(snapshot)
	if err != nil {
		return nil, err
	}
	return data, validateClaudeKeychainWrite(data)
}

func (s splitClaudeCredential) setSlot(slot string) error {
	var pointer map[string]json.RawMessage
	if json.Unmarshal(s.Primary["keychainOverflow"], &pointer) != nil || pointer == nil {
		return errIncompleteLogin
	}
	pointer["slot"] = json.RawMessage(`"` + slot + `"`)
	data, err := json.Marshal(pointer)
	if err != nil {
		return err
	}
	s.Primary["keychainOverflow"] = data
	return nil
}

// Stage the companion in the other slot. If publishing the pointer
// fails the old item can still be opened with its original companion.
func stageClaudeOverflow(service, username string, data []byte) ([]byte, error) {
	var snapshot splitClaudeCredential
	if json.Unmarshal(data, &snapshot) != nil || snapshot.Sealed == "" {
		return nil, errIncompleteLogin
	}
	current, err := readClaudeItem(service, username)
	if err != nil && !errors.Is(err, ErrCredentialMissing) {
		return nil, err
	}
	previous, err := claudeOverflow(current)
	if err != nil {
		return nil, err
	}
	slot := "a"
	if previous != nil && previous.Slot == "a" {
		slot = "b"
	}
	if err := snapshot.setSlot(slot); err != nil {
		return nil, err
	}
	primary, err := json.Marshal(snapshot.Primary)
	if err != nil {
		return nil, err
	}
	if err := writeClaudeItem(service+"-overflow-"+slot, username, []byte(snapshot.Sealed)); err != nil {
		return nil, err
	}
	return primary, nil
}
