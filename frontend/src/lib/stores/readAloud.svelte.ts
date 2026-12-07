// Read-aloud: one reply at a time across the app, spoken by this device's
// voice (`native/speech.ts`) or by an OpenAI voice the reply's computer
// makes (`native/clipSpeech.ts`, `readAloudSource.svelte.ts`).
//
// A reply is read in sections (`utils/speakableText.ts`). An OpenAI voice
// reads one section per clip; a device voice reads each section's
// sentences, and a table maps its sentence back to the section. Pausing an
// OpenAI voice holds its clip, so resuming continues mid-sentence; a
// device voice can only stop, so pausing remembers the sentence it was in
// and resuming starts that sentence again. Previous, next and "read from
// here" move by section, through the playback when it can skip and by
// speaking again from the section's first piece when it cannot; back moves
// READ_ALOUD_BACK_SECONDS when the voice can seek, otherwise to the
// sentence's start. Reading another reply stops this one and forgets its
// place. Finishing a reply returns it to the start.
//
// Each reading chooses its voice when it starts, and resume and restart
// keep that choice: a saved (or overriding) `openai:` voice when the
// reading's computer offers it, otherwise this device's voice, otherwise
// the computer's OpenAI voice on a device that has none. A reply's
// computer is the one its thread verifiably runs on; a reading through
// OpenAI stops when that stops being the computer it reads through.

import { untrack } from 'svelte';
import { speechEngine, type SpeechEngine, type SpeechPlayback, type SpeechVoice } from '../native/speech';
import { clipSpeechEngine } from '../native/clipSpeech';
import { speakableSections, type SpeakableSection } from '../utils/speakableText';
import type { BackendKey } from '../transport/backendKey';
import { verifiedThreadMachine } from './attachedBackends.svelte';
import { readAloudPreferences } from './readAloudPreferences.svelte';
import { isReadAloudSwitchedOff, readAloudClipFetcher, readAloudSourceVoices, refreshReadAloudSource } from './readAloudSource.svelte';
import { addErrorToast } from './toast.svelte';
import { errString } from '../utils/errors';
import { reportFrontendDiagnostic } from '../utils/frontendErrorCapture';
import type { Lifetime } from '../utils/lifetime';
import { createStore } from '../utils/store.svelte';

export type ReadAloudPhase = 'idle' | 'playing' | 'paused';

/** How one reading speaks: this device's voice, or an OpenAI voice of the
 * computer it belongs to. */
export type ReadAloudRoute =
  | { kind: 'device'; voiceId: string }
  | { kind: 'openai'; backend: BackendKey; voice: string };

/** What a reading's text belongs to: a reply's thread, read through the
 * computer it verifiably runs on, or a computer named outright (Settings >
 * Voice). */
export type ReadAloudOwner = { thread: string } | { computer: BackendKey };

function ownerMachine(owner: ReadAloudOwner): BackendKey | null {
  return 'thread' in owner ? verifiedThreadMachine(owner.thread) : owner.computer;
}

/** The saved voice id prefix of an OpenAI voice. */
export const OPENAI_VOICE_PREFIX = 'openai:';

export function openAIVoiceId(voice: string): string {
  return `${OPENAI_VOICE_PREFIX}${voice}`;
}

/** The OpenAI voice a saved voice id names, or null for a device voice. */
export function openAIVoiceOf(voiceId: string): string | null {
  return voiceId.startsWith(OPENAI_VOICE_PREFIX) ? voiceId.slice(OPENAI_VOICE_PREFIX.length) : null;
}

/** Seconds `readAloudBack` moves back when the voice can seek. */
export const READ_ALOUD_BACK_SECONDS = 10;

const store = createStore();

const player = store.state<{
  key: string | null;
  phase: ReadAloudPhase;
  // The piece sounding or about to sound: a section for an OpenAI route, a
  // sentence for a device route.
  index: number;
  // True from a start or a jump through OpenAI until its piece sounds.
  waiting: boolean;
  route: ReadAloudRoute | null;
  owner: ReadAloudOwner | null;
}>(() => ({ key: null, phase: 'idle', index: 0, waiting: false, route: null, owner: null }));
// Replaced whole on each enumeration, so a reader sees the engine's own list.
const voices = store.raw<readonly SpeechVoice[]>(() => []);

