/** A test advances time explicitly. Each delivery runs one frame. */
export class FrameClock<Stamp extends number | undefined> {
  private current = 0;
  private nextHandle = 1;
  private readonly pending = new Map<number, (timestamp: Stamp) => void>();

  now(): number { return this.current; }
  advance(ms: number): void { this.current += ms; }

  schedule(callback: (timestamp: Stamp) => void): number {
    const handle = this.nextHandle++;
    this.pending.set(handle, callback);
    return handle;
  }

  cancel(handle: number): void { this.pending.delete(handle); }
  pendingCount(): number { return this.pending.size; }
  clearPending(): void { this.pending.clear(); }

  tickAt(wallNow: number, frameTimestamp: Stamp): void {
    this.current = wallNow;
    // An earlier callback can cancel a later one. Newly scheduled work
    // belongs to the next frame, including a cancelled row's replacement.
    const nextFrame = this.nextHandle;
    for (const [handle, callback] of this.pending) {
      if (handle >= nextFrame) break;
      this.pending.delete(handle);
      callback(frameTimestamp);
    }
  }
}
