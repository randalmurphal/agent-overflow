package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"slices"
	"strings"
)

const (
	MaxDiffReviewCommentBodyBytes  = MaxProposedPlanCommentBodyBytes
	MaxDiffReviewSelectedTextBytes = 8 * 1024
	MaxDiffReviewCommentIDs        = MaxProposedPlanRevisionCommentIDs
	MaxDiffReviewFilePathBytes     = 1024
	MaxDiffReviewSourceKeyBytes    = 128
	MaxDiffReviewPromptBytes       = 256 * 1024
)

type DiffReviewScope string

const (
	DiffReviewScopeTurn      DiffReviewScope = "turn"
	DiffReviewScopeSession   DiffReviewScope = "session"
	DiffReviewScopeWorkspace DiffReviewScope = "workspace"
	DiffReviewScopeBranch    DiffReviewScope = "branch"
	DiffReviewScopePR        DiffReviewScope = "pr"
	DiffReviewScopeEdits     DiffReviewScope = "edits"
)

// diffReviewScopes is every scope a comment may carry: the values the
// diff_review_comments scope CHECK admits.
var diffReviewScopes = []DiffReviewScope{
	DiffReviewScopeTurn,
	DiffReviewScopeSession,
	DiffReviewScopeWorkspace,
	DiffReviewScopeBranch,
	DiffReviewScopePR,
	DiffReviewScopeEdits,
}

// DiffReviewComment is one review comment on a diff. It belongs to a
// thread (ThreadID) or, for a PR the Pull requests page reviews with no
// thread, to that PR (PRKey, git.PRReference.Key); exactly one is set.
type DiffReviewComment struct {
	ID        string `json:"id"`
	ThreadID  string `json:"threadId"`
	PRKey     string `json:"prKey,omitempty"`
	Scope     string `json:"scope"`
	SourceKey string `json:"sourceKey"`
	CommitSHA string `json:"commitSha,omitempty"`
	FilePath  string `json:"filePath"`
	Status    string `json:"status"`
	OldLine   int    `json:"oldLine,omitempty"`
	NewLine   int    `json:"newLine,omitempty"`
	Side      string `json:"side"`
	// StartOldLine and StartNewLine are the first line of a range, as
	// OldLine and NewLine give its last; both 0 for one line.
	StartOldLine int `json:"startOldLine,omitempty"`
	StartNewLine int `json:"startNewLine,omitempty"`
	// ReplyThreadID makes the draft a held reply to that forge thread
	// (side "reply", pr scope), and ReplyRootID is the thread's first
	// comment's database id, which GitHub posts a reply under. FilePath is
	// the thread's file, empty for a conversation thread.
	ReplyThreadID string `json:"replyThreadId,omitempty"`
	ReplyRootID   int64  `json:"replyRootId,omitempty"`
	SelectedText  string `json:"selectedText"`
	Body          string `json:"body"`
	SentAt        int64  `json:"sentAt,omitempty"`
	SentTurnID    string `json:"sentTurnId,omitempty"`
	CreatedAt     int64  `json:"createdAt"`
	UpdatedAt     int64  `json:"updatedAt"`
}

// DiffReviewCommentInput is a new draft: a line (Side old, new or
// context), a range (StartOldLine and StartNewLine its first line), a file
// (Side file), or a held reply (ReplyThreadID, Side reply).
type DiffReviewCommentInput struct {
	Scope         string `json:"scope"`
	SourceKey     string `json:"sourceKey"`
	CommitSHA     string `json:"commitSha,omitempty"`
	FilePath      string `json:"filePath"`
	OldLine       int    `json:"oldLine,omitempty"`
	NewLine       int    `json:"newLine,omitempty"`
	Side          string `json:"side"`
	StartOldLine  int    `json:"startOldLine,omitempty"`
	StartNewLine  int    `json:"startNewLine,omitempty"`
	ReplyThreadID string `json:"replyThreadId,omitempty"`
	ReplyRootID   int64  `json:"replyRootId,omitempty"`
	SelectedText  string `json:"selectedText"`
	Body          string `json:"body"`
}

type DiffReviewCommentUpdate struct {
	Body string `json:"body"`
}

// DiffReviewSourceRef names the drafts a sent message carries: a scope and
// source key of the thread's own drafts (ThreadID), or of the drafts a PR
// owns (PRKey), which a send appends to another thread.
type DiffReviewSourceRef struct {
	ThreadID  string               `json:"threadId,omitempty"`
	PRKey     string               `json:"prKey,omitempty"`
	Scope     string               `json:"scope"`
	SourceKey string               `json:"sourceKey"`
	PR        *DiffReviewPRContext `json:"pr,omitempty"`
}

type DiffReviewPRContext struct {
	Number   int                        `json:"number"`
	URL      string                     `json:"url"`
	Comments []DiffReviewPRContextEntry `json:"comments"`
}

// DiffReviewPRContextEntry is what a send adds to one draft for the agent:
// the hunk it is on, or for a held reply the thread it answers.
type DiffReviewPRContextEntry struct {
	CommentID   string                   `json:"commentId"`
	HunkExcerpt string                   `json:"hunkExcerpt"`
	Thread      *DiffReviewThreadContext `json:"thread,omitempty"`
}

// DiffReviewThreadContext is the forge thread a held reply answers, as the
// pane showed it: its file and lines (none for a conversation thread) and
// its comments in order.
type DiffReviewThreadContext struct {
	Path      string                    `json:"path,omitempty"`
	Line      int                       `json:"line,omitempty"`
	StartLine int                       `json:"startLine,omitempty"`
	Comments  []DiffReviewThreadComment `json:"comments"`
}

// DiffReviewThreadComment is one comment of a thread a reply answers.
type DiffReviewThreadComment struct {
	Author string `json:"author"`
	Body   string `json:"body"`
}

// DiffReviewOwner is who diff review comments belong to: a thread, or a PR
// reviewed with no thread (its git.PRReference.Key). Exactly one is set;
// every accessor reads and writes only the rows of the owner it names, so
// a thread's paths never see a PR's drafts and the reverse.
type DiffReviewOwner struct {
	ThreadID string
	PRKey    string
}