// The reading's pieces and how they map to its sections. Replaced whole
// with every reading, so readers of it track the change.
interface Layout {
  pieces: string[];
  /** The section of each piece. */
  sectionOf: number[];
  /** The first piece of each section. */
  firstPiece: number[];
  blocks: readonly { first: number; last: number }[];
}
const EMPTY_LAYOUT: Layout = { pieces: [], sectionOf: [], firstPiece: [], blocks: [] };
const layout = store.raw<Layout>(() => EMPTY_LAYOUT);

const engine = store.value<SpeechEngine | null>(() => null);
// The voice of the reading in progress, kept while paused when it holds
// its place (it offers pause and resume).
const playback = store.value<SpeechPlayback | null>(() => null);
// The voice watch in progress, a child of the store's lifetime, so a reset
// ends it as its disposer does.
const watch = store.value<Lifetime | null>(() => null);

const clipEngineFor = (backend: BackendKey): SpeechEngine => clipSpeechEngine({
  voices: () => readAloudSourceVoices(backend).map((voice) => ({ id: voice.id, name: voice.name, lang: '', isDefault: false })),
  fetchClip: readAloudClipFetcher(backend),
});
const openAIEngineFor = store.value<(backend: BackendKey) => SpeechEngine>(() => clipEngineFor);

// A playback that no watch holds (an OpenAI reading) stops at reset too.
store.onReset(stopVoice);

/**
 * Start listening for this device's voices and tracking playback availability.
 * Returns a disposer that unsubscribes, stops active playback, and tears down
 * the availability effect root. Idempotent while active.
 */
export function watchReadAloudVoices(source: SpeechEngine | null = speechEngine()): () => void {
  if (watch.current) return () => {};
  const life = store.lifetime.child();
  watch.current = life;
  engine.current = source;
  // Added first, so it runs last: after the listener and the effect are gone.
  life.add(() => {
    watch.current = null;
    stopReadAloud();
    engine.current = null;
    voices.current = [];
  });

  // Turning read-aloud off, the device losing its voices, or an OpenAI
  // reading's computer no longer offering its voice or no longer owning its
  // text stops a reading in progress and forgets its place. Installed even
  // when this device has no local speech engine so remote OpenAI readings
  // still stop when disabled or detached.
  life.add($effect.root(() => {
    $effect(() => {
      const route = player.current.route;
      const owner = player.current.owner;
      if (route && owner && !servable(route, owner)) untrack(stopReadAloud);
    });
  }));

  if (source) {
    const refresh = (): void => {
      void source.voices().then(
        (list) => {
          if (life.disposed) return;
          voices.current = list;
        },
        (err) => {
          if (life.disposed) return;
          reportFrontendDiagnostic('readAloud: failed to enumerate device voices', errString(err));
        },
      );
    };
    life.add(source.onVoicesChanged(refresh));
    refresh();
  }

  return life.dispose;
}

/** This device's voices; empty until known, and on a device with none. */
export function readAloudVoices(): readonly SpeechVoice[] {
  return voices.current;
}

function offersOpenAIVoice(backend: BackendKey, voice: string): boolean {
  return readAloudSourceVoices(backend).some((v) => v.id === voice);
}

/** Whether replies of `backend` (null: no computer) offer read-aloud here:
 * it is on, and the device has a voice or that computer offers OpenAI
 * voices. */
export function readAloudAvailable(backend: BackendKey | null): boolean {
  if (!readAloudPreferences().enabled) return false;
  return voices.current.length > 0 || (backend !== null && readAloudSourceVoices(backend).length > 0);
}

/** How a reading of `backend`'s text in `voiceId` would speak now, or null
 * when nothing can read it. */
export function readAloudRoute(backend: BackendKey | null, voiceId: string): ReadAloudRoute | null {
  if (!readAloudPreferences().enabled) return null;
  const wanted = openAIVoiceOf(voiceId);
  if (backend !== null && wanted !== null && offersOpenAIVoice(backend, wanted)) {
    return { kind: 'openai', backend, voice: wanted };
  }
  if (engine.current && voices.current.length > 0) return { kind: 'device', voiceId: wanted === null ? voiceId : '' };
  const offered = backend === null ? [] : readAloudSourceVoices(backend);
  if (backend !== null && offered.length > 0) return { kind: 'openai', backend, voice: offered[0].id };
  return null;
}

// Whether a reading can go on: a device route while the device has a
// voice, an OpenAI route while its computer offers the voice and the text
// still belongs to that computer.
function servable(route: ReadAloudRoute, owner: ReadAloudOwner): boolean {
  if (!readAloudPreferences().enabled) return false;
  if (route.kind === 'device') return engine.current !== null && voices.current.length > 0;
  return offersOpenAIVoice(route.backend, route.voice) && ownerMachine(owner) === route.backend;
}

