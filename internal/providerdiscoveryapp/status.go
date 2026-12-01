package providerdiscoveryapp

import (
	"agent-overflow/internal/provider"
	"agent-overflow/internal/providerstatus"
)

// ProviderStatuses detects both providers at the binary a session would
// spawn (ProviderBinary, which is the settings path or the harness override)
// and emits each non-ready status so pull and push consumers observe the
// same answer.
func (s *Service) ProviderStatuses() []provider.ProviderStatus {
	standalone := provider.StandaloneProviders()
	statuses := make([]provider.ProviderStatus, 0, len(standalone))
	for _, kind := range standalone {
		name := string(kind)
		status := s.deps.DetectProvider(name, s.deps.ProviderBinary(name))
		if status.Status != "ready" && status.ActionURL == "" {
			status.ActionURL = providerstatus.ActionURL(status.Provider, status.Status)
		}
		statuses = append(statuses, status)
	}
	for _, status := range statuses {
		if status.Status != "ready" && s.deps.EmitStatus != nil {
			s.deps.EmitStatus(providerstatus.EventFromDetect(status))
		}
	}
	return statuses
}

// EmitClaudeUnauthenticatedStatus publishes Claude's actionable login state.
func (s *Service) EmitClaudeUnauthenticatedStatus() {
	if s.deps.EmitStatus == nil {
		return
	}
	const message = "Claude is not authenticated. Run `claude login` to sign in."
	s.deps.EmitStatus(providerstatus.Event{
		Provider:   string(provider.Claude),
		Status:     "unauthenticated",
		Message:    message,
		Actionable: true,
		ActionURL:  providerstatus.ActionURL(string(provider.Claude), "unauthenticated"),
	})
}

// EmitStatusOnSessionStartError re-detects a provider and emits only a
// provider-level failure. Session/transport errors do not become banners.
func (s *Service) EmitStatusOnSessionStartError(providerName string) {
	status := s.deps.DetectProvider(providerName, s.deps.ProviderBinary(providerName))
	if status.Status == "ready" || s.deps.EmitStatus == nil {
		return
	}
	s.deps.EmitStatus(providerstatus.EventFromDetect(status))
}