// ThreadReviewOwner is the owner of a thread's own comments.
func ThreadReviewOwner(threadID string) DiffReviewOwner {
	return DiffReviewOwner{ThreadID: threadID}
}

// PRReviewOwner is the owner of the drafts on a PR with no thread.
func PRReviewOwner(prKey string) DiffReviewOwner {
	return DiffReviewOwner{PRKey: prKey}
}

func (o DiffReviewOwner) validate() error {
	switch {
	case (o.ThreadID == "") == (o.PRKey == ""):
		return fmt.Errorf("store: a diff review comment belongs to exactly one thread or PR")
	case o.PRKey != "" && (len(o.PRKey) > MaxDiffReviewSourceKeyBytes || hasControlCharacter(o.PRKey)):
		return fmt.Errorf("store: diff review PR key is invalid")
	}
	return nil
}

// column is the owner's column and the value it is matched with.
func (o DiffReviewOwner) column() (string, string) {
	if o.PRKey != "" {
		return "pr_key", o.PRKey
	}
	return "thread_id", o.ThreadID
}

func (o DiffReviewOwner) String() string {
	if o.PRKey != "" {
		return "PR " + o.PRKey
	}
	return "thread " + o.ThreadID
}

func NormalizeDiffReviewScope(scope string) (string, error) {
	normalized := DiffReviewScope(strings.TrimSpace(scope))
	if slices.Contains(diffReviewScopes, normalized) {
		return string(normalized), nil
	}
	return "", fmt.Errorf("diff review scope must be turn, session, workspace, branch, pr, or edits")
}

func NormalizeDiffReviewSourceKey(sourceKey string) (string, error) {
	sourceKey = strings.TrimSpace(sourceKey)
	if sourceKey == "" {
		return "", fmt.Errorf("diff review source key is required")
	}
	if len(sourceKey) > MaxDiffReviewSourceKeyBytes || hasControlCharacter(sourceKey) {
		return "", fmt.Errorf("diff review source key is invalid")
	}
	return sourceKey, nil
}

func normalizeDiffReviewSide(side string, oldLine, newLine int) (string, error) {
	side = strings.TrimSpace(side)
	if side == "" {
		if oldLine == 0 && newLine == 0 {
			return "file", nil
		}
		if oldLine > 0 && newLine > 0 {
			return "context", nil
		}
		if oldLine > 0 {
			return "old", nil
		}
		return "new", nil
	}
	switch side {
	case "file":
		if oldLine != 0 || newLine != 0 {
			return "", fmt.Errorf("file comments must not include line numbers")
		}
	case "old":
		if oldLine <= 0 {
			return "", fmt.Errorf("old-line comments require oldLine")
		}
	case "new":
		if newLine <= 0 {
			return "", fmt.Errorf("new-line comments require newLine")
		}
	case "context":
		if oldLine <= 0 || newLine <= 0 {
			return "", fmt.Errorf("context comments require oldLine and newLine")
		}
	default:
		return "", fmt.Errorf("diff review side must be file, old, new, or context")
	}
	return side, nil
}

func validateDiffReviewAnchor(filePath string, oldLine, newLine int) (string, error) {
	filePath = strings.TrimSpace(filePath)
	if filePath == "" {
		return "", fmt.Errorf("file path is required")
	}
	if len(filePath) > MaxDiffReviewFilePathBytes || hasControlCharacter(filePath) {
		return "", fmt.Errorf("file path is invalid")
	}
	clean := path.Clean(filePath)
	if clean == "." || path.IsAbs(clean) || strings.HasPrefix(clean, "../") {
		return "", fmt.Errorf("file path must be repo-relative")
	}
	if oldLine < 0 || newLine < 0 {
		return "", fmt.Errorf("line numbers must be positive")
	}
	return filePath, nil
}

func normalizeDiffReviewBody(body string) (string, error) {
	trimmed := strings.TrimSpace(body)
	if trimmed == "" {
		return "", fmt.Errorf("comment body is required")
	}
	if len(trimmed) > MaxDiffReviewCommentBodyBytes {
		return "", fmt.Errorf("comment body is too large")
	}
	return trimmed, nil
}

func normalizeDiffReviewSelectedText(selected string) (string, error) {
	selected = strings.TrimSpace(selected)
	if len(selected) > MaxDiffReviewSelectedTextBytes {
		return "", fmt.Errorf("selected diff text is too large")
	}
	return selected, nil
}

func hasControlCharacter(value string) bool {
	return strings.ContainsFunc(value, func(r rune) bool {
		return r < 0x20 || r == 0x7f
	})
}

