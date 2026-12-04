package transport

import "net/http"

// testSessionAuthority supplies explicit test decisions through the complete
// production interface. Tests can replace individual decisions during a race.
type testSessionAuthority struct {
	resolve       func(*http.Request) (string, bool)
	resolveResult func(*http.Request) SessionAuthResult
	live          func(string) bool
	scopes        func(string) ([]string, string)
	admits        func(string, string) bool
	check         func(string) SessionStatus
	localChannel  bool
}

func (s *testSessionAuthority) Resolve(r *http.Request) SessionAuthResult {
	if s.resolveResult != nil {
		return s.resolveResult(r)
	}
	if s.resolve == nil {
		return SessionAuthResult{Outcome: SessionAuthAnonymous}
	}
	id, ok := s.resolve(r)
	if !ok {
		return SessionAuthResult{Outcome: SessionAuthRefused}
	}
	if id == "" {
		return SessionAuthResult{Outcome: SessionAuthAnonymous}
	}
	return SessionAuthResult{SessionID: id, Outcome: SessionAuthAdmitted}
}
func (s *testSessionAuthority) Check(id string) SessionStatus {
	if s.check != nil {
		return s.check(id)
	}
	if s.live != nil && !s.live(id) {
		return SessionStatus{Refusal: "revoked_session"}
	}
	if s.scopes != nil {
		scopes, refusal := s.scopes(id)
		return SessionStatus{Scopes: scopes, Refusal: refusal, LocalChannel: s.localChannel}
	}
	var scopes []string
	for _, scope := range Scopes {
		scopes = append(scopes, string(scope))
	}
	return SessionStatus{Scopes: scopes, LocalChannel: s.localChannel}
}
func (s *testSessionAuthority) AdmitsPeer(id, peer string) bool {
	return s.admits == nil || s.admits(id, peer)
}
func sessionAuthorityForTest(cfg *Config) *testSessionAuthority {
	if cfg.Sessions == nil {
		cfg.Sessions = &testSessionAuthority{}
	}
	return cfg.Sessions.(*testSessionAuthority)
}
