import { setBindingMock } from '../mocks/bindings-app';

/** Render code and patches as plain text without exercising permission failures. */
export function mockPlainCodeHighlighting(): void {
  setBindingMock('HighlightSchemaVersion', async () => 'hv-test');
  setBindingMock('HighlightClassNames', async () => ['none']);
  setBindingMock('HighlightPatch', async () => ({ lines: [] }));
  setBindingMock('HighlightPatchWithContext', async () => ({ lines: [] }));
  setBindingMock('HighlightCode', async ({ lang }: { lang: string }) => ({ lang, lines: [], truncated: false }));
}