/** The reading key of a reply. Item ids are thread-local, so the thread
 * is part of it. */
export function replyReadingKey(threadId: string, itemId: string): string {
  return `reply:${threadId}:${itemId}`;
}

/** `key`'s phase: idle unless it is the reply being read. */
export function readAloudPhase(key: string): ReadAloudPhase {
  return player.current.key === key ? player.current.phase : 'idle';
}

/** Whether `key` is playing but the piece it started or jumped to has not
 * sounded yet. */
export function readAloudWaiting(key: string): boolean {
  return player.current.key === key && player.current.phase === 'playing' && player.current.waiting;
}

/** The key being read or paused, or null. */
export function readAloudKey(): string | null {
  return player.current.key;
}

/** Where `key`'s reading is: the section sounding or about to sound, and
 * how many there are. Null unless `key` is the reply being read or paused. */
export function readAloudPosition(key: string): { section: number; sections: number } | null {
  if (player.current.key !== key || player.current.phase === 'idle') return null;
  return { section: currentSection(), sections: layout.current.blocks.length };
}

/** The top-level blocks each section of `key`'s reading covers, in order,
 * as indexes into `renderedBlocks`; empty unless `key` is the reply being
 * read or paused. */
export function readAloudSectionBlocks(key: string): readonly { first: number; last: number }[] {
  return player.current.key === key && player.current.phase !== 'idle' ? layout.current.blocks : EMPTY_LAYOUT.blocks;
}

/** Read `markdown` aloud as `key` from its first section, stopping
 * whatever is being read. `owner` is what the text belongs to; `voiceId`
 * overrides the saved voice for this reading only. */
export function readAloud(key: string, markdown: string, owner: ReadAloudOwner, voiceId?: string): void {
  const route = readAloudRoute(ownerMachine(owner), voiceId ?? readAloudPreferences().voiceId);
  if (!route) return;
  stopVoice();
  const sections = speakableSections(markdown);
  if (sections.length === 0) {
    reset();
    return;
  }
  layout.current = layoutOf(sections, route);
  player.current.key = key;
  player.current.route = route;
  player.current.owner = owner;
  speakFrom(0);
}

function layoutOf(sections: SpeakableSection[], route: ReadAloudRoute): Layout {
  const blocks = sections.map((section) => ({ first: section.firstBlock, last: section.lastBlock }));
  if (route.kind === 'openai') {
    const identity = sections.map((_, i) => i);
    return { pieces: sections.map((section) => section.text), sectionOf: identity, firstPiece: identity, blocks };
  }
  const pieces: string[] = [];
  const sectionOf: number[] = [];
  const firstPiece: number[] = [];
  sections.forEach((section, at) => {
    firstPiece.push(pieces.length);
    for (const sentence of section.sentences) {
      pieces.push(sentence);
      sectionOf.push(at);
    }
  });
  return { pieces, sectionOf, firstPiece, blocks };
}

/** Pause the voice. One that can hold its place holds it mid-sentence;
 * otherwise it stops and the place is the start of its sentence. */
export function pauseReadAloud(): void {
  if (player.current.phase !== 'playing') return;
  if (playback.current?.pause && playback.current.resume) {
    playback.current.pause();
    player.current.phase = 'paused';
    return;
  }
  stopVoice();
  player.current.phase = 'paused';
  player.current.waiting = false;
}

/** Read on from where it paused: mid-sentence when the voice held its
 * place, otherwise from the start of the sentence. */
export function resumeReadAloud(): void {
  if (!resumable()) return;
  if (playback.current?.resume) {
    player.current.phase = 'playing';
    playback.current.resume();
    return;
  }
  speakFrom(player.current.index);
}

/** Read the paused reply again from its first section. */
export function restartReadAloud(): void {
  if (!resumable()) return;
  jumpTo(0);
}

/** Read on from the start of `section` (0-based) of the reply being read
 * or paused, and play. Does nothing when nothing is being read or
 * `section` is out of range. */
export function readAloudFromSection(section: number): void {
  if (!movable() || !Number.isInteger(section) || section < 0 || section >= layout.current.firstPiece.length) return;
  jumpTo(layout.current.firstPiece[section]);
}

/** The section before the current one; in the first section, its start. */
export function readAloudPreviousSection(): void {
  if (!movable()) return;
  readAloudFromSection(Math.max(0, currentSection() - 1));
}

