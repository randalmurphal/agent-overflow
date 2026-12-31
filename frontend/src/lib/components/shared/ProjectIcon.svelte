<script module lang="ts">
  import FolderOpen from '@lucide/svelte/icons/folder-open';
  import Code from '@lucide/svelte/icons/code';
  import Terminal from '@lucide/svelte/icons/terminal';
  import Globe from '@lucide/svelte/icons/globe';
  import Box from '@lucide/svelte/icons/box';
  import Layers from '@lucide/svelte/icons/layers';
  import Database from '@lucide/svelte/icons/database';
  import Server from '@lucide/svelte/icons/server';
  import Bot from '@lucide/svelte/icons/bot';
  import Rocket from '@lucide/svelte/icons/rocket';
  import Gamepad from '@lucide/svelte/icons/gamepad-2';
  import Book from '@lucide/svelte/icons/book-open';
  import Music from '@lucide/svelte/icons/music';
  import Flask from '@lucide/svelte/icons/flask-conical';
  import Heart from '@lucide/svelte/icons/heart';
  import Star from '@lucide/svelte/icons/star';
  import { colors, type ProjectIcon } from '../../stores/projectIcons.svelte';

  const glyphs = { Folder: FolderOpen, Code, Terminal, Globe, Box, Layers, Database, Server, Bot, Rocket, Gamepad, Book, Music, Flask, Heart, Star };
  export const iconColors: Record<typeof colors[number], string> = {
    Accent: 'text-accent', Red: 'text-error', Yellow: 'text-warning', Green: 'text-success',
    Cyan: 'text-ico-terminal', Blue: 'text-info', Purple: 'text-ico-file', Pink: 'text-ico-speech-bubble',
  };
</script>

<script lang="ts">
  // A project's mark: the icon chosen for it, else a monogram of its name
  // (or `prefix/name` when same-named project twins are disambiguated so twin
  // marks and colours stay distinct). Hashing the name (plus twin prefix)
  // keeps the mark stable when a computer verifies a repository and its key
  // moves.
  import Icon from '../primitives/Icon.svelte';
  import { iconBoxStyle } from '../primitives/iconBox';
  import { fnv1a32 } from '../../utils/fnv1a';
  import { projectMonogram } from '../../utils/projectMonogram';

  interface Props {
    icon: ProjectIcon | null;
    /** The project's own name, which the monogram stands for. */
    name: string;
    /** Disambiguating parent-dir prefix for same-named project twins. */
    prefix?: string;
    size: number;
    /** Give a symbol the monogram's tinted ground, for a mark that stands alone. */
    tile?: boolean;
  }

  let { icon, name, prefix = '', size, tile = false }: Props = $props();
  let monogramKey = $derived(prefix ? `${prefix}/${name}` : name);
</script>

{#if icon === null}
  <svg
    viewBox="0 0 32 32"
    style={iconBoxStyle(size)}
    class="shrink-0 {iconColors[colors[fnv1a32(monogramKey) % colors.length]]}"
    aria-hidden="true"
    data-testid="project-monogram"
  >
    <rect
      x={tile ? 0.5 : 0}
      y={tile ? 0.5 : 0}
      width={tile ? 31 : 32}
      height={tile ? 31 : 32}
      rx="7"
      fill="currentColor"
      fill-opacity="0.22"
      stroke={tile ? 'currentColor' : 'none'}
      stroke-opacity={tile ? 0.28 : undefined}
      vector-effect={tile ? 'non-scaling-stroke' : undefined}
    />
    <text
      x="16"
      y="16"
      dy="0.36em"
      text-anchor="middle"
      font-size={tile ? 12 : 14}
      font-weight={tile ? 650 : 700}
      letter-spacing={tile ? '0.02em' : undefined}
      class="fill-fg opacity-90"
    >{projectMonogram(name, prefix)}</text>
  </svg>
{:else if icon.kind === 'symbol' && tile}
  <span style={iconBoxStyle(size)} class="relative grid shrink-0 place-items-center {iconColors[icon.color]}">
    <span class="absolute inset-0 rounded-[22%] bg-current opacity-[0.22]"></span>
    <span class="pointer-events-none absolute inset-0 rounded-[22%] border border-current opacity-[0.28]"></span>
    <Icon icon={glyphs[icon.symbol]} size={size * 0.5625} class="opacity-100" />
  </span>
{:else if icon.kind === 'symbol'}
  <Icon icon={glyphs[icon.symbol]} {size} class="{iconColors[icon.color]} opacity-100" />
{:else}
  <img src={icon.kind === 'ao' ? '/favicon.svg' : icon.png} alt="" style={iconBoxStyle(size)} class={['shrink-0 object-contain', tile ? 'rounded-[22%]' : '']} draggable="false" />
{/if}
