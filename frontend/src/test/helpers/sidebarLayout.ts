import { sidebarPresentation, toggleSidebarCollapsed } from '../../lib/stores/sidebarLayout.svelte';

/** Whether the desktop sidebar shows only its rail. */
export function isSidebarRail(): boolean {
  return sidebarPresentation() === 'rail';
}

/** Collapses the sidebar to its rail or expands it, as Mod+B would. */
export function setSidebarRail(rail: boolean): void {
  if (isSidebarRail() !== rail) toggleSidebarCollapsed();
}
