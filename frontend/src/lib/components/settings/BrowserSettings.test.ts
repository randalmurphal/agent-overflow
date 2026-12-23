import { describe, expect, it, vi } from "vitest";
import { render, fireEvent } from "@testing-library/svelte";
import BrowserSettings from "./BrowserSettings.svelte";
import { loadSettings } from "../../stores/settings.svelte";
import {
  setBindingMock,
  getBindingMock,
} from "../../../test/mocks/bindings-app";
import type { Settings } from "../../types/settings";
import { makeSettings } from "../../../test/helpers/settings";
import { HOME_BACKEND } from "../../transport/backendKey";
import { clearCarriedSessionScopes, setCarriedSessionScopes, setPageGrantsFromBootstrap } from "../../transport/scopes";
import { __resetPasskeyOfferForTest, setPasskeysAvailableFromBootstrap } from "../../transport/passkey";
import { HOST_TIER_REASON } from "./settingsComputer";

const BASE_SETTINGS: Settings = makeSettings();

async function seed(overrides: Partial<Settings> = {}): Promise<Settings> {
  const merged: Settings = { ...BASE_SETTINGS, ...overrides };
  setBindingMock("GetSettings", async () => merged);
  setBindingMock("UpdateSettings", async (patch: unknown) => {
    const p = (patch as Record<string, unknown>) ?? {};
    return { ...merged, ...p };
  });
  // The section's only other binding, and only on the destructive button.
  // Mocked anyway so a stray call fails as an assertion rather than as a
  // transport error from a component test.
  setBindingMock("ClearBrowserSiteData", async () => undefined);
  await loadSettings();
  return merged;
}

// The Chromium path is the one browser setting with no effect on this
// machine: it names the browser a SERVE host launches, which is why the
// field is a plain path input rather than a toggle, and why an empty value
// has to stay meaningful (search PATH) instead of being an error.
describe("<BrowserSettings> — Chromium path", () => {
  it.each([
    ["shows the saved path, and the PATH hint when there is none", ""],
    ["renders the configured path", "/opt/chromium/chrome"],
  ])("%s", async (_name, saved) => {
    await seed({ browserChromiumPath: saved });
    const { findByTestId } = render(BrowserSettings);

    const input = (await findByTestId(
      "settings-browser-chromium-path",
    )) as HTMLInputElement;
    expect(input.value).toBe(saved);
    expect(input.placeholder).toBe("Found on PATH when empty");
  });

  // Clearing the field is how an operator goes back to searching PATH, so
  // the empty string has to reach the backend as a value rather than being
  // dropped as falsy.
  it.each([
    ["the path on change", "", "/usr/bin/chromium-browser"],
    ["an emptied path", "/opt/chromium/chrome", ""],
  ])("saves %s", async (_name, saved, entered) => {
    await seed({ browserChromiumPath: saved });
    const { findByTestId } = render(BrowserSettings);

    const input = await findByTestId("settings-browser-chromium-path");
    await fireEvent.change(input, { target: { value: entered } });

    expect(getBindingMock("UpdateSettings")!.mock.calls.at(-1)![0]).toEqual({
      browserChromiumPath: entered,
    });
  });
});

// Every browser* key is host tier (internal/settings/tier.go): a networked
// page writes one with the computer's terminal or a passkey. With neither, the
// backend refuses it, so the controls show inert with the reason.
describe("<BrowserSettings> — off the host without a passkey", () => {
  it("saves from a device with the computer's terminal", async () => {
    await seed({ browserEnabled: true });
    setPageGrantsFromBootstrap(true);
    setCarriedSessionScopes(HOME_BACKEND, ["settings:read", "settings:write", "terminal:operate"]);
    try {
      const { findByRole } = render(BrowserSettings);
      const toggle = (await findByRole("switch", { name: "Toggle Outside Workspace Browser Files" })) as HTMLButtonElement;
      expect(toggle.disabled).toBe(false);
      await fireEvent.click(toggle);
      expect(getBindingMock("UpdateSettings")!.mock.calls.at(-1)![0]).toEqual({ browserAllowOutsideWorkspace: true });
    } finally {
      clearCarriedSessionScopes(HOME_BACKEND);
      setPageGrantsFromBootstrap(false);
    }
  });

  it.each([
    ["live for a settings writer", ["settings:read", "settings:write"], false],
    ["inert for a view-only device", ["settings:read"], true],
  ] as const)("with a passkey, the toggles are %s", async (_name, scopes, inert) => {
    await seed({ browserEnabled: true });
    setPageGrantsFromBootstrap(true);
    setCarriedSessionScopes(HOME_BACKEND, [...scopes]);
    vi.stubGlobal("PublicKeyCredential", class {});
    vi.stubGlobal("navigator", Object.create(navigator, { credentials: { value: { get: vi.fn(), create: vi.fn() } } }));
    setPasskeysAvailableFromBootstrap(true, HOME_BACKEND);
    try {
      const { findByRole } = render(BrowserSettings);
      const toggle = (await findByRole("switch", { name: "Toggle Outside Workspace Browser Files" })) as HTMLButtonElement;
      expect(toggle.disabled).toBe(inert);
    } finally {
      vi.unstubAllGlobals();
      __resetPasskeyOfferForTest();
      clearCarriedSessionScopes(HOME_BACKEND);
      setPageGrantsFromBootstrap(false);
    }
  });

  it("renders the toggles and the path input inert, saying why", async () => {
    await seed({ browserEnabled: true });
    setPageGrantsFromBootstrap(true);
    setCarriedSessionScopes(HOME_BACKEND, ["settings:read", "settings:write"]);
    try {
      const { findByTestId, getAllByRole } = render(BrowserSettings);
      const input = (await findByTestId("settings-browser-chromium-path")) as HTMLInputElement;
      expect(input.disabled).toBe(true);
      expect(input.title).toBe(HOST_TIER_REASON);
      const switches = getAllByRole("switch") as HTMLButtonElement[];
      expect(switches.length).toBeGreaterThan(0);
      for (const toggle of switches) {
        expect(toggle.disabled).toBe(true);
        expect(toggle.title).toBe(HOST_TIER_REASON);
      }
      await fireEvent.click(switches[0]);
      expect(getBindingMock("UpdateSettings")?.mock.calls ?? []).toHaveLength(0);
    } finally {
      clearCarriedSessionScopes(HOME_BACKEND);
      setPageGrantsFromBootstrap(false);
    }
  });
});

// A computer whose boot found no browser offers the refresh; once a refresh
// finds one, only the outcome stays, without the "no browser" warning.
describe("<BrowserSettings> — refreshing installed tools", () => {
  it("drops the no-browser warning once a refresh finds the browser", async () => {
    await seed();
    setBindingMock("RefreshInstalledTools", async () => ({
      pathRefreshed: true, pathChanged: false, addedPathEntries: 0, providers: [], browserAvailable: true, browserRetried: true,
    }));
    const view = render(BrowserSettings);
    const row = view.getByTestId("settings-browser-refresh-tools");
    expect(row.textContent).toContain("has no browser for agents yet");
    await fireEvent.click(view.getByRole("button", { name: "Refresh installed tools" }));
    await view.findByText(/Browser tools are now available\./);
    expect(view.getByTestId("settings-browser-refresh-tools").textContent).not.toContain("has no browser for agents yet");
    expect(view.queryByRole("button", { name: "Refresh installed tools" })).toBeNull();
  });
});