// CreateDiffReviewComment writes a draft owned by comment.ThreadID or
// comment.PRKey, exactly one of them. A PR's drafts are PR scope.
func (s *Store) CreateDiffReviewComment(comment DiffReviewComment) (DiffReviewComment, error) {
	owner := DiffReviewOwner{ThreadID: comment.ThreadID, PRKey: comment.PRKey}
	if comment.ID == "" {
		return DiffReviewComment{}, fmt.Errorf("store: diff review comment id is required")
	}
	if err := owner.validate(); err != nil {
		return DiffReviewComment{}, err
	}
	scope, err := NormalizeDiffReviewScope(comment.Scope)
	if err != nil {
		return DiffReviewComment{}, err
	}
	if owner.PRKey != "" && scope != string(DiffReviewScopePR) {
		return DiffReviewComment{}, fmt.Errorf("store: a PR's diff review comments are pr scope, not %s", scope)
	}
	sourceKey, err := NormalizeDiffReviewSourceKey(comment.SourceKey)
	if err != nil {
		return DiffReviewComment{}, err
	}
	comment.Scope = scope
	if err := normalizeDiffReviewShape(&comment); err != nil {
		return DiffReviewComment{}, err
	}
	selectedText, err := normalizeDiffReviewSelectedText(comment.SelectedText)
	if err != nil {
		return DiffReviewComment{}, err
	}
	body, err := normalizeDiffReviewBody(comment.Body)
	if err != nil {
		return DiffReviewComment{}, err
	}
	comment.Scope = scope
	comment.SourceKey = sourceKey
	comment.CommitSHA = strings.TrimSpace(comment.CommitSHA)
	comment.SelectedText = selectedText
	comment.Body = body
	comment.Status = "draft"
	if comment.CreatedAt == 0 {
		comment.CreatedAt = nowMillis()
	}
	if comment.UpdatedAt == 0 {
		comment.UpdatedAt = comment.CreatedAt
	}
	// A held reply is the thread's only draft reply for its owner and
	// source when created: the statement inserts it only when no other is
	// a draft, in the one write. Recovery that returns a sent reply to
	// draft may leave two; both are kept.
	result, err := s.db.Exec(
		`INSERT INTO diff_review_comments (
			id, thread_id, pr_key, scope, source_key, commit_sha, file_path, status, old_line, new_line, side,
			start_old_line, start_new_line, reply_thread_id, reply_root_id,
			selected_text, body, created_at, updated_at
		) SELECT ?1, ?2, ?3, ?4, ?5, ?6, ?7, 'draft', ?8, ?9, ?10, ?11, ?12, ?13, ?14, ?15, ?16, ?17, ?18
		WHERE ?13 = '' OR NOT EXISTS (
			SELECT 1 FROM diff_review_comments
			WHERE thread_id IS ?2 AND pr_key IS ?3 AND scope = ?4 AND source_key = ?5
				AND reply_thread_id = ?13 AND status = 'draft'
		)`,
		comment.ID, nullableText(owner.ThreadID), nullableText(owner.PRKey), comment.Scope, comment.SourceKey, comment.CommitSHA, comment.FilePath, comment.OldLine, comment.NewLine,
		comment.Side, comment.StartOldLine, comment.StartNewLine, comment.ReplyThreadID, comment.ReplyRootID,
		comment.SelectedText, comment.Body, comment.CreatedAt, comment.UpdatedAt,
	)
	if err != nil {
		return DiffReviewComment{}, fmt.Errorf("store: create diff review comment %s: %w", comment.ID, err)
	}
	if inserted, err := result.RowsAffected(); err != nil {
		return DiffReviewComment{}, fmt.Errorf("store: create diff review comment %s: %w", comment.ID, err)
	} else if inserted == 0 {
		return DiffReviewComment{}, ErrDiffReviewReplyExists
	}
	return s.GetDiffReviewComment(owner, comment.ID)
}

// nullableText is NULL for an empty string.
func nullableText(value string) any {
	if value == "" {
		return nil
	}
	return value
}

// UpdateDiffReviewComment saves a new body as a draft. The edit supersedes
// any message that carried the old text, so the comment's claim goes with it.
func (s *Store) UpdateDiffReviewComment(owner DiffReviewOwner, commentID string, update DiffReviewCommentUpdate, now int64) (DiffReviewComment, error) {
	if err := owner.validate(); err != nil {
		return DiffReviewComment{}, err
	}
	body, err := normalizeDiffReviewBody(update.Body)
	if err != nil {
		return DiffReviewComment{}, err
	}
	column, value := owner.column()
	res, err := s.db.Exec(
		`UPDATE diff_review_comments
		    SET body = ?, status = 'draft', sent_at = 0, sent_turn_id = '', updated_at = ?,
		        claim_thread_id = '', claim_item_id = '', claim_settles = ''
		  WHERE `+column+` = ? AND id = ? AND status <> 'resolved'`,
		body, now, value, commentID,
	)
	if err != nil {
		return DiffReviewComment{}, fmt.Errorf("store: update diff review comment %s of %s: %w", commentID, owner, err)
	}
	if n, err := res.RowsAffected(); err == nil && n == 0 {
		return DiffReviewComment{}, fmt.Errorf("store: diff review comment %s not found or resolved", commentID)
	}
	return s.GetDiffReviewComment(owner, commentID)
}

// DeleteOrResolveDiffReviewComment deletes a draft and resolves any other
// comment. A resolved comment keeps no claim: no message's delivery can
// return it to a draft. The status is read by the guarded statements in one
// transaction, so a comment sent concurrently is resolved, never deleted.
func (s *Store) DeleteOrResolveDiffReviewComment(owner DiffReviewOwner, commentID string, now int64) (err error) {
	if err := owner.validate(); err != nil {
		return err
	}
	column, value := owner.column()
	action := fmt.Sprintf("store: delete or resolve diff review comment %s of %s", commentID, owner)
	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("%s: begin: %w", action, err)
	}
	defer rollbackTx(tx, action, &err)
	res, err := tx.Exec(`DELETE FROM diff_review_comments WHERE `+column+` = ? AND id = ? AND status = 'draft'`, value, commentID)
	if err != nil {
		return fmt.Errorf("%s: delete draft: %w", action, err)
	}
	deleted, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("%s: delete draft: %w", action, err)
	}
	if deleted == 0 {
		res, err = tx.Exec(
			`UPDATE diff_review_comments
			    SET status = 'resolved', updated_at = ?, claim_thread_id = '', claim_item_id = '', claim_settles = ''
			  WHERE `+column+` = ? AND id = ? AND status <> 'draft'`,
			now, value, commentID,
		)
		if err != nil {
			return fmt.Errorf("%s: resolve: %w", action, err)
		}
		resolved, err := res.RowsAffected()
		if err != nil {
			return fmt.Errorf("%s: resolve: %w", action, err)
		}
		if resolved == 0 {
			return fmt.Errorf("store: diff review comment %s not found on %s", commentID, owner)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("%s: commit: %w", action, err)
	}
	return nil
}

