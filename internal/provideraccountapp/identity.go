package provideraccountapp

import (
	"fmt"
	"strings"

	"agent-overflow/internal/provider"
	"agent-overflow/internal/provider/agy"
	"agent-overflow/internal/provider/codex"
	"agent-overflow/internal/provideraccounts"
)

// credentialIdentity is the identity a provider's credential carries in its
// own bytes: a Codex credential names its workspace, an Antigravity
// credential its email (id_token_email), and a Claude credential nothing.
// A credential that names nothing contradicts no account.
func credentialIdentity(providerName string, credential []byte) provideraccounts.Identity {
	switch providerName {
	case string(provider.Codex):
		return provideraccounts.IdentityFromInfo(EnrichCodexIdentity(providerName, provider.AccountInfo{}, credential))
	case string(provider.Agy):
		parsed, err := agy.ParseCredential(credential)
		if err != nil {
			return provideraccounts.Identity{}
		}
		return provideraccounts.Identity{Email: strings.TrimSpace(parsed.Email)}
	default:
		return provideraccounts.Identity{}
	}
}

// codexLoginIdentity is the identity a Codex login's own id token names:
// its email and its workspace. ok is false for every other provider.
func codexLoginIdentity(providerName string, credential []byte) (info provider.AccountInfo, ok bool) {
	if providerName != string(provider.Codex) {
		return info, false
	}
	info.Email, _ = codex.CredentialEmail(credential)
	info.OrgID, _ = codex.CredentialOrgID(credential)
	return info, true
}

// EnrichCodexIdentity reads the workspace id carried by verified credential
// bytes into an otherwise incomplete Codex identity. The email stays the
// one info has.
func EnrichCodexIdentity(providerName string, info provider.AccountInfo, credential []byte) provider.AccountInfo {
	if strings.TrimSpace(info.OrgID) != "" {
		return info
	}
	carried, ok := codexLoginIdentity(providerName, credential)
	if !ok {
		return info
	}
	if carried.OrgID != "" {
		info.OrgID = carried.OrgID
	}
	return info
}

// DescribeObservedAccount formats identity for account-scoped errors.
func DescribeObservedAccount(info provider.AccountInfo) string {
	email := strings.TrimSpace(info.Email)
	org := strings.TrimSpace(info.OrgName)
	if org == "" {
		org = strings.TrimSpace(info.OrgID)
	}
	if org == "" {
		return email
	}
	return fmt.Sprintf("%s (%s)", email, org)
}

// loginOrgUnit is what providerName calls the organization a login belongs
// to.
func loginOrgUnit(providerName string) string {
	if providerName == string(provider.Codex) {
		return "workspace"
	}
	return "organization"
}

// providerLabel is a provider's name as a person reads it.
func providerLabel(providerName string) string {
	switch providerName {
	case string(provider.Claude):
		return "Claude"
	case string(provider.Codex):
		return "Codex"
	case string(provider.Agy):
		return "Antigravity"
	default:
		return providerName
	}
}

// unresolvedLoginError reports a canonical login that names no saved account
// for certain: several saved accounts match it, or it carries no identity
// and the selected account does. Its text is the sentence a person reads;
// the selection stays and nothing of the login is saved.
type unresolvedLoginError struct{ sentence string }

func (e unresolvedLoginError) Error() string { return e.sentence }

// PublicDetails makes the sentence the client-safe text (errorsx.Detailed).
func (e unresolvedLoginError) PublicDetails() (code, message string) {
	return "account_login_unresolved", e.sentence
}

// replaceUnresolvedLogin is what a person can do about an unresolved login:
// a sign-in from the app, or a switch, installs a saved login over it.
const replaceUnresolvedLogin = "Sign in from the app, or switch to another saved account, to replace it."

// The unresolved sentences say only what the bytes show: the CLI's own
// refresh of the selected account's login and a sign-in outside the app look
// the same, so neither sentence says which one it was.

// errAmbiguousLogin is the unresolved verdict for a login whose email more
// than one saved account uses, naming no organization to tell them apart.
func errAmbiguousLogin(providerName string, info provider.AccountInfo) error {
	unit := loginOrgUnit(providerName)
	return unresolvedLoginError{sentence: fmt.Sprintf(
		"The %s login in use is %s, an email more than one saved account uses, and it names no %s, so the app can't tell which account it is. %s",
		providerLabel(providerName), strings.TrimSpace(info.Email), unit, replaceUnresolvedLogin,
	)}
}

// errIdentitylessLogin is the unresolved verdict for a login that carries no
// account identity, while the selected account has one.
func errIdentitylessLogin(providerName string, selected string) error {
	example := ""
	if providerName == string(provider.Codex) {
		example = ", such as an API key"
	}
	return unresolvedLoginError{sentence: fmt.Sprintf(
		"The %s login in use names no account%s, so the app can't confirm it is %s's and doesn't read its usage. %s",
		providerLabel(providerName), example, selected, replaceUnresolvedLogin,
	)}
}
