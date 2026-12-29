// Which files each Playwright project of the gate runs. playwright.config.ts
// builds its projects from these, and the wait scan (scripts/check-waits.ts)
// reads the same rules, so the files the scan checks are the files the
// runner runs. Plain data: the scan loads it without loading Playwright.
//
// Compact is a layout mode of the one app (frontend/AGENTS.md § Compact),
// so it is a second PROJECT over the same harness, not a second suite: the
// `compact-*` specs are phone-only. The send spec covers both tap and
// Enter. Playwright matches these patterns against the absolute path,
// so they anchor on the file name: a checkout whose directory names contain
// `compact-` must not move every spec into the compact project.

export const TEST_DIR = './tests';

/**
 * Operator-run investigation drivers (`*.manual.spec.ts`) are never part of
 * the gate: they need locally generated, gitignored fixtures and they leave
 * deliberately extreme state behind. `playwright.manual.config.ts` runs one.
 */
export const MANUAL_SPEC = /.*\.manual\.spec\.ts$/;

export interface ProjectFileRules {
  testMatch?: RegExp | RegExp[];
  testIgnore?: RegExp | RegExp[];
}

const MISSING_TERMINAL = /[\\/]stop-missing-terminal\.spec\.ts$/;
const SEND_CONFIRMATION = /[\\/]send-confirmation\.spec\.ts$/;

export const PROJECT_FILES = {
  desktop: { testIgnore: [MANUAL_SPEC, /[\\/]compact-[^\\/]*\.spec\.ts$/] },
  compact: { testMatch: [/[\\/]compact-[^\\/]*\.spec\.ts$/, SEND_CONFIRMATION, MISSING_TERMINAL] },
  // The stalled-page capture spec runs its WebKit case here, the one
  // project whose hosts provide WebKit. Shared specs exercise the phone
  // layout and touch input here.
  'mobile-webkit': {
    testMatch: [
      /[\\/]compact-browser-lock\.spec\.ts$/,
      /[\\/]compact-file-preview\.spec\.ts$/,
      /[\\/]compact-activity-rail\.spec\.ts$/,
      /[\\/]compact-composer\.spec\.ts$/,
      /[\\/]compact-paired-restart-recovery\.spec\.ts$/,
      /[\\/]compact-posts-run\.spec\.ts$/,
      /[\\/]compact-tool-clocks\.spec\.ts$/,
      /[\\/]compact-pan-x-fade\.spec\.ts$/,
      /[\\/]compact-pin-motion\.spec\.ts$/,
      /[\\/]compact-protocol-mismatch\.spec\.ts$/,
      /[\\/]compact-reader-stop-scroll\.spec\.ts$/,
      /[\\/]compact-send-next-draft\.spec\.ts$/,
      /[\\/]chat-width\.spec\.ts$/,
      /[\\/]interface-scale\.spec\.ts$/,
      /[\\/]mac-window-chrome\.spec\.ts$/,
      /[\\/]scroll-dpr\.spec\.ts$/,
      /[\\/]timeline-reading-position\.spec\.ts$/,
      /[\\/]timeline-wheel\.spec\.ts$/,
      SEND_CONFIRMATION,
      MISSING_TERMINAL,
      /[\\/]stalled-page-capture\.spec\.ts$/,
    ],
  },
} satisfies Record<string, ProjectFileRules>;