// MarkDiffReviewCommentsSent marks the owner's drafts commentIDs sent in
// the turn sentTurnID: the owner's own thread's turn, or for a PR's drafts
// the turn of the thread they were sent to, or published to the forge. It
// is a delivery of its own: the comments keep no claim of a message.
func (s *Store) MarkDiffReviewCommentsSent(owner DiffReviewOwner, scope, sourceKey string, commentIDs []string, sentAt int64, sentTurnID string) error {
	if err := owner.validate(); err != nil {
		return err
	}
	scope, err := NormalizeDiffReviewScope(scope)
	if err != nil {
		return err
	}
	sourceKey, err = NormalizeDiffReviewSourceKey(sourceKey)
	if err != nil {
		return err
	}
	ids := uniqueNonEmptyStrings(commentIDs)
	if len(ids) == 0 {
		return nil
	}
	if len(ids) > MaxDiffReviewCommentIDs {
		return fmt.Errorf("store: too many diff review comments selected")
	}
	column, value := owner.column()
	query := `UPDATE diff_review_comments
	             SET status = 'sent', sent_at = ?, sent_turn_id = ?, updated_at = ?,
	                 claim_thread_id = '', claim_item_id = '', claim_settles = ''
	           WHERE ` + column + ` = ? AND scope = ? AND source_key = ? AND status = 'draft' AND id IN (` + placeholders(len(ids)) + `)`
	args := make([]any, 0, 6+len(ids))
	args = append(args, sentAt, sentTurnID, sentAt, value, scope, sourceKey)
	for _, id := range ids {
		args = append(args, id)
	}
	res, err := s.db.Exec(query, args...)
	if err != nil {
		return fmt.Errorf("store: mark diff review comments sent for %s/%s: %w", owner, scope, err)
	}
	if n, err := res.RowsAffected(); err == nil && int(n) != len(ids) {
		ok, checkErr := s.diffReviewCommentsAlreadySent(owner, scope, sourceKey, ids, sentTurnID)
		if checkErr != nil {
			return checkErr
		}
		if ok {
			return nil
		}
		return fmt.Errorf("store: marked %d diff review comments sent for %s/%s, want %d draft comments", n, owner, scope, len(ids))
	}
	return nil
}

// PostedDiffReviewDraft is a draft as a review posted it to the forge:
// its id, the body the forge received and the line, range or thread it
// was anchored to. The anchor columns never change after a draft is
// created, so the comparison is a guard rather than a second source.
type PostedDiffReviewDraft struct {
	ID            string `json:"id"`
	Body          string `json:"body"`
	FilePath      string `json:"filePath"`
	Side          string `json:"side"`
	OldLine       int    `json:"oldLine"`
	NewLine       int    `json:"newLine"`
	StartOldLine  int    `json:"startOldLine"`
	StartNewLine  int    `json:"startNewLine"`
	ReplyThreadID string `json:"replyThreadId"`
}

// PostedDiffReviewDraftOf is draft as a review posting it now carries it.
func PostedDiffReviewDraftOf(draft DiffReviewComment) PostedDiffReviewDraft {
	return PostedDiffReviewDraft{
		ID: draft.ID, Body: draft.Body, FilePath: draft.FilePath, Side: draft.Side, OldLine: draft.OldLine, NewLine: draft.NewLine,
		StartOldLine: draft.StartOldLine, StartNewLine: draft.StartNewLine, ReplyThreadID: draft.ReplyThreadID,
	}
}

// MarkPostedDiffReviewDraftsSent marks sent, in one statement, each of the
// owner's drafts posted names that is still a draft with the body and
// anchor the forge received, and answers the ids it marked. A draft edited,
// sent, claimed or deleted since the review read it stays as it is: the
// forge holds the text it was given, and the draft is not that text.
func (s *Store) MarkPostedDiffReviewDraftsSent(owner DiffReviewOwner, scope, sourceKey string, posted []PostedDiffReviewDraft, sentAt int64, sentTurnID string) ([]string, error) {
	if err := owner.validate(); err != nil {
		return nil, err
	}
	scope, err := NormalizeDiffReviewScope(scope)
	if err != nil {
		return nil, err
	}
	sourceKey, err = NormalizeDiffReviewSourceKey(sourceKey)
	if err != nil {
		return nil, err
	}
	if len(posted) == 0 {
		return []string{}, nil
	}
	if len(posted) > MaxDiffReviewCommentIDs {
		return nil, fmt.Errorf("store: too many diff review comments selected")
	}
	encoded, err := json.Marshal(posted)
	if err != nil {
		return nil, fmt.Errorf("store: encode posted diff review comments: %w", err)
	}
	column, value := owner.column()
	rows, err := s.db.Query(`UPDATE diff_review_comments
	                            SET status = 'sent', sent_at = ?1, sent_turn_id = ?2, updated_at = ?1,
	                                claim_thread_id = '', claim_item_id = '', claim_settles = ''
	                          WHERE `+column+` = ?3 AND scope = ?4 AND source_key = ?5 AND status = 'draft'
	                            AND id IN (SELECT json_extract(value, '$.id') FROM json_each(?6))
	                            AND EXISTS (SELECT 1 FROM json_each(?6) AS p
	                                         WHERE json_extract(p.value, '$.id') = diff_review_comments.id
	                                           AND json_extract(p.value, '$.body') = diff_review_comments.body
	                                           AND json_extract(p.value, '$.filePath') = diff_review_comments.file_path
	                                           AND json_extract(p.value, '$.side') = diff_review_comments.side
	                                           AND json_extract(p.value, '$.oldLine') = diff_review_comments.old_line
	                                           AND json_extract(p.value, '$.newLine') = diff_review_comments.new_line
	                                           AND json_extract(p.value, '$.startOldLine') = diff_review_comments.start_old_line
	                                           AND json_extract(p.value, '$.startNewLine') = diff_review_comments.start_new_line
	                                           AND json_extract(p.value, '$.replyThreadId') = diff_review_comments.reply_thread_id)
	                      RETURNING id`,
		sentAt, sentTurnID, value, scope, sourceKey, string(encoded))
	if err != nil {
		return nil, fmt.Errorf("store: mark posted diff review comments sent for %s/%s: %w", owner, scope, err)
	}
	marked := make([]string, 0, len(posted))
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, errors.Join(fmt.Errorf("store: scan a posted diff review comment marked sent: %w", err), rows.Close())
		}
		marked = append(marked, id)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, fmt.Errorf("store: mark posted diff review comments sent for %s/%s: %w", owner, scope, err)
	}
	return marked, nil
}

// DiffReviewCommentSnapshot is a draft as a send read it: its id and the
// body the message carries.
type DiffReviewCommentSnapshot struct {
	ID   string `json:"id"`
	Body string `json:"body"`
}

// ErrDiffReviewCommentsNotDrafts is a selection naming a comment that is
// not one of the owner's drafts for the source any more: sent, claimed by
// a message, deleted or never there.
var ErrDiffReviewCommentsNotDrafts = errors.New("store: selected diff review comments include stale or non-draft ids")

