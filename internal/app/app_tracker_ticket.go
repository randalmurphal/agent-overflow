package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"time"

	"agent-overflow/internal/errorsx"
	"agent-overflow/internal/tracker"
	"agent-overflow/internal/trackerapp"
	"agent-overflow/internal/transport"
)

// A ticket's bound methods: its subscription and read, the reads a write
// form needs, and the tickets a file crosses on (attachments, saved
// through the tracker routes in internal/transport/trackerroutes.go).
// A method that names a connection runs on the computer that holds it,
// which a client pins (methodFamilies.ts, family "trackerConnection"); one
// that names a subscription, on the computer that answered the subscribe.

// SubscribeTrackerTicket subscribes the calling client to an issue's
// ticket. The answer comes from this computer's copy of the issue; the
// ticket's reads of the tracker follow it, and tracker:issue_updated
// tells what they change. visible is whether the client shows the
// ticket now: a ticket subscribed hidden is not read from the tracker
// until it is shown (SetTrackerSubscriptionVisible) or refreshed. The
// subscription is released by ReleaseTrackerSubscription or when the
// client's connection ends, and takes SetTrackerSubscriptionVisible and
// RefreshTrackerSubscription as a board's does.
//
//ao:scope tracker:read
//ao:route home
//ao:callerbound
func (a *App) SubscribeTrackerTicket(ctx context.Context, connectionID, issue string, visible bool) (trackerapp.TicketSubscription, error) {
	conn, err := transport.CallerConnection(ctx)
	if err != nil {
		return trackerapp.TicketSubscription{}, err
	}
	svc, err := a.trackerService()
	if err != nil {
		return trackerapp.TicketSubscription{}, err
	}
	sub, err := svc.SubscribeTicket(connectionID, tracker.IssueID(issue), visible, trackerSubscriptionTie(conn, svc))
	return sub, trackerError(err)
}

// TrackerTicket reads a subscribed ticket as its subscribers were last
// told of it, from memory: after an event that says it changed, a
// reconnect, or a gap.
//
//ao:scope tracker:read
//ao:route home
func (a *App) TrackerTicket(ctx context.Context, subscriptionID string) (trackerapp.TicketView, error) {
	svc, err := a.trackerService()
	if err != nil {
		return trackerapp.TicketView{}, err
	}
	out, err := svc.TicketDetail(subscriptionID)
	return out, trackerError(err)
}

// MintTrackerAttachmentUploadTicket returns the URL a client PUTs one
// file of size bytes to, attaching it to the issue as filename; the PUT
// answers the write's outcome. A tracker that stores no files (Linear),
// and a file larger than its tracker stores, are refused here, before any
// byte crosses the network.
//
//ao:scope tracker:operate
//ao:route home
func (a *App) MintTrackerAttachmentUploadTicket(ctx context.Context, connectionID, issue, filename string, size int64) (string, error) {
	if size < 0 {
		return "", errorsx.Public("tracker_request_invalid", "nothing was sent: an attachment needs a size", trackerapp.ErrInvalidRequest)
	}
	if err := errors.Join(tracker.CheckIssueID(tracker.IssueID(issue)), tracker.CheckFileName(filename)); err != nil {
		return "", trackerError(err)
	}
	svc, err := a.trackerService()
	if err != nil {
		return "", err
	}
	ceiling, err := svc.AttachmentCeiling(ctx, connectionID)
	switch {
	case err != nil:
		return "", trackerError(err)
	case ceiling == 0:
		return "", errorsx.Public("tracker_attachments_unsupported", "this tracker does not store files, so nothing can be attached to its tickets", tracker.ErrUnsupported)
	case size > ceiling:
		return "", errorsx.Public("tracker_attachment_too_large",
			fmt.Sprintf("the tracker stores files up to %s, and this one is %s; share it another way and link to it", byteSize(ceiling), byteSize(size)),
			fmt.Errorf("%w: a file of %d bytes, over %d", tracker.ErrInvalidInput, size, ceiling))
	}
	server := a.transportServer.Load()
	if server == nil {
		return "", errors.New("tracker attachment: transport is not serving")
	}
	return server.MintTrackerUploadTicket(connectionID, issue, filename, size)
}

