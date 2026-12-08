// Built-in working-indicator sprite animations. Each is a horizontal
// strip PNG (frames side by side, equal width, 72px tall = 3x the 24px
// CSS render height, so the art stays crisp on HiDPI). The strips are
// static Vite assets, fetched and kept loaded only while animations are
// on and the sprite can show (retain.ts), so users with animations off
// never pay for them.
//
// Frame geometry is baked here rather than measured at runtime; the
// numbers are verified against the committed PNGs by
// workingIndicatorRail.browser.test.ts, which also proves no frame carries
// a piece of its neighbour.
//
// Custom sprites from <configDir>/spinners/ carry the same fields via
// their JSON sidecar (see SPINNERS.md seeded there) and merge with
// these in stores/workingSprites.svelte.ts.

import crtBotTyping from '../../assets/working-sprites/crt-bot-typing.png';
import crtBotCompact from '../../assets/working-sprites/crt-bot-compact.png';
import crtBotCoffee from '../../assets/working-sprites/crt-bot-coffee.png';
import sleekTesseract from '../../assets/working-sprites/sleek-tesseract.png';
import sleekHelix from '../../assets/working-sprites/sleek-helix.png';
import sleekCradle from '../../assets/working-sprites/sleek-cradle.png';
import chefFrog from '../../assets/working-sprites/chef-frog.png';
import serverHamster from '../../assets/working-sprites/server-hamster.png';
import dumpsterRaccoon from '../../assets/working-sprites/dumpster-raccoon.png';
import bongoDevCat from '../../assets/working-sprites/bongo-dev-cat.png';
import rubberDuck from '../../assets/working-sprites/rubber-duck.png';
import roboTwerk from '../../assets/working-sprites/robo-twerk.png';
import happyCat from '../../assets/working-sprites/happy-cat.png';
import nyanCat from '../../assets/working-sprites/nyan-cat.png';
import partyParrot from '../../assets/working-sprites/party-parrot.png';
import partyParrotClassic from '../../assets/working-sprites/party-parrot-classic.png';
import nyanParrot from '../../assets/working-sprites/nyan-parrot.png';

export interface WorkingSpriteSpec {
  id: string;
  /** Human name for the settings pool list. */
  label: string;
  /** Strip image URL (bundled asset or data URL for customs). */
  src: string;
  frames: number;
  /** Per-frame duration in milliseconds. */
  frameMs: number;
  frameWidth: number;
  frameHeight: number;
  /** True for sprites loaded from <configDir>/spinners/. */
  custom: boolean;
}

function sprite(
  id: string,
  label: string,
  src: string,
  frames: number,
  frameMs: number,
  frameWidth: number,
): WorkingSpriteSpec {
  return { id, label, src, frames, frameMs, frameWidth, frameHeight: 72, custom: false };
}

export const BUILTIN_SPRITES: readonly WorkingSpriteSpec[] = [
  sprite('crt-bot-typing', 'CRT Bot · typing', crtBotTyping, 6, 170, 66),
  sprite('crt-bot-compact', 'CRT Bot · compacting', crtBotCompact, 6, 220, 92),
  sprite('crt-bot-coffee', 'CRT Bot · espresso overclock', crtBotCoffee, 6, 190, 82),
  sprite('sleek-tesseract', '4D tesseract', sleekTesseract, 24, 45, 72),
  sprite('sleek-helix', 'Data double-helix', sleekHelix, 20, 50, 116),
  sprite('sleek-cradle', 'Newton’s cradle', sleekCradle, 20, 45, 124),
  sprite('chef-frog', 'Let him cook · chef frog', chefFrog, 6, 150, 82),
  sprite('server-hamster', 'Server-wheel hamster', serverHamster, 6, 115, 88),
  sprite('dumpster-raccoon', 'Dumpster-fire raccoon', dumpsterRaccoon, 6, 140, 84),
  sprite('bongo-dev-cat', 'Bongo dev cat', bongoDevCat, 6, 125, 98),
  sprite('rubber-duck', 'Rubber duck debugger', rubberDuck, 6, 220, 62),
  sprite('robo-twerk', 'Robot · butt wiggle', roboTwerk, 4, 140, 72),
  sprite('happy-cat', 'Happi the dancing cat', happyCat, 72, 30, 60),
  sprite('nyan-cat', 'Nyan cat', nyanCat, 8, 100, 179),
  sprite('party-parrot', 'Party parrot', partyParrot, 10, 40, 96),
  sprite('party-parrot-classic', 'Party parrot · classic green', partyParrotClassic, 10, 50, 96),
  sprite('nyan-parrot', 'Nyan parrot', nyanParrot, 10, 50, 93),
];

/** The compaction slot's built-in default (settings value ""). */
export const DEFAULT_COMPACTION_SPRITE_ID = 'crt-bot-compact';
