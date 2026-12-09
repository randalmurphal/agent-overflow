const KIND_NAMES: Readonly<Record<string, string>> = { jira: 'Jira', linear: 'Linear', tempo: 'Tempo' };

/** "Jira", "Linear" or "Tempo". */
export function trackerKindName(kind: string): string {
  return KIND_NAMES[kind] ?? kind;
}