// MintTrackerAttachmentDownloadTicket returns the URL a client GETs one
// attachment of a subscribed ticket from, saved under its name. It asks
// the tracker nothing: the attachment must be on the ticket as its
// subscribers were last told of it.
//
//ao:scope tracker:read
//ao:route home
func (a *App) MintTrackerAttachmentDownloadTicket(ctx context.Context, subscriptionID, attachmentID string) (string, error) {
	svc, err := a.trackerService()
	if err != nil {
		return "", err
	}
	connection, issue, att, err := svc.TicketAttachment(subscriptionID, attachmentID)
	if err != nil {
		return "", trackerError(err)
	}
	server := a.transportServer.Load()
	if server == nil {
		return "", errors.New("tracker attachment: transport is not serving")
	}
	return server.MintTrackerDownloadTicket(connection, string(issue), att.ID, att.Name)
}

// SaveTrackerAttachment saves one attachment of a subscribed ticket into
// this computer's Downloads folder and returns the path, for a client that
// cannot run a browser download (frontend utils/fileSaveAction.ts). Like
// the download ticket it finds the attachment on the ticket as its
// subscribers were last told of it; the bytes stream from the tracker into
// the file, so none is held in memory. A save cut short, by the tracker or
// by the budget, leaves no file.
//
//ao:scope tracker:operate
//ao:route home
//ao:budget 30m
func (a *App) SaveTrackerAttachment(ctx context.Context, subscriptionID, attachmentID string) (string, error) {
	svc, err := a.trackerService()
	if err != nil {
		return "", err
	}
	connection, issue, att, err := svc.TicketAttachment(subscriptionID, attachmentID)
	if err != nil {
		return "", trackerError(err)
	}
	ctx, cancel := a.trackerRun(ctx, "SaveTrackerAttachment", "Saving "+att.Name, "open the ticket in the tracker to save it from there")
	defer cancel()
	path, err := a.saveDownloadFrom(att.Name, att.MimeType, func(w io.Writer) error {
		return svc.Download(ctx, connection, string(issue), att.ID, w)
	})
	return path, trackerRunError(ctx, err)
}

// byteSize is n bytes as a person reads a file's size.
func byteSize(n int64) string {
	switch {
	case n >= 1<<30 && n%(1<<30) == 0:
		return fmt.Sprintf("%d GB", n>>30)
	case n >= 1<<30:
		return fmt.Sprintf("%.1f GB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1f KB", float64(n)/(1<<10))
	}
	return fmt.Sprintf("%d bytes", n)
}

// TrackerTransfer adapts the tracker service onto the transport's tracker
// routes. A package function, not a method, so it never becomes an RPC.
func TrackerTransfer(a *App) transport.TrackerTransfer { return trackerTransfer{app: a} }

type trackerTransfer struct{ app *App }

// AttachTrackerFile attaches the upload's file. The write runs with the
// request's values and not its end, so a client that leaves after its
// last byte still has its file attached and its ticket told; one that
// leaves or stops sending before ends the body's read, and the write is
// not applied. Its whole run is bounded (trackerAttachBound).
func (t trackerTransfer) AttachTrackerFile(upload transport.TrackerUpload) (json.RawMessage, error) {
	svc, err := t.app.trackerService()
	if err != nil {
		return nil, err
	}
	ctx, cancel := withinBudget(context.WithoutCancel(upload.Context), budgetExceeded{
		doing: "Attaching the file", budget: t.app.trackerAttachBound(upload.Size), then: trackerapp.LostWriteCheck(tracker.StepUpload)})
	defer cancel()
	view, err := svc.Attach(ctx, upload.Connection, upload.Issue,
		[]tracker.File{{Name: upload.Filename, Content: upload.Body, Size: upload.Size}})
	if err != nil {
		return nil, trackerWriteError(ctx, tracker.StepUpload, err)
	}
	out, err := json.Marshal(view)
	if err != nil {
		return nil, fmt.Errorf("tracker attachment: encode the write's outcome: %w", err)
	}
	return out, nil
}

