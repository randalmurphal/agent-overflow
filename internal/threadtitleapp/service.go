package threadtitleapp

import (
	"fmt"
	"log"
	"os"
	"strings"
	"sync"

	"agent-overflow/internal/store"
	"agent-overflow/internal/textgen"
	"agent-overflow/internal/threadtitle"
	"agent-overflow/internal/usermessage"
	"agent-overflow/internal/workgroup"
)

// contextItemLimit bounds the rows loaded before threadtitle applies its text
// budget. The store reports whether this window dropped matching rows so the
// formatter can preserve the truncation marker.
const contextItemLimit = 200

// Store is the persistence surface title coordination needs.
type Store interface {
	GetThread(threadID string) (store.Thread, error)
	ThreadTitleContextItems(threadID string, limit int) ([]store.Item, bool, error)
	UpdateTitleIfCurrent(threadID, expectedTitle, title string) (bool, error)
}

// Attachments resolves an attachment row to its managed file. Implementations
// must enforce their own storage-root safety; Service additionally verifies
// thread ownership and that the resolved path is a regular file.
type Attachments interface {
	Get(attachmentID string) (store.Attachment, string, bool, error)
}

// Generator is the visibly injected provider boundary. The service owns prompt
// construction and attachment selection; root owns workspace/settings routing
// and the actual provider CLI process.
type Generator func(thread store.Thread, prompt string, imagePaths []string) (string, error)

type Applied struct {
	ThreadID string
	Title    string
}

type Completion struct {
	ThreadID string
	Error    string
}

type Config struct {
	Store       Store
	Attachments Attachments
	Generate    Generator
	Applied     func(Applied)
	Completed   func(Completion)
	Logf        func(format string, args ...any)
	// IssueKeyTitles reports whether a key repeated in a thread's first user
	// messages heads its title ("ABC-123 - Subject"). Nil means off.
	IssueKeyTitles func() bool
}

// Service owns the one in-flight generation slot per thread and all policy
// shared by first-turn generation, later-send healing, and user regeneration.
type Service struct {
	config Config

	mu     sync.Mutex
	active map[string]struct{}
	// autoTitles holds titles this service applied without an issue key, so
	// a later send may still add one unless the user renamed the thread.
	autoTitles map[string]string
	// runs holds every generation; Close joins them.
	runs workgroup.Group
}

func New(config Config) *Service {
	if config.Applied == nil {
		config.Applied = func(Applied) {}
	}
	if config.Completed == nil {
		config.Completed = func(Completion) {}
	}
	if config.Logf == nil {
		config.Logf = log.Printf
	}
	return &Service{config: config}
}

// Auto starts a title generation for a still-default thread. hasPriorItems
// selects regeneration-style context for a later-send heal; when that context
// is unavailable or empty, the current message remains a useful fallback.
func (s *Service) Auto(thread store.Thread, content string, attachments []store.Attachment, hasPriorItems bool) {
	// A user-selected "New Thread" is indistinguishable from the creation
	// sentinel until persistence carries a user-named bit. Preserve the existing
	// behavior: the value of healing failed first-turn generations wins.
	if strings.TrimSpace(content) == "" {
		return
	}
	// With issue-key titles on, a title this service set may still gain a key
	// on a later send.
	rekey := false
	if current := strings.TrimSpace(thread.Title); current != threadtitle.Default {
		if !s.issueKeysOn() || !s.isAutoTitle(thread.ID, current) {
			return
		}
		rekey = true
	}
	if !s.claim(thread.ID) {
		return
	}

	// After Close the run is refused: a send during shutdown gets no title.
	s.start(thread.ID, func() error {
		title, keyed, err := s.autoTitle(thread, content, attachments, hasPriorItems, rekey)
		if err != nil {
			s.config.Logf("send message: generate thread title: %s", textgen.RedactError(err))
			return err
		}
		if title == "" || title == threadtitle.Default {
			return nil
		}
		applied, err := s.applyIfCurrent(thread.ID, thread.Title, title)
		if err != nil {
			s.config.Logf("send message: apply generated thread title: %v", err)
			return err
		}
		if applied && !keyed && s.issueKeysOn() {
			s.setAutoTitle(thread.ID, title)
		}
		return nil
	})
}

func (s *Service) issueKeysOn() bool {
	return s.config.IssueKeyTitles != nil && s.config.IssueKeyTitles()
}

