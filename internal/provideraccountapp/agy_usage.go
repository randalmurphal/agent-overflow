package provideraccountapp

import (
	"agent-overflow/internal/provider"
	"agent-overflow/internal/provider/agy"
)

// agyLoginContinues reports that candidate is provably the same Antigravity
// login after a token refresh: the same refresh token. An email proves
// nothing here: a second sign-in to the same Google account carries it too,
// and so may an outside sign-in to another account saved under that email.
func agyLoginContinues(candidate, probed []byte) bool {
	next, err := agy.ParseCredential(candidate)
	if err != nil {
		return false
	}
	prev, err := agy.ParseCredential(probed)
	if err != nil {
		return false
	}
	return next.RefreshToken != "" && next.RefreshToken == prev.RefreshToken
}

// enrichAgyIdentity fills a probed Antigravity AccountInfo from the email the
// agy CLI persists locally inside its credential record (id_token_email),
// without sending the Antigravity OAuth token over HTTP.
func enrichAgyIdentity(info provider.AccountInfo, credential []byte) provider.AccountInfo {
	if len(credential) == 0 {
		return info
	}
	if info.Email == "" {
		info.Email = credentialIdentity(string(provider.Agy), credential).Email
	}
	if info.TokenSource == "" {
		info.TokenSource = "oauth-personal"
	}
	if info.APIProvider == "" {
		info.APIProvider = "google"
	}
	return info
}
