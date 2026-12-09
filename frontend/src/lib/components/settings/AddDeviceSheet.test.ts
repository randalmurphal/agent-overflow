import { afterEach, expect, it, vi } from 'vitest';
import { cleanup, fireEvent, render, within } from '@testing-library/svelte';
import AddDeviceSheet from './AddDeviceSheet.svelte';

afterEach(() => { cleanup(); });

const NAMES = [/^Phone or tablet/, /^Another computer/, /^Server over SSH/, /^Manual or headless/];

it('offers each flow its page can run, and only those', () => {
  const all = render(AddDeviceSheet, { open: true, onClose: () => {}, onPhone: () => {}, onComputer: () => {}, onSSH: () => {}, onManual: () => {} });
  const sheet = within(all.getByTestId('add-device-sheet'));
  for (const name of NAMES) expect(sheet.getByRole('button', { name })).toBeInTheDocument();
  all.unmount();

  const some = render(AddDeviceSheet, { open: true, onClose: () => {}, onComputer: () => {}, onManual: () => {} });
  const shown = within(some.getByTestId('add-device-sheet'));
  expect(shown.queryByRole('button', { name: NAMES[0] })).toBeNull();
  expect(shown.queryByRole('button', { name: NAMES[2] })).toBeNull();
  expect(shown.getAllByRole('button')).toHaveLength(2);
});

it('closes before it runs the chosen flow', async () => {
  const order: string[] = [];
  const onClose = vi.fn(() => order.push('close'));
  const onSSH = vi.fn(() => order.push('ssh'));
  const view = render(AddDeviceSheet, { open: true, onClose, onPhone: () => order.push('phone'), onSSH });
  await fireEvent.click(view.getByRole('button', { name: NAMES[2] }));
  expect(order).toEqual(['close', 'ssh']);
});

it('renders nothing while closed', () => {
  const view = render(AddDeviceSheet, { open: false, onClose: () => {}, onPhone: () => {} });
  expect(view.queryByTestId('add-device-sheet')).toBeNull();
});
