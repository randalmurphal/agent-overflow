import { afterEach, expect, it } from 'vitest';
import { render } from '@testing-library/svelte';
import { tick } from 'svelte';
import '../../../app.css';
import { makeItem } from '../../../test/helpers/chat';
import { setCompactLayoutForTest } from '../../stores/layoutMode.svelte';
import TerminalInteractionRow from './TerminalInteractionRow.svelte';
import CommandOutput from './CommandOutput.svelte';

afterEach(() => setCompactLayoutForTest(false));

it('fits the clock below the tool in compact mode and restores the trailing column on desktop', async () => {
  const createdAt = new Date(2026, 5, 10, 22, 45).getTime();
  const item = makeItem({
    kind: 'tool_call', toolName: 'Bash', status: 'completed',
    createdAt, updatedAt: createdAt + 4200,
    meta: JSON.stringify({ input: { command: 'git diff --stat HEAD~1' } }),
  });
  const { container, getByTestId, rerender } = render(CommandOutput, { props: { item } });
  container.style.width = '293px';
  const box = (id: string) => getByTestId('command-output-' + id).getBoundingClientRect();
  await document.fonts.ready;
  const desktop = box('command');
  expect(getByTestId('command-output-duration')).toHaveTextContent('4.2s');
  expect(box('time').left).toBeGreaterThan(box('duration').right);

  setCompactLayoutForTest(true);
  await tick();
  const clock = box('time');
  const toggle = getByTestId('command-output-toggle');
  expect(toggle).toHaveAccessibleName('Toggle Command Output: git diff --stat HEAD~1');
  expect(toggle).toHaveAccessibleDescription(getByTestId('command-output-time').textContent!);
  expect(clock.top).toBeGreaterThanOrEqual(box('toggle-label-slot').bottom);
  expect(clock.left).toBeCloseTo(box('toggle-icon-slot').left, 0);
  expect(clock.right).toBeLessThan(box('command').left);
  expect(box('duration').left).toBeGreaterThan(box('command').right);
  const compact = box('command');
  const height = box('toggle').height;

  await rerender({ item, showTimestamp: false });
  expect(container.querySelector('time')).toBeNull();
  expect(toggle).not.toHaveAccessibleDescription();
  expect(box('command').width).toBe(compact.width);
  expect(box('toggle').height).toBe(height);

  await rerender({ item, showTimestamp: true });
  setCompactLayoutForTest(false);
  await tick();
  expect(box('command').width).toBe(desktop.width);
  expect(box('time').left).toBeGreaterThan(box('duration').right);
});

it('keeps the time separate from a toggle named by its contents', () => {
  setCompactLayoutForTest(true);
  const item = makeItem({ kind: 'terminal_interaction', summary: 'Waited for background terminal' });
  const { getByTestId } = render(TerminalInteractionRow, { props: { item } });
  const toggle = getByTestId('terminal-interaction-row');
  const time = getByTestId('terminal-interaction-time').textContent!;
  expect(toggle).toHaveAccessibleDescription(time);
  expect(toggle).not.toHaveAccessibleName(expect.stringContaining(time));
});
