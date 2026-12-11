import type { RuntimeMode } from '../../../types/models';
import Eye from '@lucide/svelte/icons/eye';
import Lock from '@lucide/svelte/icons/lock';
import LockOpen from '@lucide/svelte/icons/lock-open';
import PenLine from '@lucide/svelte/icons/pen-line';
import ShieldCheck from '@lucide/svelte/icons/shield-check';

export type OptionsSection = 'mode' | 'access' | 'mcp';

export interface AccessTierMeta {
  mode: RuntimeMode;
  label: string;
  description: string;
  // eslint-disable-next-line @typescript-eslint/no-explicit-any
  icon: any;
}

export const DEFAULT_ACCESS_MODE: RuntimeMode = 'full-access';

// Ordered most- to least-restrictive on mutation, mirroring
// provider.AllRuntimeModes.
export const ACCESS_TIERS: readonly AccessTierMeta[] = [
  {
    mode: 'read-only',
    label: 'Read-only',
    description: 'Deny edits and mutating commands instead of asking.',
    icon: Eye,
  },
  {
    mode: 'approval-required',
    label: 'Supervised',
    description: 'Ask before commands and file changes.',
    icon: Lock,
  },
  {
    mode: 'auto-accept-edits',
    label: 'Auto-accept edits',
    description: 'Auto-approve edits, ask before other actions.',
    icon: PenLine,
  },
  {
    mode: 'auto',
    label: 'Auto',
    description: 'A model reviews each action instead of you. Costs extra tokens, and it can refuse.',
    icon: ShieldCheck,
  },
  {
    mode: DEFAULT_ACCESS_MODE,
    label: 'Full access',
    description: 'Allow commands and edits without prompts.',
    icon: LockOpen,
  },
];

export const DEFAULT_ACCESS_TIER = ACCESS_TIERS.find(
  (t) => t.mode === DEFAULT_ACCESS_MODE,
) as AccessTierMeta;
