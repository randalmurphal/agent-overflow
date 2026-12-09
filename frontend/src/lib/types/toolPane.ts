/** The single-instance tool panes: a layout item with no thread behind it. */
export type ToolPaneKind = 'pulls' | 'workflows' | 'issues';

export function isToolKind(kind: unknown): kind is ToolPaneKind {
  return kind === 'pulls' || kind === 'workflows' || kind === 'issues';
}
