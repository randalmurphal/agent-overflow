package app

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"agent-overflow/internal/postshook"
	"agent-overflow/internal/provider"
	"agent-overflow/internal/provider/agy"
	"agent-overflow/internal/threadmcp"
)

// A posts session's turn-end check (internal/postshook). The provider runs
// it as its Stop hook, and the hook posts the provider's hook input to
// serveTurnEnd under a grant: an id and a secret the app made, which the
// hook reads from the grant's own file, named by its id. A Claude or Codex
// grant serves one session registration. An agy grant serves one process,
// whose hooks every session on it runs, and routes each posts session's
// conversation to its registration. A grant and its file go with what it
// serves: the registration's revocation (revokeSessionMCP), the thread's
// deletion (forgetThreadMCP), or the agy process's exit (trackAgyProcess),
// so a hook command of a retired grant finds no file. The boot empties the
// folder of the files an earlier run left.

// postsReminder is what a posts turn that ends without a post or a quiet
// end is told, once.
const postsReminder = "[Agent Overflow] You ended this turn without thread_post or thread_quiet. " +
	"The user sees nothing else. Post what they need, or call thread_quiet."

// postsOn reports whether this app admits posts sessions. Only tests turn
// it on (postsSessionsOn); postsAdmission and the agy process hooks
// (agyProcessHooks) are its only readers.
func (a *App) postsOn() bool {
	return a.postsSessionsOn
}

// postsHooks is the live turn-end grants. Its lock is a leaf, and no file
// is read or written under it.
type postsHooks struct {
	mu sync.Mutex
	// url is the endpoint, mounted on the thread tools' listener with the
	// first grant; "" until then.
	url    string
	grants map[string]*turnEndGrant
}

// turnEndGrant is one grant: its id and secret, its file, and the reminder
// in its provider's hook output.
type turnEndGrant struct {
	id, secret, path string
	reminder         func(reason string) ([]byte, error)
	// caller reads who ran a check from its input, for a provider whose
	// input says it (codex.TurnEndCaller); nil when it names no agent
	// (Claude). An agy grant names the conversation it routes by.
	caller func(input []byte) (provider.ToolCaller, error)
	// session is the registration a Claude or Codex grant serves.
	session turnEndSession
	// conversations routes an agy process's posts sessions by the id agy
	// gave each; nil for a Claude or Codex grant.
	conversations map[string]turnEndSession
}

// turnEndSession is a session registration: a thread and its session token.
type turnEndSession struct {
	threadID, token string
}

// sessionTurnEndHook issues the turn-end grant of a posts session of a
// Claude or Codex thread and returns the hook that sends to it. caller
// reads who ran a check from its input; nil for a provider whose input
// names no agent.
func (a *App) sessionTurnEndHook(threadID, token string, reminder func(string) ([]byte, error), caller func([]byte) (provider.ToolCaller, error)) (*provider.TurnEndHook, error) {
	exe, err := os.Executable()
	if err != nil {
		return nil, fmt.Errorf("locate this executable for the turn-end check: %w", err)
	}
	hook, err := a.issueTurnEndGrant(exe, &turnEndGrant{
		reminder: reminder,
		caller:   caller,
		session:  turnEndSession{threadID: threadID, token: token},
	})
	if err != nil {
		return nil, err
	}
	return &hook, nil
}

// agyTurnEndGrant issues the turn-end grant of a new agy process, which
// routes no conversation until a posts session on it opens
// (routeAgyTurnEnd), and returns its handler.
func (a *App) agyTurnEndGrant(exe string) (*turnEndGrant, agy.HookHandler, error) {
	grant := &turnEndGrant{reminder: agy.TurnEndReminder, conversations: map[string]turnEndSession{}}
	hook, err := a.issueTurnEndGrant(exe, grant)
	if err != nil {
		return nil, agy.HookHandler{}, err
	}
	return grant, agy.TurnEndHook(hook), nil
}

