import { beforeEach, describe, expect, it, vi } from "vitest";
import { fireEvent, render, waitFor } from "@testing-library/svelte";

import EffortMenu from "./EffortMenu.svelte";
import type { Thread } from "../../../types/models";
import type { ModelCatalog, ModelInfo } from "../../../types/settings";
import type { ProviderID } from "../../../types/providers";
import {
  getBindingMock,
  setBindingMock,
} from '../../../../test/mocks/bindings-app';
import {
  ensureProviderModels,
  invalidateProviderModels,
  resetProviderModelsForTest,
} from "../../../stores/providerModels.svelte";
import {
  buildPane as buildRegisteredPane,
  makeThread as makeBaseThread,
} from "../../../../test/helpers/chat";
import { modelCatalog } from "../../../../test/helpers/modelCatalog";
import {
  applyFastModeState,
} from '../../../stores/fastModeState.svelte';

function makeFixtureThread(overrides: Partial<Thread> = {}): Thread {
  return makeBaseThread({
    workspacePath: "/tmp",
    projectPath: "/tmp",
    reasoningEffort: "high",
    fastMode: false,
    contextWindow: 1000000,
    ...overrides,
  });
}

async function buildPane(thread: Thread) {
  return buildRegisteredPane(thread);
}

function triggerText(getByTestId: (id: string) => HTMLElement): string {
  return (getByTestId("composer-effort-trigger").textContent ?? "")
    .replace(/\s+/g, " ")
    .trim();
}

