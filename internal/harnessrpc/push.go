// push.go — HarnessPushSent: what this backend would have sent to the push relay.
//
// The harness boot swaps the LAST hop of the push path for a recorder
// (`internal/app/app_push_harness.go`). Everything before it is production:
// mapping, preference gate, monotonic revision allocation, and AES-256-GCM
// encryption. Both the real encrypted `Payload` and the decrypted `Data` fields
// are exposed so specs can verify both E2EE confidentiality and notification
// semantics.
package harnessrpc

import "fmt"

// PushMessage is one recorded wake produced by the push fan-out.
type PushMessage struct {
	GrantID    string            `json:"grantId"`
	Tag        string            `json:"tag"`
	Priority   string            `json:"priority"`
	TTLSeconds int               `json:"ttlSeconds"`
	Payload    string            `json:"payload"`
	Data       map[string]string `json:"data"`
}

// HarnessPushSent answers every message this boot's push fan-out produced,
// oldest first. Cleared by HarnessReset with the rest of the per-test
// ledgers.
func (h *Harness) HarnessPushSent() ([]PushMessage, error) {
	if h.config.Host == nil {
		return nil, fmt.Errorf("harness host unavailable")
	}
	sent := h.config.Host.PushSent()
	if sent == nil {
		return []PushMessage{}, nil
	}
	return sent, nil
}