// issueTurnEndGrant gives grant an id and a secret, writes its file, named
// by the id, and registers it, and returns the hook that reads the file.
func (a *App) issueTurnEndGrant(exe string, grant *turnEndGrant) (provider.TurnEndHook, error) {
	var err error
	if grant.id, err = newTurnEndSecret(16); err != nil {
		return provider.TurnEndHook{}, err
	}
	if grant.secret, err = newTurnEndSecret(32); err != nil {
		return provider.TurnEndHook{}, err
	}
	grant.path = filepath.Join(postshook.GrantsRoot(a.configDir), grant.id+".json")
	command, err := postshook.Command(exe, grant.path)
	if err != nil {
		return provider.TurnEndHook{}, fmt.Errorf("the turn-end check: %w", err)
	}
	url, err := a.turnEndURL()
	if err != nil {
		return provider.TurnEndHook{}, err
	}
	if err := postshook.WriteGrant(grant.path, postshook.Grant{URL: url, ID: grant.id, Secret: grant.secret}); err != nil {
		return provider.TurnEndHook{}, err
	}
	h := &a.postsHooks
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.grants == nil {
		h.grants = map[string]*turnEndGrant{}
	}
	h.grants[grant.id] = grant
	return provider.TurnEndHook{Command: command, TimeoutSeconds: postshook.TimeoutSeconds}, nil
}

// turnEndURL is the check's endpoint, mounted on the thread tools'
// listener at its first use.
func (a *App) turnEndURL() (string, error) {
	h := &a.postsHooks
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.url == "" {
		url, err := a.threadMCPServer().MountHooks(http.HandlerFunc(a.serveTurnEnd))
		if err != nil {
			return "", fmt.Errorf("serve the turn-end check: %w", err)
		}
		h.url = url
	}
	return h.url, nil
}

func newTurnEndSecret(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("make the turn-end check's grant: %w", err)
	}
	return hex.EncodeToString(b), nil
}

// routeAgyTurnEnd routes the turn ends of conversation, a posts session
// agy opened on the process grant serves, to its registration.
func (a *App) routeAgyTurnEnd(grant *turnEndGrant, conversation string, session turnEndSession) {
	h := &a.postsHooks
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.grants[grant.id] == grant {
		grant.conversations[conversation] = session
	}
}

// revokeTurnEnd retires what a session registration was granted: its
// Claude or Codex grant, or its route on an agy process.
func (a *App) revokeTurnEnd(threadID, token string) {
	a.dropTurnEnd(func(session turnEndSession) bool {
		return session == turnEndSession{threadID: threadID, token: token}
	})
}

// forgetThreadTurnEnd retires every grant and route of a deleted thread.
func (a *App) forgetThreadTurnEnd(threadID string) {
	a.dropTurnEnd(func(session turnEndSession) bool { return session.threadID == threadID })
}

// dropTurnEnd retires the grants and routes that serve a registration
// gone reports true for.
func (a *App) dropTurnEnd(gone func(turnEndSession) bool) {
	h := &a.postsHooks
	var dropped []*turnEndGrant
	h.mu.Lock()
	for id, grant := range h.grants {
		if grant.conversations == nil {
			if gone(grant.session) {
				delete(h.grants, id)
				dropped = append(dropped, grant)
			}
			continue
		}
		for conversation, session := range grant.conversations {
			if gone(session) {
				delete(grant.conversations, conversation)
			}
		}
	}
	h.mu.Unlock()
	removeGrantFiles(dropped)
}

// revokeAgyTurnEnd retires an agy process's grant once the process exited
// or did not start.
func (a *App) revokeAgyTurnEnd(grant *turnEndGrant) {
	if grant == nil {
		return
	}
	h := &a.postsHooks
	h.mu.Lock()
	delete(h.grants, grant.id)
	h.mu.Unlock()
	removeGrantFiles([]*turnEndGrant{grant})
}

// removeGrantFiles removes the files of grants that are no longer
// registered. A file that cannot be removed is logged; the next boot
// empties the folder.
func removeGrantFiles(grants []*turnEndGrant) {
	for _, grant := range grants {
		if err := postshook.RemoveGrant(grant.path); err != nil {
			log.Printf("posts: %v", err)
		}
	}
}