// ErrDiffReviewCommentsSentElsewhere is a claim naming a draft another
// message already carried.
var ErrDiffReviewCommentsSentElsewhere = errors.New("a selected review comment was already sent in another message")

// DiffReviewDelivery is the message a claim marks drafts sent by: the turn
// they are sent in and the user row, ThreadID/ItemID, that carries them.
// Queued is a message the flush queue dispatches: its row can land before
// the provider has it, so its claim settles when the provider confirms
// consumption (settleDiffReviewClaimsTx), not when the row lands.
type DiffReviewDelivery struct {
	SentAt   int64
	TurnID   string
	ThreadID string
	ItemID   string
	Queued   bool
}

// What a claim waits for (claim_settles): nothing, its row's insert, or the
// provider's confirmation that it consumed the message.
const (
	diffReviewClaimSettled          = ""
	diffReviewClaimSettlesAtRow     = "row"
	diffReviewClaimSettlesAtConfirm = "confirm"
)

// ClaimDiffReviewCommentsSent marks sent in the turn delivery.TurnID each
// of the owner's drafts in snapshot whose body is still the one the message
// carries, in one transaction, and returns the ids it marked. A draft
// edited since stays a draft, a deleted one is skipped, and one already
// sent in that turn is left as it is. A draft sent in another turn, or
// resolved, fails the whole claim with ErrDiffReviewCommentsSentElsewhere
// and marks nothing: that text reached another message. The snapshot is
// claimed whole in one transaction, however many members' comments it joins.
//
// The claim names the message's row (claim_thread_id, claim_item_id) and
// waits for its delivery (claim_settles): a direct send or steer is
// delivered when its row lands, which settles the claim in the row's
// transaction (items_settle_diff_review_claims); a queued one when the
// provider confirms it (delivery.Queued, settleDiffReviewClaimsTx). A
// message retired undelivered returns its comments by the row
// (RetireUndeliveredUserRow), and a claim still unsettled at boot is
// released (ReleaseUnsettledDiffReviewClaims).
func (s *Store) ClaimDiffReviewCommentsSent(owner DiffReviewOwner, scope, sourceKey string, snapshot []DiffReviewCommentSnapshot, delivery DiffReviewDelivery) ([]string, error) {
	if err := owner.validate(); err != nil {
		return nil, err
	}
	scope, err := NormalizeDiffReviewScope(scope)
	if err != nil {
		return nil, err
	}
	sourceKey, err = NormalizeDiffReviewSourceKey(sourceKey)
	if err != nil {
		return nil, err
	}
	sentTurnID := delivery.TurnID
	if strings.TrimSpace(sentTurnID) == "" {
		return nil, fmt.Errorf("store: claim diff review comments: the turn is required")
	}
	if strings.TrimSpace(delivery.ThreadID) == "" || strings.TrimSpace(delivery.ItemID) == "" {
		return nil, fmt.Errorf("store: claim diff review comments: the message row is required")
	}
	// No selection limit here: the selection a message renders is bounded
	// where it is read (ListDraftDiffReviewCommentsByID), and a joined
	// message claims the comments of every member at once.
	column, value := owner.column()
	tx, err := s.db.Begin()
	if err != nil {
		return nil, fmt.Errorf("store: claim diff review comments for %s/%s: %w", owner, scope, err)
	}
	defer func() { _ = tx.Rollback() }()
	settles := diffReviewClaimSettlesAtConfirm
	if !delivery.Queued {
		// A row that has already landed delivers the message at once.
		var landed bool
		if err := tx.QueryRow(
			`SELECT EXISTS (SELECT 1 FROM items WHERE thread_id = ? AND id = ?)`, delivery.ThreadID, delivery.ItemID,
		).Scan(&landed); err != nil {
			return nil, fmt.Errorf("store: claim diff review comments: read the message row: %w", err)
		}
		settles = diffReviewClaimSettlesAtRow
		if landed {
			settles = diffReviewClaimSettled
		}
	}
	sentAt := delivery.SentAt
	claimed := make([]string, 0, len(snapshot))
	for _, comment := range snapshot {
		res, err := tx.Exec(
			`UPDATE diff_review_comments
			    SET status = 'sent', sent_at = ?, sent_turn_id = ?, updated_at = ?, claim_thread_id = ?, claim_item_id = ?, claim_settles = ?
			  WHERE `+column+` = ? AND scope = ? AND source_key = ? AND id = ? AND status = 'draft' AND body = ?`,
			sentAt, sentTurnID, sentAt, delivery.ThreadID, delivery.ItemID, settles, value, scope, sourceKey, comment.ID, comment.Body,
		)
		if err != nil {
			return nil, fmt.Errorf("store: claim diff review comment %s of %s: %w", comment.ID, owner, err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return nil, fmt.Errorf("store: claim diff review comment %s of %s: %w", comment.ID, owner, err)
		}
		if n == 1 {
			claimed = append(claimed, comment.ID)
			continue
		}
		var status, turn string
		err = tx.QueryRow(
			`SELECT status, sent_turn_id FROM diff_review_comments
			  WHERE `+column+` = ? AND scope = ? AND source_key = ? AND id = ?`,
			value, scope, sourceKey, comment.ID,
		).Scan(&status, &turn)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			continue
		case err != nil:
			return nil, fmt.Errorf("store: read diff review comment %s of %s: %w", comment.ID, owner, err)
		case status == "draft", turn == sentTurnID:
			continue
		default:
			return nil, ErrDiffReviewCommentsSentElsewhere
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("store: claim diff review comments for %s/%s: %w", owner, scope, err)
	}
	return claimed, nil
}

// ReleaseDiffReviewCommentsSent returns to drafts the comments ids a claim
// for sentTurnID marked, when the message that claimed them was not sent.
// A comment edited or claimed again since is left alone.
func (s *Store) ReleaseDiffReviewCommentsSent(owner DiffReviewOwner, scope, sourceKey string, ids []string, sentTurnID string) error {
	return s.moveClaimedDiffReviewComments(owner, scope, sourceKey, ids, sentTurnID, "", "")
}

// RetargetDiffReviewCommentsSent moves the comments ids a claim for
// fromTurnID marked to the turn toTurnID, when the message that claimed
// them is placed in another turn as the row toItemID. The claim names
// toItemID from then on and still waits for what it waited for.
func (s *Store) RetargetDiffReviewCommentsSent(owner DiffReviewOwner, scope, sourceKey string, ids []string, fromTurnID, toTurnID, toItemID string) error {
	if strings.TrimSpace(toTurnID) == "" || strings.TrimSpace(toItemID) == "" {
		return fmt.Errorf("store: retarget diff review comments: the turn and the message row are required")
	}
	return s.moveClaimedDiffReviewComments(owner, scope, sourceKey, ids, fromTurnID, toTurnID, toItemID)
}

// moveClaimedDiffReviewComments moves the comments ids sent in fromTurnID
// to toTurnID and the row toItemID, or back to drafts when toTurnID is
// empty.
func (s *Store) moveClaimedDiffReviewComments(owner DiffReviewOwner, scope, sourceKey string, ids []string, fromTurnID, toTurnID, toItemID string) error {
	if err := owner.validate(); err != nil {
		return err
	}
	ids = uniqueNonEmptyStrings(ids)
	if len(ids) == 0 {
		return nil
	}
	encoded, err := json.Marshal(ids)
	if err != nil {
		return fmt.Errorf("store: encode diff review comment ids: %w", err)
	}
	column, value := owner.column()
	if _, err := s.db.Exec(
		`UPDATE diff_review_comments
		    SET status = CASE WHEN ?1 = '' THEN 'draft' ELSE 'sent' END,
		        sent_at = CASE WHEN ?1 = '' THEN 0 ELSE sent_at END,
		        sent_turn_id = ?1,
		        claim_thread_id = CASE WHEN ?1 = '' OR claim_item_id = '' THEN '' ELSE claim_thread_id END,
		        claim_item_id = CASE WHEN ?1 = '' OR claim_item_id = '' THEN '' ELSE ?7 END,
		        claim_settles = CASE WHEN ?1 = '' OR claim_item_id = '' THEN '' ELSE claim_settles END
		  WHERE `+column+` = ?2 AND scope = ?3 AND source_key = ?4 AND status = 'sent' AND sent_turn_id = ?5
		    AND id IN (SELECT value FROM json_each(?6))`,
		toTurnID, value, scope, sourceKey, fromTurnID, string(encoded), toItemID,
	); err != nil {
		return fmt.Errorf("store: move diff review comments of %s from turn %s: %w", owner, fromTurnID, err)
	}
	return nil
}

// RebindReviewClaims moves pending review comments with the steers a
// provider discarded. A single confirmation or cancellation then settles
// the whole group under the replacement message.
func (s *Store) RebindReviewClaims(threadID string, itemIDs []string, toItemID, toTurnID string) error {
	encoded, err := json.Marshal(itemIDs)
	if err != nil {
		return fmt.Errorf("store: encode interrupted message IDs: %w", err)
	}
	_, err = s.db.Exec(
		`UPDATE diff_review_comments
		    SET sent_turn_id = ?, claim_item_id = ?
		  WHERE claim_thread_id = `+boundText+` AND claim_item_id <> '' AND claim_settles <> ''
		    AND claim_item_id IN (SELECT value FROM json_each(?))`,
		toTurnID, toItemID, threadID, string(encoded))
	if err != nil {
		return fmt.Errorf("store: move review claims to %s/%s: %w", threadID, toItemID, err)
	}
	return nil
}

// ReleaseUnsettledDiffReviewClaims returns to drafts every comment a claim
// marked sent whose message was never delivered, and reports how many. Run
// it only while no message can be in flight (App boot): a claim still
// unsettled then belongs to a message whose row the previous instance never
// persisted, or that no provider confirmed.
func (s *Store) ReleaseUnsettledDiffReviewClaims() (int, error) {
	res, err := s.db.Exec(
		`UPDATE diff_review_comments
		    SET status = CASE WHEN status = 'sent' THEN 'draft' ELSE status END,
		        sent_at = CASE WHEN status = 'sent' THEN 0 ELSE sent_at END,
		        sent_turn_id = CASE WHEN status = 'sent' THEN '' ELSE sent_turn_id END,
		        claim_thread_id = '', claim_item_id = '', claim_settles = ''
		  WHERE claim_item_id <> '' AND claim_settles <> ''`,
	)
	if err != nil {
		return 0, fmt.Errorf("store: release unsettled diff review claims: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("store: release unsettled diff review claims: %w", err)
	}
	return int(n), nil
}

// settleDiffReviewClaimsTx settles the claims of the message the row
// threadID/itemID carries: the provider confirmed it consumed the message.
// The confirmation writes run it in their transaction
// (PlaceUserItemsAfterBoundary, UpdateItemMetaAtBoundary).
func settleDiffReviewClaimsTx(tx sqlExecutor, threadID, itemID string) error {
	if _, err := tx.Exec(
		`UPDATE diff_review_comments SET claim_settles = ''
		  WHERE claim_item_id <> '' AND claim_thread_id = `+boundText+` AND claim_item_id = `+boundText+` AND claim_settles <> ''`,
		threadID, itemID,
	); err != nil {
		return fmt.Errorf("store: settle the review claims of %s/%s: %w", threadID, itemID, err)
	}
	return nil
}

// DiffReviewCommentSource is one owner's scope and source key, whose review
// panes show a change.
type DiffReviewCommentSource struct {
	Owner     DiffReviewOwner
	Scope     string
	SourceKey string
}

// DiffReviewReturnedComments are the comments of one source that a retire
// returned to drafts, each with the body its message carried.
type DiffReviewReturnedComments struct {
	DiffReviewCommentSource
	Comments []DiffReviewCommentSnapshot
}

// RetireUndeliveredUserRow takes back a message the provider never
// consumed: in one transaction it returns to drafts the comments still
// marked sent by the message the row threadID/itemID carries, settled or
// not, and deletes the row if it exists (a deferred message has none). It
// returns the comments it returned, by source. A comment edited since its
// message claimed it is not among them: the edit cleared the claim. So
// each returned body is the one the message carries. A row still marked
// pendingFlush that the residue rule calls history
// (unconfirmedUserRowResidueSQL) is refused with ErrUserRowIsHistory: its
// message was shown as sent and a later session ran with it, so it is not
// the caller's to take back.
func (s *Store) RetireUndeliveredUserRow(threadID, itemID string) ([]DiffReviewReturnedComments, error) {
	if strings.TrimSpace(threadID) == "" || strings.TrimSpace(itemID) == "" {
		return nil, fmt.Errorf("store: retire undelivered user row: the thread and the row are required")
	}
	var sources []DiffReviewReturnedComments
	err := s.writeItems(threadID, nil, "retire undelivered user row "+threadID+"/"+itemID, func(tx *sql.Tx, w *cardWrite) error {
		var err error
		sources, err = retireUndeliveredUserRowTx(tx, w, threadID, itemID)
		return err
	})
	if err != nil {
		return nil, err
	}
	return sources, nil
}

// retireUndeliveredUserRowTx is RetireUndeliveredUserRow inside the
// caller's item write.
func retireUndeliveredUserRowTx(tx *sql.Tx, w *cardWrite, threadID, itemID string) ([]DiffReviewReturnedComments, error) {
	var history bool
	if err := tx.QueryRow(markedHistoryRowSQL, threadID, itemID).Scan(&history); err != nil {
		return nil, fmt.Errorf("store: retire undelivered user row %s/%s: check it is not history: %w", threadID, itemID, err)
	}
	if history {
		return nil, fmt.Errorf("store: retire undelivered user row %s/%s: %w", threadID, itemID, ErrUserRowIsHistory)
	}
	fail := func(err error) ([]DiffReviewReturnedComments, error) {
		return nil, fmt.Errorf("store: return the review comments of %s/%s: %w", threadID, itemID, err)
	}
	rows, err := tx.Query(
		`UPDATE diff_review_comments
		    SET status = CASE WHEN status = 'sent' THEN 'draft' ELSE status END,
		        sent_at = CASE WHEN status = 'sent' THEN 0 ELSE sent_at END,
		        sent_turn_id = CASE WHEN status = 'sent' THEN '' ELSE sent_turn_id END,
		        claim_thread_id = '', claim_item_id = '', claim_settles = ''
		  WHERE claim_item_id <> '' AND claim_thread_id = `+boundText+` AND claim_item_id = `+boundText+`
		RETURNING COALESCE(thread_id, ''), COALESCE(pr_key, ''), scope, source_key, id, body`,
		threadID, itemID,
	)
	if err != nil {
		return fail(err)
	}
	var sources []DiffReviewReturnedComments
	index := map[DiffReviewCommentSource]int{}
	for rows.Next() {
		var source DiffReviewCommentSource
		var comment DiffReviewCommentSnapshot
		if err := rows.Scan(&source.Owner.ThreadID, &source.Owner.PRKey, &source.Scope, &source.SourceKey, &comment.ID, &comment.Body); err != nil {
			_ = rows.Close()
			return fail(err)
		}
		i, seen := index[source]
		if !seen {
			i = len(sources)
			index[source] = i
			sources = append(sources, DiffReviewReturnedComments{DiffReviewCommentSource: source})
		}
		sources[i].Comments = append(sources[i].Comments, comment)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return fail(err)
	}
	if err := rows.Close(); err != nil {
		return fail(err)
	}
	if err := deleteThreadItemTx(tx, w, threadID, itemID); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	return sources, nil
}

func (s *Store) diffReviewCommentsAlreadySent(owner DiffReviewOwner, scope, sourceKey string, ids []string, sentTurnID string) (_ bool, err error) {
	column, value := owner.column()
	query := `SELECT id
	            FROM diff_review_comments
	           WHERE ` + column + ` = ?
	             AND scope = ?
	             AND source_key = ?
	             AND status = 'sent'
	             AND sent_turn_id = ?
	             AND id IN (` + placeholders(len(ids)) + `)`
	args := make([]any, 0, 4+len(ids))
	args = append(args, value, scope, sourceKey, sentTurnID)
	for _, id := range ids {
		args = append(args, id)
	}
	rows, err := s.reader().Query(query, args...)
	if err != nil {
		return false, fmt.Errorf("store: check sent diff review comments for %s/%s: %w", owner, scope, err)
	}
	defer closeRows(rows, "store: check sent diff review comments", &err)
	found := make(map[string]bool, len(ids))
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return false, fmt.Errorf("store: scan sent diff review comment id: %w", err)
		}
		found[id] = true
	}
	if err := rows.Err(); err != nil {
		return false, fmt.Errorf("store: iterate sent diff review comment ids: %w", err)
	}
	return len(found) == len(ids), nil
}

