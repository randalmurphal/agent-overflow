import type { Attachment } from './attachment';
import type { SourceProposedPlan } from './models';

export interface TerminalChip {
  id: string;
  label: string;
  preview: string;
  content: string;
  createdAt: number;
}

export interface Draft {
  unconfirmedSend?: boolean;
  threadId: string;
  content: string;
  attachmentIds: string[];
  terminalChips: TerminalChip[];
  sourceProposedPlan?: SourceProposedPlan | null;
  updatedAt: number;
}

export type DraftSnapshot = Omit<Draft, 'threadId' | 'updatedAt' | 'unconfirmedSend'>;

/** A composer's draft as the draft store keeps and persists it. */
export interface ComposerDraftSnapshot {
  content: string;
  attachments: Attachment[];
  terminalChips: TerminalChip[];
  sourceProposedPlan: SourceProposedPlan | null;
}