// serveTurnEnd answers a turn-end check: the provider's reminder output
// when the posts turn ending must go on (Router.DecideTurnEnd), and nothing
// when it may end. A request it cannot place is refused, which the hook
// reads as letting the turn end.
func (a *App) serveTurnEnd(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, http.StatusText(http.StatusMethodNotAllowed), http.StatusMethodNotAllowed)
		return
	}
	h := &a.postsHooks
	h.mu.Lock()
	grant := h.grants[strings.TrimPrefix(r.URL.Path, threadmcp.HooksPath)]
	h.mu.Unlock()
	if grant == nil {
		http.NotFound(w, r)
		return
	}
	if subtle.ConstantTimeCompare([]byte(r.Header.Get(postshook.SecretHeader)), []byte(grant.secret)) != 1 {
		http.Error(w, http.StatusText(http.StatusForbidden), http.StatusForbidden)
		return
	}
	input, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, http.StatusText(http.StatusBadRequest), http.StatusBadRequest)
		return
	}
	session, caller, err := a.turnEndSessionOf(grant, input)
	if err != nil {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}
	// The provider runs the check after the events that lead to it, so it
	// is decided after every event of the thread the app received before
	// it, the turn's start included. A hook that gave up waiting is gone:
	// the wait ends with it, and a reminder counted now would never reach
	// the provider.
	err = a.providerEvents.drainUnless(r.Context().Done(), session.threadID)
	if r.Context().Err() != nil {
		return
	}
	if err != nil {
		log.Printf("posts: the turn-end check of %s: %v", session.threadID, err)
		http.Error(w, http.StatusText(http.StatusServiceUnavailable), http.StatusServiceUnavailable)
		return
	}
	router := a.triageRouter()
	if router == nil || !router.DecideTurnEnd(session.threadID, session.token, caller) {
		w.WriteHeader(http.StatusOK)
		return
	}
	answer, err := grant.reminder(postsReminder)
	if err != nil {
		log.Printf("posts: encode the turn-end reminder for %s: %v", session.threadID, err)
		http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if _, err := w.Write(answer); err != nil {
		log.Printf("posts: send the turn-end reminder for %s: %v", session.threadID, err)
	}
}

// turnEndSessionOf is the registration a check under grant is for, and
// who ran the check when its input says (Router.DecideTurnEnd): the
// registration a Claude or Codex grant serves, or the one an agy grant
// routes the input's conversation to. A conversation the grant does not
// route, a subagent's among them, is refused. An input that does not name
// its caller is decided as one the main agent did not run.
func (a *App) turnEndSessionOf(grant *turnEndGrant, input []byte) (turnEndSession, *provider.ToolCaller, error) {
	if grant.conversations == nil {
		if grant.caller == nil {
			return grant.session, nil, nil
		}
		caller, err := grant.caller(input)
		if err != nil {
			log.Printf("posts: the turn-end check of %s does not name its caller: %v", grant.session.threadID, err)
		}
		return grant.session, &caller, nil
	}
	conversation, err := agy.TurnEndConversation(input)
	if err != nil {
		return turnEndSession{}, nil, err
	}
	h := &a.postsHooks
	h.mu.Lock()
	defer h.mu.Unlock()
	session, ok := grant.conversations[conversation]
	if !ok {
		return turnEndSession{}, nil, fmt.Errorf("no posts session of agy conversation %q", conversation)
	}
	return session, &provider.ToolCaller{Conversation: conversation}, nil
}

// warnTurnEndCheck warns once that a posts session of threadID runs
// without its turn-end check because setting it up failed (cause). A
// warning the thread did not record is delivered live and logged here.
func (a *App) warnTurnEndCheck(threadID, token string, cause error) {
	router := a.triageRouter()
	if router == nil {
		log.Printf("posts: %s runs without its turn-end check, and no router can warn it: %v", threadID, cause)
		return
	}
	if err := a.writeAppRow(threadID, func() error { return router.WarnTurnEndCheck(threadID, token, cause) }); err != nil {
		log.Printf("posts: warn %s that it runs without its turn-end check: %v", threadID, err)
	}
}