// diffReviewCommentColumns is a comment row as scanOwnedDiffReviewComment
// reads it.
const diffReviewCommentColumns = `id, thread_id, pr_key, scope, source_key, commit_sha, file_path, status, old_line, new_line, side,
		        start_old_line, start_new_line, reply_thread_id, reply_root_id,
		        selected_text, body, sent_at, sent_turn_id, created_at, updated_at`

func (s *Store) GetDiffReviewComment(owner DiffReviewOwner, commentID string) (DiffReviewComment, error) {
	if err := owner.validate(); err != nil {
		return DiffReviewComment{}, err
	}
	column, value := owner.column()
	row := s.reader().QueryRow(
		`SELECT `+diffReviewCommentColumns+`
		   FROM diff_review_comments
		  WHERE `+column+` = ? AND id = ?`,
		value, commentID,
	)
	comment, err := scanOwnedDiffReviewComment(row)
	if err != nil {
		if err == sql.ErrNoRows {
			return DiffReviewComment{}, fmt.Errorf("store: diff review comment %s not found on %s", commentID, owner)
		}
		return DiffReviewComment{}, fmt.Errorf("store: get diff review comment %s of %s: %w", commentID, owner, err)
	}
	return comment, nil
}

func (s *Store) ListDiffReviewComments(owner DiffReviewOwner, scope, sourceKey string) (_ []DiffReviewComment, err error) {
	if err := owner.validate(); err != nil {
		return nil, err
	}
	scope, err = NormalizeDiffReviewScope(scope)
	if err != nil {
		return nil, err
	}
	sourceKey, err = NormalizeDiffReviewSourceKey(sourceKey)
	if err != nil {
		return nil, err
	}
	column, value := owner.column()
	rows, err := s.reader().Query(
		`SELECT `+diffReviewCommentColumns+`
		   FROM diff_review_comments
		  WHERE `+column+` = ? AND scope = ? AND source_key = ? AND status <> 'resolved'
		  ORDER BY file_path ASC, old_line ASC, new_line ASC, created_at ASC`,
		value, scope, sourceKey,
	)
	if err != nil {
		return nil, fmt.Errorf("store: list diff review comments %s/%s: %w", owner, scope, err)
	}
	defer closeRows(rows, "store: list diff review comments", &err)

	out := []DiffReviewComment{}
	for rows.Next() {
		comment, err := scanOwnedDiffReviewComment(rows)
		if err != nil {
			return nil, fmt.Errorf("store: scan diff review comment: %w", err)
		}
		out = append(out, comment)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: iterate diff review comments %s/%s: %w", owner, scope, err)
	}
	return out, nil
}

