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
  import type { colors, ProjectIcon } from '../../stores/projectIcons.svelte';

  const glyphs = { Code, Terminal, Globe, Box, Layers, Database, Server, Bot, Rocket, Gamepad, Book, Music, Flask, Heart, Star };
  export const iconColors: Record<typeof colors[number], string> = {
    Accent: 'text-accent', Red: 'text-error', Yellow: 'text-warning', Green: 'text-success',
    Cyan: 'text-ico-terminal', Blue: 'text-info', Purple: 'text-ico-file', Pink: 'text-ico-speech-bubble',
  };
</script>

<script lang="ts">
  import Icon from '../primitives/Icon.svelte';
  let { icon, size }: { icon: ProjectIcon | null; size: number } = $props();
</script>

{#if icon === null}
  <Icon icon={FolderOpen} {size} class="text-accent/80 opacity-100" />
{:else if icon.kind === 'symbol'}
  <Icon icon={glyphs[icon.symbol]} {size} class="{iconColors[icon.color]} opacity-100" />
{:else}
  <img src={icon.kind === 'ao' ? '/favicon.svg' : icon.png} alt="" width={size} height={size} class="shrink-0 object-contain" draggable="false" />
{/if}
