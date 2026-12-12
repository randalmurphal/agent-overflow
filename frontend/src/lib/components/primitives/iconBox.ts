// The box of a square icon: `size` px at the default 16px root, written in
// rem so every icon follows Interface scale with the text beside it. One
// `style` string, never a custom property (WebKit inline style cache). The
// `@lucide/svelte` patch emits the same box for direct lucide renders.
export function iconBoxStyle(size: number): string {
  return `width:${size / 16}rem;height:${size / 16}rem`;
}
