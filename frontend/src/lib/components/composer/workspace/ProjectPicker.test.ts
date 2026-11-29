import { expect, it } from 'vitest';
import { fireEvent, render, screen, waitFor } from '@testing-library/svelte';

import ProjectPicker from './ProjectPicker.svelte';
import { createThreadPane } from '../../../stores/thread.svelte';
import { addProjectLocal } from '../../../stores/projects.svelte';
import { getToasts } from '../../../stores/toast.svelte';
import { noteProject } from '../../../transport/entityIndex';
import { HOME_BACKEND } from '../../../transport/backendKey';
import type { Project } from '../../../types/models';
import { setBindingMock } from '../../../../test/mocks/bindings-app';
import { stageBackend } from '../../../../test/helpers/backends';
import { makeThread } from '../../../../test/helpers/chat';

function makeProject(id: string, name: string): Project {
  return { id, name, path: `/repos/${id}`, sortPosition: 0, createdAt: 0, updatedAt: 0, archived: false };
}

// With several computers attached, a project whose owner is unknown has no
// computer to stage the draft on; the picker says so and moves nothing.
it('refuses a project no computer is known to own and keeps the draft where it is', async () => {
  stageBackend();
  const owned = makeProject('project-1', 'Owned');
  const unowned = makeProject('project-2', 'Unowned');
  addProjectLocal(owned);
  addProjectLocal(unowned);
  noteProject(owned.id, HOME_BACKEND);
  const defaults = setBindingMock('GetThreadDefaults', async () => ({}));
  const pane = createThreadPane();
  pane.startDraftPlaceholder(owned, 'chat');
  const anchor = document.createElement('button');
  document.body.append(anchor);

  const { component } = render(ProjectPicker, { props: { pane, anchor } });
  component.openPicker();
  await fireEvent.click(await screen.findByRole('menuitem', { name: /Unowned/ }));

  await waitFor(() => expect(getToasts().at(-1)?.message).toContain('computer that owns'));
  expect(pane.thread?.projectId).toBe(owned.id);
  expect(defaults).not.toHaveBeenCalled();
  pane.clear();
  anchor.remove();
});

// An assistant's next thread lives in the assistant's home, outside every
// project: its project does not change, whatever a draft's would.
it("locks an assistant's next thread and leaves another draft open", async () => {
  stageBackend();
  const project = makeProject('project-1', 'Owned');
  addProjectLocal(project);
  noteProject(project.id, HOME_BACKEND);
  const anchor = document.createElement('button');
  document.body.append(anchor);
  const pane = createThreadPane();
  pane.replaceThread({ ...makeThread({ id: 'draft-1', isDraft: true, projectId: project.id }) });
  const draft = render(ProjectPicker, { props: { pane, anchor } });
  expect(draft.component.locked()).toBe(false);
  draft.unmount();

  pane.replaceThread({ ...makeThread({ id: 'next-1', isDraft: true, nextOfAgentId: 'agent-1', projectId: '' }) });
  const next = render(ProjectPicker, { props: { pane, anchor } });
  expect(next.component.locked()).toBe(true);
  pane.clear();
  anchor.remove();
});