func (s *Service) isAutoTitle(threadID, title string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return title != "" && s.autoTitles[threadID] == title
}

// setAutoTitle records title for threadID; "" forgets it.
func (s *Service) setAutoTitle(threadID, title string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if title == "" {
		delete(s.autoTitles, threadID)
		return
	}
	if s.autoTitles == nil {
		s.autoTitles = make(map[string]string)
	}
	s.autoTitles[threadID] = title
}

// issueKey returns the key repeated in the thread's first user messages, or
// "". It forgets the thread once no later send can add a key.
func (s *Service) issueKey(threadID, content string) string {
	texts, complete := s.firstUserTexts(threadID, content)
	key := threadtitle.RepeatedIssueKey(texts)
	if key != "" || complete {
		s.setAutoTitle(threadID, "")
	}
	return key
}

// firstUserTexts returns the thread's first IssueKeyMessages user messages
// and whether that window is already full. content stands in when the store
// has none.
func (s *Service) firstUserTexts(threadID, content string) ([]string, bool) {
	var texts []string
	if s.config.Store != nil {
		items, dropped, err := s.config.Store.ThreadTitleContextItems(threadID, contextItemLimit)
		if err != nil {
			s.config.Logf("generate thread title: read issue key context for thread %s: %v", threadID, err)
		}
		if dropped {
			return nil, true
		}
		for _, item := range items {
			if item.Kind == "user_text" {
				texts = append(texts, item.Summary)
			}
		}
	}
	if len(texts) == 0 {
		texts = []string{content}
	}
	if len(texts) > threadtitle.IssueKeyMessages {
		texts = texts[:threadtitle.IssueKeyMessages]
	}
	return texts, len(texts) >= threadtitle.IssueKeyMessages
}

// Regenerate starts a conversation-aware user regeneration and acknowledges
// once the thread exists and the run is either started or joined.
func (s *Service) Regenerate(threadID string) error {
	if s == nil || s.config.Store == nil {
		return fmt.Errorf("regenerate thread title: store unavailable")
	}
	thread, err := s.config.Store.GetThread(threadID)
	if err != nil {
		return fmt.Errorf("regenerate thread title: %w", err)
	}
	if !s.claim(threadID) {
		return nil
	}
	if !s.start(threadID, func() error { return s.runRegeneration(thread) }) {
		return fmt.Errorf("regenerate thread title: service is closed")
	}
	return nil
}

// Close refuses later generations and waits for those running. The caller
// cancels the lifetime the generator runs under first, so a provider run in
// flight ends promptly.
func (s *Service) Close() {
	s.runs.Close()
}

// start runs body for the claimed thread and reports true, or releases the
// claim and reports false once Close has begun.
func (s *Service) start(threadID string, body func() error) bool {
	if s.runs.Go(func() { s.runClaimed(threadID, body) }) {
		return true
	}
	s.release(threadID)
	return false
}

func (s *Service) claim(threadID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, held := s.active[threadID]; held {
		return false
	}
	if s.active == nil {
		s.active = make(map[string]struct{})
	}
	s.active[threadID] = struct{}{}
	return true
}

func (s *Service) release(threadID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.active, threadID)
}

func (s *Service) runClaimed(threadID string, body func() error) {
	var runErr error
	defer func() {
		message := ""
		if runErr != nil {
			message = textgen.RedactError(runErr)
		}
		s.config.Completed(Completion{ThreadID: threadID, Error: message})
	}()
	// Release before completion. A caller entering between the two gets a new
	// run and its own completion instead of joining one already reporting done.
	defer s.release(threadID)
	runErr = body()
}

// autoTitle drafts the title and reports whether it carries an issue key. A
// rekey run drafts nothing without a repeated key.
func (s *Service) autoTitle(thread store.Thread, content string, attachments []store.Attachment, hasPriorItems, rekey bool) (string, bool, error) {
	key := ""
	if s.issueKeysOn() {
		key = s.issueKey(thread.ID, content)
	}
	if rekey && key == "" {
		return "", false, nil
	}

	if hasPriorItems {
		threadContext, err := s.threadContext(thread.ID)
		if err != nil {
			s.config.Logf("generate thread title: build context for thread %s: %v", thread.ID, err)
		}
		if threadContext != "" {
			title, err := s.generateKeyed(thread, threadtitle.BuildRegeneratePrompt(strings.TrimSpace(thread.Title), threadContext), nil, key)
			return title, key != "", err
		}
	}

	imagePaths, err := s.imagePaths(thread.ID, attachments)
	if err != nil {
		return "", false, err
	}
	title, err := s.generateKeyed(thread, threadtitle.BuildPrompt(content, attachments), imagePaths, key)
	return title, key != "", err
}