/** The section after the current one; nothing in the last. */
export function readAloudNextSection(): void {
  if (!movable()) return;
  readAloudFromSection(currentSection() + 1);
}

/** What `readAloudBack` does for the reading in progress: 'seconds' when
 * the voice can move back READ_ALOUD_BACK_SECONDS within the section,
 * 'sentence' when it can only start the sentence again, null when nothing
 * is being read. */
export function readAloudBackStep(): 'seconds' | 'sentence' | null {
  if (player.current.phase === 'idle') return null;
  return playback.current?.seekBack ? 'seconds' : 'sentence';
}

/** Move back: READ_ALOUD_BACK_SECONDS within the section, or to the start
 * of the sentence. While paused, a voice that holds its place moves it and
 * stays paused; a paused device voice is already at its sentence's start,
 * so nothing changes. */
export function readAloudBack(): void {
  if (!movable()) return;
  if (playback.current?.seekBack) {
    playback.current.seekBack(READ_ALOUD_BACK_SECONDS);
    return;
  }
  if (player.current.phase === 'playing') {
    stopVoice();
    speakFrom(player.current.index);
  }
}

function currentSection(): number {
  return layout.current.sectionOf[player.current.index] ?? 0;
}

// Play from `piece` and end in 'playing': through the playback when it can
// skip, otherwise by speaking again from there. Called from a click or a
// key, so a new clip playback starts inside the gesture.
function jumpTo(piece: number): void {
  if (playback.current?.skipTo) {
    player.current.index = piece;
    player.current.phase = 'playing';
    player.current.waiting = player.current.route?.kind === 'openai';
    playback.current.skipTo(piece);
    return;
  }
  stopVoice();
  speakFrom(piece);
}

// Whether the reading in progress can be moved or resumed: something is
// being read or paused and its route can still serve it.
function movable(): boolean {
  return player.current.phase !== 'idle' && player.current.route !== null && player.current.owner !== null && servable(player.current.route, player.current.owner);
}

function resumable(): boolean {
  return player.current.phase === 'paused' && movable();
}

/** Stop and forget the place. */
export function stopReadAloud(): void {
  stopVoice();
  reset();
}

/** The chord: pause what is playing or resume what is paused. False when
 * nothing is being read. */
export function toggleReadAloud(): boolean {
  if (player.current.phase === 'playing') pauseReadAloud();
  else if (player.current.phase === 'paused') resumeReadAloud();
  else return false;
  return true;
}

function speakFrom(index: number): void {
  const route = player.current.route;
  const speaker = route?.kind === 'openai' ? openAIEngineFor.current(route.backend) : engine.current;
  if (!route || !speaker) return;
  const prefs = readAloudPreferences();
  player.current.index = index;
  player.current.phase = 'playing';
  player.current.waiting = route.kind === 'openai';
  const voiceId = route.kind === 'openai' ? route.voice : route.voiceId;
  // An engine may report the first piece before `speak` returns.
  let current: SpeechPlayback | null = null;
  current = speaker.speak(layout.current.pieces, index, { voiceId, rate: prefs.rate, volume: prefs.volume }, (at) => {
    if (current !== null && playback.current !== current) return;
    player.current.index = at;
    player.current.waiting = false;
  });
  playback.current = current;
  current.done.then(
    () => {
      // Stopping drops the handle before it stops the voice, so a current
      // playback that ends, paused or not, finished or stopped from
      // outside (another page cancelling speech), is over.
      if (playback.current !== current) return;
      playback.current = null;
      reset();
    },
    (err: unknown) => {
      if (playback.current !== current) return;
      playback.current = null;
      reset();
      if (route.kind === 'device') addErrorToast('Read aloud stopped: this device’s voice failed.', err);
      // The computer's switch went off or was written there on purpose: the
      // reading stops quietly and the picker and controls catch up.
      else if (isReadAloudSwitchedOff(err)) void refreshReadAloudSource(route.backend);
      else addErrorToast(`Read aloud stopped: ${errString(err)}`, err);
    },
  );
}

function stopVoice(): void {
  const current = playback.current;
  playback.current = null;
  current?.stop();
}

function reset(): void {
  player.current.key = null;
  player.current.phase = 'idle';
  player.current.index = 0;
  player.current.waiting = false;
  player.current.route = null;
  player.current.owner = null;
  layout.current = EMPTY_LAYOUT;
}

/** Read OpenAI voices through `factory`'s engine. Tests only. */
export function useOpenAIEngineForTest(factory: (backend: BackendKey) => SpeechEngine): void {
  openAIEngineFor.current = factory;
}
