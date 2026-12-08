// What the fixture files of scripts/check-browser-files.mjs share across
// the files of their page, which evaluates this module once.

export const fixtureState = {
  evaluations: 0,
  /** Calls of the leaving file's window listener, interval and frame loop. */
  windowHits: 0,
  intervalTicks: 0,
  frames: 0,
  /** The page's size before the leaving file changed it. */
  viewport: { width: 0, height: 0 },
  fonts: null as Promise<void> | null,
  /** A mask the leaving file registered with the page's sprite. */
  mask: '',
};

fixtureState.evaluations++;
