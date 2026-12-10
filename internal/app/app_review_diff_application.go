package app

import (
	"errors"

	"agent-overflow/internal/reviewdiffapp"
	"agent-overflow/internal/reviewimage"
)

// The review diffs' wire shapes, owned by internal/reviewdiffapp and named
// here so the bound methods keep their Go and TS names.
type (
	// ReviewDiffChunk is patch bytes [Offset, NextOffset) of an open
	// review diff.
	ReviewDiffChunk = reviewdiffapp.ReviewDiffChunk
	// ReviewDiffOpened answers an Open*Diff call.
	ReviewDiffOpened = reviewdiffapp.ReviewDiffOpened
	// ReviewDiffFile names one file of an opened diff.
	ReviewDiffFile = reviewdiffapp.ReviewDiffFile
	// ReviewDiffFileSizes answers one ReviewDiffFile.
	ReviewDiffFileSizes = reviewdiffapp.ReviewDiffFileSizes
	// ReviewDiffImage answers GetReviewDiffImage and GetEditDiffImage.
	ReviewDiffImage = reviewdiffapp.ReviewDiffImage
	// ReviewDiffImageSide is one side of a review diff image.
	ReviewDiffImageSide = reviewdiffapp.ReviewDiffImageSide
)

// reviewDiffService returns the owner of the review diffs clients hold:
// their handles, the files records git-backed opens pin, the worktree
// snapshot directory and the review image store. Every dependency is read
// when it is used, since Start sets the data directory, the git core, the
// lifetime and the transport server after a bare App may have built the
// service.
func (a *App) reviewDiffService() *reviewdiffapp.Service {
	a.reviewDiffOnce.Do(func() {
		a.reviewDiff = reviewdiffapp.New(reviewdiffapp.Deps{
			Context:         a.lifeCtx,
			Git:             a.gitCore,
			DataDir:         func() string { return a.configDir },
			Workspace:       a.reviewWorkspace,
			RequireScope:    a.requireScope,
			MintImageTicket: a.mintLocalImageTicket,
			ShuttingDown:    a.shuttingDown.Load,
			ShutdownError:   ErrShuttingDown,
		})
	})
	return a.reviewDiff
}

// reviewDiffImages is the image store review diff, edit and git blob
// images share, served by the ticketed image route.
func (a *App) reviewDiffImages() *reviewimage.Store {
	return a.reviewDiffService().Images()
}

// mintLocalImageTicket mints the ticketed URL of an image store entry.
func (a *App) mintLocalImageTicket(contentID string) (string, error) {
	server := a.transportServer.Load()
	if server == nil {
		return "", errors.New("transport is not serving")
	}
	return server.MintLocalImageTicket(contentID)
}
