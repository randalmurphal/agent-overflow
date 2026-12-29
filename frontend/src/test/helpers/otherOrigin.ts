// Returns the IPv4 loopback origin served by `otherOriginFixturesPlugin`
// (different port from `location.origin`, same `src/test/fixtures/images/*.svg`
// fixtures), so browser tests never flip `127.0.0.1` to `localhost`.
let originPromise: Promise<string> | null = null;

export function otherOrigin(): Promise<string> {
  originPromise ??= fetch('/__ao-other-origin').then(async (res) => {
    if (!res.ok) throw new Error(`/__ao-other-origin returned ${res.status}`);
    const origin = (await res.text()).trim();
    if (!origin || origin === location.origin) {
      throw new Error(`expected an origin distinct from ${location.origin}, got ${origin}`);
    }
    return origin;
  });
  return originPromise;
}