describe("<EffortMenu>", () => {
  beforeEach(() => {
    setBindingMock("GetModelsForProvider", async () => modelCatalog([], "shipped"));
  });

  // The fast-mode toggle records what the thread ASKED for. When the
  // provider reports it is not actually serving fast mode, the menu must
  // say so instead of showing an unqualified "Fast".
  describe("provider fast-mode contradiction", () => {
    async function buildFastClaudePane() {
      setBindingMock("GetModelsForProvider", async () => modelCatalog([
        {
          slug: "claude-opus-4-6",
          name: "Claude Opus 4.6",
          provider: "claude",
          capabilities: ["fast_mode"],
          contextWindows: [{ tokens: 200000, label: "200k", tier: "standard" }],
          reasoningEfforts: [{ slug: "high", label: "High", default: true }],
        },
      ]));
      await ensureProviderModels("claude");
      return buildPane(
        makeFixtureThread({
          provider: "claude",
          model: "claude-opus-4-6",
          contextWindow: 200000,
          fastMode: true,
        }),
      );
    }

    it("marks the label and explains the reason when the wire says off", async () => {
      const pane = await buildFastClaudePane();
      applyFastModeState({
        threadId: pane.threadId!,
        state: "off",
        disabledReason: "sdk_opt_in_required",
      });
      const { getByTestId, findByRole } = render(EffortMenu, { props: { pane } });

      expect(triggerText(getByTestId)).toBe("High · Fast (off)");
      expect(getByTestId("composer-effort-trigger").getAttribute("title")).toContain(
        "the session did not opt in",
      );

      await fireEvent.click(getByTestId("composer-effort-trigger"));
      const on = await findByRole("menuitem", { name: /^On/ });
      expect(on.getAttribute("title")).toContain("the session did not opt in");
    });

    it("reports a cooldown as its own state", async () => {
      const pane = await buildFastClaudePane();
      applyFastModeState({ threadId: pane.threadId!, state: "cooldown" });
      const { getByTestId } = render(EffortMenu, { props: { pane } });

      expect(triggerText(getByTestId)).toBe("High · Fast (off)");
      expect(getByTestId("composer-effort-trigger").getAttribute("title")).toContain(
        "paused fast mode after a rate limit",
      );
    });

    // Silence from an older CLI ("falls back to the Fast literals when the
    // model declares no tier" below) must not read as a denial either.
    it("says nothing when the provider confirms fast mode is on", async () => {
      const pane = await buildFastClaudePane();
      applyFastModeState({ threadId: pane.threadId!, state: "on" });
      const { getByTestId } = render(EffortMenu, { props: { pane } });
      expect(triggerText(getByTestId)).toBe("High · Fast");
    });
  });

  it("renders effort without context before model metadata is loaded", async () => {
    const pane = await buildPane(makeFixtureThread({ provider: "claude" }));
    const { getByTestId } = render(EffortMenu, { props: { pane } });
    expect(triggerText(getByTestId)).toBe("High");
  });

  it("renders context for models with multiple selectable windows", async () => {
    setBindingMock("GetModelsForProvider", async () => modelCatalog([
      {
        slug: "gpt-5.4",
        name: "GPT-5.4",
        provider: "codex",
        capabilities: [],
        contextWindows: [
          { tokens: 272000, label: "272k", tier: "standard" },
          { tokens: 1000000, label: "1m", tier: "extended" },
        ],
        reasoningEfforts: [
          { slug: "medium", label: "Medium" },
          { slug: "high", label: "High", default: true },
        ],
      },
    ]));
    await ensureProviderModels("codex");
    const pane = await buildPane(
      makeFixtureThread({ provider: "codex", model: "gpt-5.4", contextWindow: 272000 }),
    );
    const { getByTestId } = render(EffortMenu, { props: { pane } });
    expect(triggerText(getByTestId)).toBe("High · 272k");
  });

  it("shows the context window on mount without opening a picker (eager catalog load)", async () => {
    // Regression: the context segment (200k / 1M) used to stay hidden until the
    // user opened the effort or model picker, because the catalog only loaded on
    // picker open. EffortMenu now loads it eagerly, so the label is complete on
    // first render. Mirrors the claude-tui Opus 4.8 case from the bug report.
    setBindingMock("GetModelsForProvider", async () => modelCatalog([
      {
        slug: "claude-opus-4-8",
        name: "Claude Opus 4.8",
        provider: "claude-tui",
        capabilities: [],
        contextWindows: [
          { tokens: 200000, label: "200k", tier: "standard" },
          { tokens: 1000000, label: "1M", tier: "extended" },
        ],
        reasoningEfforts: [
          { slug: "high", label: "High" },
          { slug: "xhigh", label: "xHigh", default: true },
        ],
      },
    ]));
    const pane = await buildPane(
      makeFixtureThread({
        provider: "claude-tui",
        model: "claude-opus-4-8",
        reasoningEffort: "xhigh",
        contextWindow: 200000,
      }),
    );
    const { getByTestId } = render(EffortMenu, { props: { pane } });
    // No menu interaction — the eager $effect load resolves and the label fills in.
    await waitFor(() => expect(triggerText(getByTestId)).toBe("xHigh · 200k"));
  });

  it("stays silent when the eager catalog preload fails (no console.error)", async () => {
    // Regression: the eager preload $effect is a best-effort prefetch and must
    // swallow failures — the actionable failure surfaces on the user-initiated
    // open path. EffortMenu mounts inside Composer, so a console.error here
    // fired on every Composer render and tripped unrelated "no console.error"
    // assertions. The trigger must still render the effort, just without the
    // context segment.
    const pane = await buildPane(makeFixtureThread({ provider: "claude" }));
    // Clear any catalog warmed by the pane switch and make the fetch fail, so
    // the eager preload actually reaches its error path.
    resetProviderModelsForTest();
    setBindingMock("GetModelsForProvider", async () => {
      throw new Error("catalog unavailable");
    });
    const consoleError = vi.spyOn(console, "error").mockImplementation(() => {});

    const { getByTestId } = render(EffortMenu, { props: { pane } });
    // Drive the eager preload to settlement deterministically: the $effect's
    // load is single-flight, so awaiting the same call here resolves only once
    // the rejection has propagated. The extra microtask lets the $effect's own
    // .catch continuation run before we assert.
    await ensureProviderModels("claude").catch(() => {});
    await Promise.resolve();

    // The preload genuinely fetched-and-threw (not a vacuous cache hit) ...
    expect(getBindingMock("GetModelsForProvider")).toHaveBeenCalled();
    // ... yet logged nothing, and the trigger still renders the effort.
    expect(consoleError).not.toHaveBeenCalled();
    expect(triggerText(getByTestId)).toBe("High");
    consoleError.mockRestore();
  });

  it("hides context for models with one selectable window", async () => {
    setBindingMock("GetModelsForProvider", async () => modelCatalog([
      {
        slug: "gpt-5.3-codex-spark",
        name: "GPT-5.3 Codex Spark",
        provider: "codex",
        capabilities: [],
        contextWindows: [{ tokens: 128000, label: "128k", tier: "standard" }],
        reasoningEfforts: [{ slug: "high", label: "High", default: true }],
      },
    ]));
    await ensureProviderModels("codex");
    const pane = await buildPane(
      makeFixtureThread({
        provider: "codex",
        model: "gpt-5.3-codex-spark",
        contextWindow: 128000,
      }),
    );
    const { getByTestId } = render(EffortMenu, { props: { pane } });
    expect(triggerText(getByTestId)).toBe("High");
  });

  // A model whose catalog entry declares NO effort tiers is a statement, not a
  // gap: Claude's own model list reports Haiku that way. The generic fallback
  // list is for the other case — no catalog entry at all — and conflating the
  // two offered tiers the model does not have.
  it("hides the effort section for a model that reports no effort tiers", async () => {
    setBindingMock("GetModelsForProvider", async () => modelCatalog([
      {
        slug: "claude-haiku-4-5",
        name: "Claude Haiku 4.5",
        provider: "claude",
        capabilities: [],
        contextWindows: [
          { tokens: 200000, label: "200k", tier: "standard", default: true },
          { tokens: 1000000, label: "1M", tier: "extended" },
        ],
        reasoningEfforts: [],
      },
    ]));
    await ensureProviderModels("claude");
    const pane = await buildPane(
      makeFixtureThread({
        provider: "claude",
        model: "claude-haiku-4-5",
        contextWindow: 200000,
      }),
    );
    const { getByTestId, queryByRole } = render(EffortMenu, { props: { pane } });

    // The label drops to the one thing left that describes the thread.
    expect(triggerText(getByTestId)).toBe("200k");

    await fireEvent.click(getByTestId("composer-effort-trigger"));
    expect(queryByRole("menuitem", { name: /^High$/ })).toBeNull();
    expect(queryByRole("menuitem", { name: /^Medium$/ })).toBeNull();
    // The context rows are still there — only the effort section went away.
    expect(queryByRole("menuitem", { name: /200k/ })).not.toBeNull();
  });

  it("disables the trigger when the model has nothing to configure", async () => {
    setBindingMock("GetModelsForProvider", async () => modelCatalog([
      {
        slug: "claude-haiku-4-5",
        name: "Claude Haiku 4.5",
        provider: "claude",
        capabilities: [],
        contextWindows: [{ tokens: 200000, label: "200k", tier: "standard", default: true }],
        reasoningEfforts: [],
      },
    ]));
    await ensureProviderModels("claude");
    const pane = await buildPane(
      makeFixtureThread({
        provider: "claude",
        model: "claude-haiku-4-5",
        contextWindow: 200000,
      }),
    );
    const { getByTestId } = render(EffortMenu, { props: { pane } });

    const trigger = getByTestId("composer-effort-trigger") as HTMLButtonElement;
    expect(trigger.disabled).toBe(true);
    expect(triggerText(getByTestId)).toBe("200k");
  });

  it("renders Fast in the trigger when fast mode is enabled", async () => {
    const pane = await buildPane(makeFixtureThread({ fastMode: true }));
    const { getByTestId } = render(EffortMenu, { props: { pane } });
    expect(triggerText(getByTestId)).toBe("High · Fast");
  });

  it.each<{ name: string; model: ModelInfo & { provider: ProviderID }; trigger: string; header: string; onTitle: string | null }>([
    // The catalog names the tier; the UI stops hardcoding it. A model whose
    // provider renamed the fast tier upstream must relabel — trigger, section
    // header, and the On row's tooltip — without a code change, and must
    // still toggle the same boolean.
    {
      name: "labels fast mode from the model's declared service tier",
      model: {
        slug: "gpt-5.5", name: "GPT-5.5", provider: "codex",
        fastModeTier: { id: "turbo", name: "Turbo", description: "2x speed, increased usage" },
        contextWindows: [{ tokens: 272000, label: "272k", tier: "standard" }],
      },
      trigger: "High · Turbo", header: "Turbo Mode", onTitle: "2x speed, increased usage",
    },
    // Everything above has to degrade to today's wording when the field is
    // absent: Claude declares no tier at all, and a catalog cached before the
    // field existed deserializes without it.
    {
      name: "falls back to the Fast literals when the model declares no tier",
      model: {
        slug: "claude-opus-4-6", name: "Claude Opus 4.6", provider: "claude",
        contextWindows: [{ tokens: 200000, label: "200k", tier: "standard" }],
      },
      trigger: "High · Fast", header: "Fast Mode", onTitle: null,
    },
    // A tier that still calls itself "Fast" — the shape of every catalog
    // today — must not render "Fast Mode Mode".
    {
      name: "keeps the section header as Fast Mode when the tier is named Fast",
      model: {
        slug: "gpt-5.5", name: "GPT-5.5", provider: "codex",
        fastModeTier: { id: "priority", name: "Fast", description: "1.5x speed, increased usage" },
        contextWindows: [{ tokens: 272000, label: "272k", tier: "standard" }],
      },
      trigger: "High · Fast", header: "Fast Mode", onTitle: "1.5x speed, increased usage",
    },
  ])("$name", async ({ model, trigger, header, onTitle }) => {
    setBindingMock("GetModelsForProvider", async () => modelCatalog([{
      capabilities: ["fast_mode"],
      reasoningEfforts: [{ slug: "high", label: "High", default: true }],
      ...model,
    }]));
    await ensureProviderModels(model.provider);
    const pane = await buildPane(
      makeFixtureThread({
        provider: model.provider,
        model: model.slug,
        contextWindow: model.contextWindows![0].tokens,
        fastMode: true,
      }),
    );
    const { getByTestId, findByRole, findByText } = render(EffortMenu, { props: { pane } });

    expect(triggerText(getByTestId)).toBe(trigger);

    await fireEvent.click(getByTestId("composer-effort-trigger"));
    expect(await findByText(header)).toBeInTheDocument();
    const on = await findByRole("menuitem", { name: /^On$/ });
    expect(on.getAttribute("title")).toBe(onTitle);
  });

  it("renders xhigh as xHigh in the trigger", async () => {
    const pane = await buildPane(makeFixtureThread({ reasoningEffort: "xhigh" }));
    const { getByTestId } = render(EffortMenu, { props: { pane } });
    expect(triggerText(getByTestId)).toBe("xHigh");
  });

  it("closes immediately while an effort write is pending", async () => {
    const pane = await buildPane(makeFixtureThread({ reasoningEffort: "medium" }));
    let finish!: (thread: Thread) => void;
    const pending = new Promise<Thread>((resolve) => { finish = resolve; });
    const update = setBindingMock("UpdateThreadReasoningEffort", () => pending);
    const { getByTestId, findByRole, queryByRole } = render(EffortMenu, { props: { pane } });
    await fireEvent.click(getByTestId("composer-effort-trigger"));
    await fireEvent.click(await findByRole("menuitem", { name: /Low/ }));
    expect(update.mock.calls).toEqual([["thread-1", "low"]]);
    expect(queryByRole("menu")).toBeNull();
    finish(makeFixtureThread({ reasoningEffort: "low" }));
    await pending;
  });

  it("keeps fast-mode OFF available after the catalog removes support", async () => {
    setBindingMock("GetModelsForProvider", async () => modelCatalog([{
      slug: "gpt-known", name: "Known", provider: "codex",
      reasoningEfforts: [], capabilities: [], contextWindows: [],
    }]));
    await ensureProviderModels("codex");
    const pane = await buildPane(makeFixtureThread({ provider: "codex", model: "gpt-known", fastMode: true }));
    setBindingMock("UpdateThreadFastMode", async () => makeFixtureThread({ provider: "codex", model: "gpt-known", fastMode: false }));
    const { getByTestId, findByRole } = render(EffortMenu, { props: { pane } });
    await fireEvent.click(getByTestId("composer-effort-trigger"));
    await fireEvent.click(await findByRole("menuitem", { name: /^Off$/ }));
    expect(getBindingMock("UpdateThreadFastMode")).toHaveBeenCalledWith("thread-1", false);
  });

  it("calls UpdateThreadFastMode when toggling Fast Mode", async () => {
    const pane = await buildPane(
      makeFixtureThread({
        model: "claude-opus-4-6",
        fastMode: false,
      }),
    );
    setBindingMock("GetModelsForProvider", async () => modelCatalog([
      {
        slug: "claude-opus-4-6",
        name: "Claude Opus 4.6",
        provider: "claude",
        capabilities: ["fast_mode"],
        contextWindows: [],
        reasoningEfforts: [
          { slug: "low", label: "Low" },
          { slug: "medium", label: "Medium" },
          { slug: "high", label: "High" },
          { slug: "max", label: "Max" },
        ],
      },
    ]));
    setBindingMock("UpdateThreadFastMode", async () =>
      makeFixtureThread({ fastMode: true }),
    );
    const { getByTestId, findAllByRole } = render(EffortMenu, {
      props: { pane },
    });

    await fireEvent.click(getByTestId("composer-effort-trigger"));
    const rows = await findAllByRole("menuitem", { name: /^On$/ });
    await fireEvent.click(rows[0]);
    await Promise.resolve();
    await Promise.resolve();

    expect(getBindingMock("UpdateThreadFastMode")!.mock.calls[0]).toEqual([
      "thread-1",
      true,
    ]);
  });

  it("renders Max and Ultra when a Codex model advertises them", async () => {
    // The complement of the test below. Codex's app-server enum runs through
    // `ultra` and availability is per-model and server-driven, so the picker's
    // only job is to render what the catalog advertised — and to label the two
    // top tiers the way the Go catalog does (provider.effortLabel), since the
    // wire sends no label of its own for them.
    const updated = makeFixtureThread({
      provider: "codex",
      model: "gpt-5.6-sol",
      reasoningEffort: "ultra",
      contextWindow: 272000,
    });
    setBindingMock("UpdateThreadReasoningEffort", async () => updated);
    setBindingMock("GetModelsForProvider", async () => modelCatalog([
      {
        slug: "gpt-5.6-sol",
        name: "GPT 5.6 Sol",
        provider: "codex",
        capabilities: ["fast_mode"],
        contextWindows: [],
        reasoningEfforts: [
          { slug: "high", label: "High" },
          { slug: "xhigh", label: "" },
          { slug: "max", label: "" },
          { slug: "ultra", label: "" },
        ],
      },
    ]));
    const pane = await buildPane(
      makeFixtureThread({
        provider: "codex",
        model: "gpt-5.6-sol",
        reasoningEffort: "high",
        contextWindow: 272000,
      }),
    );
    const { getByTestId, findByRole } = render(EffortMenu, { props: { pane } });

    await fireEvent.click(getByTestId("composer-effort-trigger"));
    expect(await findByRole("menuitem", { name: /^xHigh$/ })).toBeInTheDocument();
    expect(await findByRole("menuitem", { name: /^Max$/ })).toBeInTheDocument();
    const ultra = await findByRole("menuitem", { name: /^Ultra$/ });

    await fireEvent.click(ultra);
    await Promise.resolve();
    await Promise.resolve();

    expect(getBindingMock("UpdateThreadReasoningEffort")!.mock.calls[0]).toEqual([
      "thread-1",
      "ultra",
    ]);
  });

  it("uses model reasoning metadata so Codex does not show Max", async () => {
    const pane = await buildPane(
      makeFixtureThread({
        provider: "codex",
        model: "gpt-5.5",
        contextWindow: 272000,
      }),
    );
    setBindingMock("GetModelsForProvider", async () => modelCatalog([
      {
        slug: "gpt-5.5",
        name: "GPT-5.5",
        provider: "codex",
        capabilities: ["fast_mode"],
        contextWindows: [],
        reasoningEfforts: [
          { slug: "low", label: "Low" },
          { slug: "medium", label: "Medium" },
          { slug: "high", label: "High" },
          { slug: "xhigh", label: "Extra High" },
        ],
      },
    ]));
    const { getByTestId, queryByRole, findByRole } = render(EffortMenu, {
      props: { pane },
    });

    await fireEvent.click(getByTestId("composer-effort-trigger"));
    expect(
      await findByRole("menuitem", { name: /xHigh/ }),
    ).toBeInTheDocument();
    expect(queryByRole("menuitem", { name: /^Max$/ })).toBeNull();
    expect(queryByRole("menuitem", { name: /Greater reasoning depth/ })).toBeNull();
  });

  it("uses preloaded model metadata without fetching when opened", async () => {
    setBindingMock("GetModelsForProvider", async () => modelCatalog([
      {
        slug: "gpt-5.5",
        name: "GPT-5.5",
        provider: "codex",
        capabilities: ["fast_mode"],
        contextWindows: [
          { tokens: 272000, label: "272k", tier: "standard" },
          { tokens: 1000000, label: "1m", tier: "extended" },
        ],
        reasoningEfforts: [
          { slug: "medium", label: "Medium" },
          { slug: "xhigh", label: "Extra High" },
        ],
      },
    ]));
    await ensureProviderModels("codex");

    const pane = await buildPane(
      makeFixtureThread({
        provider: "codex",
        model: "gpt-5.5",
        reasoningEffort: "medium",
        contextWindow: 272000,
      }),
    );
    getBindingMock("GetModelsForProvider")!.mockClear();

    const { getByTestId, findByRole } = render(EffortMenu, { props: { pane } });
    await fireEvent.click(getByTestId("composer-effort-trigger"));

    expect(await findByRole("menuitem", { name: /xHigh/ })).toBeInTheDocument();
    expect(await findByRole("menuitem", { name: /^1m$/ })).toBeInTheDocument();
    expect(await findByRole("menuitem", { name: /^On$/ })).toBeInTheDocument();
    expect(getBindingMock("GetModelsForProvider")).not.toHaveBeenCalled();
  });

  it("updates open menus when model metadata finishes loading", async () => {
    let resolveModels!: (catalog: ModelCatalog) => void;
    const pendingModels = new Promise<ModelCatalog>((resolve) => {
      resolveModels = resolve;
    });
    const pane = await buildPane(
      makeFixtureThread({
        provider: "codex",
        model: "gpt-5.5",
        contextWindow: 272000,
      }),
    );
    setBindingMock("GetModelsForProvider", async () => pendingModels);
    const { getByTestId, queryByRole, findByRole } = render(EffortMenu, { props: { pane } });

    await fireEvent.click(getByTestId("composer-effort-trigger"));
    expect(queryByRole("menuitem", { name: /^1m$/ })).toBeNull();
    expect(queryByRole("menuitem", { name: /^Max$/ })).toBeNull();
    expect(queryByRole("menuitem", { name: /^Ultra$/ })).toBeNull();

    resolveModels(modelCatalog([
      {
        slug: "gpt-5.5",
        name: "GPT-5.5",
        provider: "codex",
        contextWindows: [
          { tokens: 272000, label: "272k", tier: "standard" },
          { tokens: 1000000, label: "1m", tier: "extended" },
        ],
      },
    ]));

    expect(await findByRole("menuitem", { name: /^1m$/ })).toBeInTheDocument();
  });

  it("renders available context rows and updates the thread context window", async () => {
    const pane = await buildPane(
      makeFixtureThread({
        provider: "codex",
        model: "gpt-5.5",
        contextWindow: 272000,
      }),
    );
    setBindingMock("GetModelsForProvider", async () => modelCatalog([
      {
        slug: "gpt-5.5",
        name: "GPT-5.5",
        provider: "codex",
        capabilities: [],
        contextWindows: [
          { tokens: 272000, label: "272k", tier: "standard" },
          { tokens: 1000000, label: "1m", tier: "extended" },
        ],
      },
    ]));
    setBindingMock("UpdateThreadContextWindow", async () =>
      makeFixtureThread({
        provider: "codex",
        model: "gpt-5.5",
        contextWindow: 1000000,
      }),
    );
    const { getByTestId, findByRole } = render(EffortMenu, { props: { pane } });

    await fireEvent.click(getByTestId("composer-effort-trigger"));
    const extended = await findByRole("menuitem", { name: /^1m$/ });
    await fireEvent.click(extended);
    await Promise.resolve();
    await Promise.resolve();

    expect(getBindingMock("UpdateThreadContextWindow")!.mock.calls[0]).toEqual([
      "thread-1",
      1000000,
    ]);
  });

  it("does not render a context selector for single-window models", async () => {
    const pane = await buildPane(
      makeFixtureThread({
        provider: "codex",
        model: "gpt-5.2",
        contextWindow: 272000,
      }),
    );
    setBindingMock("GetModelsForProvider", async () => modelCatalog([
      {
        slug: "gpt-5.2",
        name: "GPT-5.2",
        provider: "codex",
        capabilities: [],
        contextWindows: [{ tokens: 272000, label: "272k", tier: "standard" }],
        reasoningEfforts: [
          { slug: "low", label: "Low" },
          { slug: "medium", label: "Medium" },
          { slug: "high", label: "High" },
          { slug: "xhigh", label: "Extra High" },
        ],
      },
    ]));
    const { getByTestId, queryByText } = render(EffortMenu, { props: { pane } });

    await fireEvent.click(getByTestId("composer-effort-trigger"));

    expect(queryByText("Context")).toBeNull();
  });

  it("refreshes context rows after same-provider model catalog invalidation", async () => {
    const pane = await buildPane(
      makeFixtureThread({
        provider: "codex",
        model: "gpt-5.5",
        contextWindow: 272000,
      }),
    );
    let contextWindows = [
      { tokens: 272000, label: "272k", tier: "standard" },
    ];
    setBindingMock("GetModelsForProvider", async () => modelCatalog([
      {
        slug: "gpt-5.5",
        name: "GPT-5.5",
        provider: "codex",
        capabilities: [],
        contextWindows,
      },
    ]));
    const { getByTestId, queryByRole, findByRole } = render(EffortMenu, { props: { pane } });

    await fireEvent.click(getByTestId("composer-effort-trigger"));
    expect(queryByRole("menuitem", { name: /^1m$/ })).toBeNull();

    await fireEvent.click(getByTestId("composer-effort-trigger"));
    contextWindows = [
      { tokens: 272000, label: "272k", tier: "standard" },
      { tokens: 1000000, label: "1m", tier: "extended" },
    ];
    invalidateProviderModels("codex");
    await fireEvent.click(getByTestId("composer-effort-trigger"));

    expect(await findByRole("menuitem", { name: /^1m$/ })).toBeInTheDocument();
  });
});
