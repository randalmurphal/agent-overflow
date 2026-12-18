import { setBindingMock } from '../mocks/bindings-app';

export function mockPlainCodeHighlighting(): void {
  setBindingMock('HighlightSchemaVersion', async () => 'hv-test');
  setBindingMock('HighlightClassNames', async () => ['none']);
  setBindingMock('HighlightPatch', async () => ({ lines: [] }));
  setBindingMock('HighlightCode', async ({ lang }: { lang: string }) => ({ lang, lines: [], truncated: false }));
}