// generateKeyed is generate with "<key> - " heading the title when key is set.
func (s *Service) generateKeyed(thread store.Thread, prompt string, imagePaths []string, key string) (string, error) {
	if key == "" {
		return s.generate(thread, prompt, imagePaths)
	}
	title, err := s.generate(thread, threadtitle.WithIssueKey(prompt, key), imagePaths)
	if err != nil {
		return "", err
	}
	return threadtitle.IssueKeyTitle(key, title), nil
}

func (s *Service) runRegeneration(thread store.Thread) error {
	previousTitle := strings.TrimSpace(thread.Title)
	threadContext, err := s.threadContext(thread.ID)
	if err != nil {
		s.config.Logf("regenerate thread title: build context for thread %s: %v", thread.ID, err)
		return err
	}
	if threadContext == "" {
		return nil
	}

	key := ""
	if s.issueKeysOn() {
		key = s.issueKey(thread.ID, "")
	}
	title, err := s.generateKeyed(thread, threadtitle.BuildRegeneratePrompt(previousTitle, threadContext), nil, key)
	if err != nil {
		s.config.Logf("regenerate thread title: %s", textgen.RedactError(err))
		return err
	}
	if title == "" || title == threadtitle.Default || title == previousTitle {
		return nil
	}
	if _, err := s.applyIfCurrent(thread.ID, thread.Title, title); err != nil {
		s.config.Logf("regenerate thread title: apply title for thread %s: %v", thread.ID, err)
		return err
	}
	return nil
}

func (s *Service) generate(thread store.Thread, prompt string, imagePaths []string) (string, error) {
	if s.config.Generate == nil {
		return "", fmt.Errorf("generate thread title: provider generator unavailable")
	}
	raw, err := s.config.Generate(thread, prompt, imagePaths)
	if err != nil {
		return "", err
	}
	return threadtitle.Sanitize(raw), nil
}

func (s *Service) applyIfCurrent(threadID, expected, title string) (bool, error) {
	if s.config.Store == nil {
		return false, fmt.Errorf("apply thread title: store unavailable")
	}
	updated, err := s.config.Store.UpdateTitleIfCurrent(threadID, expected, title)
	if err != nil || !updated {
		return updated, err
	}
	s.config.Applied(Applied{ThreadID: threadID, Title: title})
	return true, nil
}

func (s *Service) threadContext(threadID string) (string, error) {
	if s.config.Store == nil {
		return "", fmt.Errorf("thread title context: store unavailable")
	}
	items, dropped, err := s.config.Store.ThreadTitleContextItems(threadID, contextItemLimit)
	if err != nil {
		return "", err
	}
	messages := make([]threadtitle.Message, 0, len(items))
	for _, item := range items {
		message := threadtitle.Message{Role: item.Role, Text: item.Summary}
		if item.Kind == "user_text" {
			meta, err := usermessage.FromItem(item)
			if err != nil {
				s.config.Logf("regenerate thread title: decode user meta for item %s: %v", item.ID, err)
			}
			for _, attachment := range meta.Attachments {
				message.AttachmentNames = append(message.AttachmentNames, attachment.Filename)
			}
		}
		messages = append(messages, message)
	}
	return threadtitle.FormatThreadContext(messages, dropped), nil
}

func (s *Service) imagePaths(threadID string, attachments []store.Attachment) ([]string, error) {
	if len(attachments) == 0 || s.config.Attachments == nil {
		return nil, nil
	}
	paths := make([]string, 0, len(attachments))
	for _, attachment := range attachments {
		// The KIND decides, not the MIME prefix: `image/heic` is a `file`
		// (no provider ingests one), and a file has no pixels to caption.
		// An empty kind is a pre-v75 row, which was always an image.
		if attachment.Kind == store.AttachmentKindFile {
			continue
		}
		record, path, ok, err := s.config.Attachments.Get(attachment.ID)
		if err != nil {
			return nil, fmt.Errorf("attachment %s: %w", attachment.ID, err)
		}
		if !ok || record.ThreadID != threadID {
			continue
		}
		info, err := os.Stat(path)
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		paths = append(paths, path)
	}
	return paths, nil
}