// trackerAttachBound is the whole run of an attach of size bytes: the
// window the route gives the file's transfer for its size and the
// allowance every hop gives its answer (transport.AnswerAllowance:
// the tracker's wait for its answer after the last byte and a write's
// budget for the refresh after it). 14 minutes up to 10 MiB; about 17 hours for 2 GB,
// nearly all of it the transfer at its slowest rate.
func (a *App) trackerAttachBound(size int64) time.Duration {
	if a.trackerBudget > 0 {
		return a.trackerBudget
	}
	return transport.AttachmentTransferWindowFor(size) + transport.AnswerAllowance
}

// DownloadTrackerAttachment streams one attachment to to, ending with ctx.
func (t trackerTransfer) DownloadTrackerAttachment(ctx context.Context, connection, issue, attachment string, to io.Writer) error {
	svc, err := t.app.trackerService()
	if err != nil {
		return err
	}
	return trackerError(svc.Download(ctx, connection, issue, attachment, to))
}

// The reads a write form needs. Each asks the tracker and is bounded, the
// whole call, by its method's budget (trackerRun), so the answer
// arrives before the client stops waiting and says the tracker was too
// slow and to try again. Their context reaches the network, so none is
// caller-bound.

// TrackerBoardProjects lists the projects a board shows, which its
// create form offers.
//
//ao:scope tracker:read
//ao:route home
func (a *App) TrackerBoardProjects(ctx context.Context, connectionID, board string) ([]trackerapp.ProjectView, error) {
	return trackerFormRead(a, ctx, "TrackerBoardProjects", "Listing the board's projects", func(ctx context.Context, svc *trackerapp.Service) ([]trackerapp.ProjectView, error) {
		return svc.BoardProjects(ctx, connectionID, board)
	})
}

// TrackerIssueTypes lists the issue types a project's create form offers.
//
//ao:scope tracker:read
//ao:route home
func (a *App) TrackerIssueTypes(ctx context.Context, connectionID, project string) ([]trackerapp.IssueTypeView, error) {
	return trackerFormRead(a, ctx, "TrackerIssueTypes", "Listing the project's issue types", func(ctx context.Context, svc *trackerapp.Service) ([]trackerapp.IssueTypeView, error) {
		return svc.IssueTypes(ctx, connectionID, project)
	})
}

// TrackerProjectIssueTypes lists the issue types a project has, which a
// user who can see it reads whatever it may create.
//
//ao:scope tracker:read
//ao:route home
func (a *App) TrackerProjectIssueTypes(ctx context.Context, connectionID, project string) ([]trackerapp.IssueTypeView, error) {
	return trackerFormRead(a, ctx, "TrackerProjectIssueTypes", "Listing the project's issue types", func(ctx context.Context, svc *trackerapp.Service) ([]trackerapp.IssueTypeView, error) {
		return svc.ProjectIssueTypes(ctx, connectionID, project)
	})
}

// TrackerCreateFields lists the fields a create of issueType in project
// takes.
//
//ao:scope tracker:read
//ao:route home
func (a *App) TrackerCreateFields(ctx context.Context, connectionID, project, issueType string) ([]trackerapp.FieldView, error) {
	return trackerFormRead(a, ctx, "TrackerCreateFields", "Reading the create form's fields", func(ctx context.Context, svc *trackerapp.Service) ([]trackerapp.FieldView, error) {
		return svc.CreateFields(ctx, connectionID, project, issueType)
	})
}

// TrackerMoves lists the moves an issue's workflow allows now, with the
// fields each one's screen takes.
//
//ao:scope tracker:read
//ao:route home
func (a *App) TrackerMoves(ctx context.Context, connectionID, issue string) ([]trackerapp.MoveView, error) {
	return trackerFormRead(a, ctx, "TrackerMoves", "Reading the ticket's moves", func(ctx context.Context, svc *trackerapp.Service) ([]trackerapp.MoveView, error) {
		return svc.Moves(ctx, connectionID, issue)
	})
}

