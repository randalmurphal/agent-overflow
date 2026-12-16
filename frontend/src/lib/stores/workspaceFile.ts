import type { FileLocation } from '../types/fileLocation';
import { threadMachine } from './attachedBackends.svelte';
import { getThreadPaneOf, revealPane } from './panes.svelte';
import { companionSubjectKey } from './companionSubject';
import { companionForSource, openCompanion, setReviewFile } from './companionPanes.svelte';

export function showWorkspaceFile(paneId: string, file: FileLocation): void {
  const pane = getThreadPaneOf(paneId);
  if (!pane?.workspace || !pane.thread || threadMachine(pane.threadId ?? '', pane.workspace.projectId) !== file.backend) {
    throw new Error('This file needs its original workspace.');
  }
  const previous = companionForSource(pane.paneId, 'review');
  const returnToReview = previous?.file?.returnToReview ?? !!previous;
  const review = openCompanion(pane.paneId, 'review', { reveal: false });
  if (!review) throw new Error('Could not open a review pane for this file.');
  setReviewFile(review, { ...file, returnToReview, subject: companionSubjectKey(pane) });
  revealPane(review.paneId);
}