// DiffReviewMessageRows are user rows of thread ThreadID that an earlier
// dispatch of one message landed as, and that are still to be retired.
type DiffReviewMessageRows struct {
	ThreadID string
	ItemIDs  []string
}

// ListDraftDiffReviewCommentsByID reads the owner's drafts ids for a
// message to send, failing unless every one is a draft. A comment the
// claim of one of heldBy's rows holds counts as a draft: it is the same
// message's, sent again, and the retire of that row returns it before the
// new claim takes it (RetireUndeliveredUserRow).
func (s *Store) ListDraftDiffReviewCommentsByID(owner DiffReviewOwner, scope, sourceKey string, ids []string, heldBy DiffReviewMessageRows) (_ []DiffReviewComment, err error) {
	if err := owner.validate(); err != nil {
		return nil, err
	}
	scope, err = NormalizeDiffReviewScope(scope)
	if err != nil {
		return nil, err
	}
	sourceKey, err = NormalizeDiffReviewSourceKey(sourceKey)
	if err != nil {
		return nil, err
	}
	wanted := uniqueNonEmptyStrings(ids)
	if len(wanted) == 0 {
		return []DiffReviewComment{}, nil
	}
	if len(wanted) > MaxDiffReviewCommentIDs {
		return nil, fmt.Errorf("store: too many diff review comments selected")
	}
	held, err := json.Marshal(uniqueNonEmptyStrings(heldBy.ItemIDs))
	if err != nil {
		return nil, fmt.Errorf("store: encode the rows holding diff review comments: %w", err)
	}
	column, value := owner.column()
	query := `SELECT ` + diffReviewCommentColumns + `
	            FROM diff_review_comments
	           WHERE ` + column + ` = ?
	             AND scope = ?
	             AND source_key = ?
	             AND (status = 'draft'
	                  OR (status = 'sent' AND claim_item_id <> '' AND claim_thread_id = ` + boundText + `
	                      AND claim_item_id IN (SELECT value FROM json_each(?))))
	             AND id IN (` + placeholders(len(wanted)) + `)
	           ORDER BY file_path ASC, old_line ASC, new_line ASC, created_at ASC`
	args := make([]any, 0, 5+len(wanted))
	args = append(args, value, scope, sourceKey, heldBy.ThreadID, string(held))
	for _, id := range wanted {
		args = append(args, id)
	}
	rows, err := s.reader().Query(query, args...)
	if err != nil {
		return nil, fmt.Errorf("store: list selected draft diff review comments %s/%s: %w", owner, scope, err)
	}
	defer closeRows(rows, "store: encode the rows holding diff review comments", &err)

	out := make([]DiffReviewComment, 0, len(wanted))
	found := make(map[string]bool, len(wanted))
	for rows.Next() {
		comment, err := scanOwnedDiffReviewComment(rows)
		if err != nil {
			return nil, fmt.Errorf("store: scan selected draft diff review comment: %w", err)
		}
		out = append(out, comment)
		found[comment.ID] = true
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: iterate selected draft diff review comments %s/%s: %w", owner, scope, err)
	}
	if len(found) != len(wanted) {
		return nil, ErrDiffReviewCommentsNotDrafts
	}
	return out, nil
}