// TrackerAssignableUsers lists the users text matches who may be assigned
// in scope.
//
//ao:scope tracker:read
//ao:route home
func (a *App) TrackerAssignableUsers(ctx context.Context, connectionID string, scope trackerapp.FieldScopeInput, text string) (trackerapp.UserListView, error) {
	return trackerFormRead(a, ctx, "TrackerAssignableUsers", "Finding the people who may be assigned", func(ctx context.Context, svc *trackerapp.Service) (trackerapp.UserListView, error) {
		return svc.AssignableUsers(ctx, connectionID, scope, text)
	})
}

// TrackerChoices lists the values text matches that field allows in
// scope.
//
//ao:scope tracker:read
//ao:route home
func (a *App) TrackerChoices(ctx context.Context, connectionID string, scope trackerapp.FieldScopeInput, field, text string) (trackerapp.ChoiceListView, error) {
	return trackerFormRead(a, ctx, "TrackerChoices", "Listing the field's values", func(ctx context.Context, svc *trackerapp.Service) (trackerapp.ChoiceListView, error) {
		return svc.Choices(ctx, connectionID, scope, field, text)
	})
}

// TrackerSprintChoices lists the active and future sprints the ticket
// can be moved to, each with the board a move to it names, as this
// computer's copy of those boards holds them.
//
//ao:scope tracker:read
//ao:route home
func (a *App) TrackerSprintChoices(ctx context.Context, connectionID, issue string) ([]trackerapp.SprintChoiceView, error) {
	svc, err := a.trackerService()
	if err != nil {
		return nil, err
	}
	out, err := svc.SprintChoices(connectionID, tracker.IssueID(issue))
	return out, trackerError(err)
}

// TrackerLinkTypes lists the tracker's link types.
//
//ao:scope tracker:read
//ao:route home
func (a *App) TrackerLinkTypes(ctx context.Context, connectionID string) ([]trackerapp.LinkTypeView, error) {
	return trackerFormRead(a, ctx, "TrackerLinkTypes", "Listing the link types", func(ctx context.Context, svc *trackerapp.Service) ([]trackerapp.LinkTypeView, error) {
		return svc.LinkTypes(ctx, connectionID)
	})
}

// TrackerLookup finds the issues keys name.
//
//ao:scope tracker:read
//ao:route home
func (a *App) TrackerLookup(ctx context.Context, connectionID string, keys []string) (trackerapp.LookupView, error) {
	return trackerFormRead(a, ctx, "TrackerLookup", "Looking up the keys", func(ctx context.Context, svc *trackerapp.Service) (trackerapp.LookupView, error) {
		return svc.Lookup(ctx, connectionID, keys)
	})
}

// TrackerSearch is one page of the issues a search's text matches.
//
//ao:scope tracker:read
//ao:route home
func (a *App) TrackerSearch(ctx context.Context, connectionID string, in trackerapp.SearchRequest) (trackerapp.SearchPageView, error) {
	return trackerFormRead(a, ctx, "TrackerSearch", "Searching the tracker", func(ctx context.Context, svc *trackerapp.Service) (trackerapp.SearchPageView, error) {
		return svc.Search(ctx, connectionID, in)
	})
}

// TrackerComments reads a page of an issue's comments after the first,
// which the ticket holds.
//
//ao:scope tracker:read
//ao:route home
func (a *App) TrackerComments(ctx context.Context, connectionID, issue, page string) (trackerapp.CommentPageView, error) {
	return trackerFormRead(a, ctx, "TrackerComments", "Reading earlier comments", func(ctx context.Context, svc *trackerapp.Service) (trackerapp.CommentPageView, error) {
		return svc.Comments(ctx, connectionID, issue, page)
	})
}

// trackerFormRead runs read, bounded by method's budget, and answers its
// refusal's sentence.
func trackerFormRead[T any](a *App, ctx context.Context, method, doing string, read func(context.Context, *trackerapp.Service) (T, error)) (T, error) {
	svc, err := a.trackerService()
	if err != nil {
		var zero T
		return zero, err
	}
	ctx, cancel := a.trackerRun(ctx, method, doing, trackerSlow)
	defer cancel()
	out, err := read(ctx, svc)
	return out, trackerRunError(ctx, err)
}
