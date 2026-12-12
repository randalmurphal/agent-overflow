import { describe, expect, it } from 'vitest';
import { chatColumnStyle } from './chatColumn';
import { CHAT_WIDTH_PRESET_PX, chatContentWidthPx } from '../../utils/chatWidth';

describe('chatContentWidthPx', () => {
  it.each([
    ['narrow', 0, 740],
    ['standard', 0, 920],
    ['wide', 0, 1200],
    ['full', 0, null],
    ['custom', 1337, 1337],
    ['custom', 99, 480],
    ['custom', 99_999, 2400],
  ] as const)('%s (custom %d) is %s', (mode, custom, expected) => {
    expect(chatContentWidthPx(mode, custom)).toBe(expected);
  });

  it('keeps Standard at the historical 920px column', () => {
    expect(CHAT_WIDTH_PRESET_PX.standard).toBe(920);
  });
});

describe('chatColumnStyle', () => {
  it.each([
    // Standard at 100% reproduces the historical boxes: a 992px row
    // (920px of content inside 40px/32px) and the 1088px composer.
    ['row', 920, false, 'max-width: calc(57.5rem + 72px); padding-left: 40px; padding-right: 32px'],
    ['overlay', 920, false, 'max-width: calc(57.5rem + 72px); padding-left: 40px; padding-right: 32px'],
    ['composer', 920, false, 'max-width: calc(63.5rem + 72px)'],
    // Compact has no rail, so the left gutter matches the right, and the
    // cap holds exactly the content between the two.
    ['row', 920, true, 'max-width: calc(57.5rem + 64px); padding-left: 32px; padding-right: 32px'],
    ['overlay', 740, true, 'max-width: calc(46.25rem + 64px); padding-left: 32px; padding-right: 32px'],
    ['composer', 740, true, 'max-width: calc(52.25rem + 64px)'],
    // Full drops the cap and keeps the gutter.
    ['row', null, false, 'max-width: none; padding-left: 40px; padding-right: 32px'],
    ['overlay', null, false, 'max-width: none; padding-left: 40px; padding-right: 32px'],
    ['composer', null, false, 'max-width: none'],
  ] as const)('%s at %s px (compact %s)', (kind, width, compact, expected) => {
    expect(chatColumnStyle(kind, width, compact)).toBe(expected);
  });

  it('never emits a custom property (WebKit inline style cache)', () => {
    for (const kind of ['row', 'overlay', 'composer'] as const) {
      expect(chatColumnStyle(kind, 1200, false)).not.toContain('--');
    }
  });
});