// scanOwnedDiffReviewComment reads a diffReviewCommentColumns row, whose
// owner is a thread or a PR.
func scanOwnedDiffReviewComment(scanner interface{ Scan(...any) error }) (DiffReviewComment, error) {
	var comment DiffReviewComment
	var threadID, prKey sql.NullString
	if err := scanner.Scan(
		&comment.ID, &threadID, &prKey, &comment.Scope, &comment.SourceKey, &comment.CommitSHA, &comment.FilePath, &comment.Status,
		&comment.OldLine, &comment.NewLine, &comment.Side,
		&comment.StartOldLine, &comment.StartNewLine, &comment.ReplyThreadID, &comment.ReplyRootID,
		&comment.SelectedText, &comment.Body,
		&comment.SentAt, &comment.SentTurnID, &comment.CreatedAt, &comment.UpdatedAt,
	); err != nil {
		return DiffReviewComment{}, err
	}
	comment.ThreadID, comment.PRKey = threadID.String, prKey.String
	return comment, nil
}

// scanDiffReviewComment reads a thread-owned row without its pr_key, as
// a transfer exports it (transferDiffCommentColumns).
func scanDiffReviewComment(scanner interface{ Scan(...any) error }) (DiffReviewComment, error) {
	var comment DiffReviewComment
	if err := scanner.Scan(
		&comment.ID, &comment.ThreadID, &comment.Scope, &comment.SourceKey, &comment.CommitSHA, &comment.FilePath, &comment.Status,
		&comment.OldLine, &comment.NewLine, &comment.Side,
		&comment.StartOldLine, &comment.StartNewLine, &comment.ReplyThreadID, &comment.ReplyRootID,
		&comment.SelectedText, &comment.Body,
		&comment.SentAt, &comment.SentTurnID, &comment.CreatedAt, &comment.UpdatedAt,
	); err != nil {
		return DiffReviewComment{}, err
	}
	return comment, nil
}
