// Generated from internal/settings.DefaultSettings by internal/settings/gendefaults.
// Do not edit; regenerate with `go generate ./internal/settings`.
//
// Zero values are materialized explicitly: Go's `omitempty` drops them on
// the wire, and mergeSettingsWithDefaults fills them back in from here.
// Fields the TS Settings type leaves optional and the frontend deliberately
// leaves undefined are on the generator's deny-list, not missing by accident.

import type { BackendSettings } from '../types/settings';

export const BACKEND_SETTINGS_DEFAULTS = {
  browserEnabled: true,
  browserPersistSiteData: true,
  browserAllowOutsideWorkspace: false,
  browserChromiumPath: "",
  threadToolsEnabled: true,
  dictationSubscriptionEnabled: false,
  dictationAPIEnabled: false,
  dictationAPIDelay: "",
  dictationAPILanguages: [],
  dictationAPIKeywords: [],
  dictationAPIPrompt: "",
  readAloudAPIEnabled: false,
  agentGuideEnabled: true,
  assistantsEnabled: false,
  issueTrackersEnabled: false,
  sharedMemoryEnabled: false,
  agentProfiles: [],
  agentNotes: [],
  subThreadLevels: 2,
  claudeOwnMemoryOff: "agentOverflowMemory",
  codexOwnMemoryOff: "agentOverflowMemory",
  claudeBinaryPath: "claude",
  codexBinaryPath: "codex",
  agyBinaryPath: "agy",
  claudeEnabled: true,
  codexEnabled: true,
  agyEnabled: true,
  claudeTuiEnabled: false,
  claudeHiddenModels: [],
  codexHiddenModels: [],
  agyHiddenModels: [],
  claudeCustomEnv: [],
  codexCustomEnv: [],
  agyCustomEnv: [],
  claudeMaxCommandTimeoutHours: 5,
  worktreeBranchPrefix: "ao-",
  textGenerationProvider: "codex",
  textGenerationModel: "",
  textGenerationReasoningEffort: "low",
  commitMessageStyle: "conventional",
  commitMessageStyleCustom: "",
  claudeAutoCompactStandardPercent: 90,
  claudeAutoCompactExtendedPercent: 90,
  codexAutoCompactStandardPercent: 90,
  codexAutoCompactExtendedPercent: 90,
  accountAutoSwitchStrategy: "soonest-reset",
  accountAutoSwitchThreshold: 95,
  accountAutoSwitchWeeklyThreshold: 99,
  accountAutoContinue: false,
  observabilityTracingEnabled: false,
  observabilityOtlpEndpoint: "",
  observabilityEventLogEnabled: false,
  network: {
    bindAll: false,
    listenPort: 0,
    canonicalDomain: "",
    acmeDnsHook: [],
    externalCertFile: "",
    externalKeyFile: "",
    tailnetEnabled: false,
    previewPorts: [],
    tailnetControlUrl: "",
  },
  retention: {
    days: 30,
  },
  backgroundGitFetch: true,
  workflowPaused: false,
  keepAwakeEnabled: false,
  keepAwakeScreen: true,
  notificationsEnabled: true,
  notifyTurnComplete: true,
  notifyApprovalNeeded: true,
  notifyError: true,
  notifyProviderSignedOut: true,
  notifyWorkflowAttention: true,
  notifyAppUpdate: true,
  notifyThreadAttention: true,
  notifyHiddenThreads: false,
  notifyQuietWhen: "focused",
  notificationSoundsEnabled: true,
  notifySoundTurnComplete: true,
  notifySoundInputNeeded: true,
  notifySoundAttention: true,
  notifySoundCueTurnComplete: "swoosh",
  notifySoundCueInputNeeded: "knock",
  notifySoundCueAttention: "hum",
} satisfies BackendSettings;

// Backend-consumed device-tier keys (notifications and sound cues) mirrored
// to each connection's device-scoped backend bucket via SyncDeviceSettings.
export const DEVICE_SETTINGS_KEYS = [
  "notificationSoundsEnabled",
  "notificationsEnabled",
  "notifyAppUpdate",
  "notifyApprovalNeeded",
  "notifyError",
  "notifyHiddenThreads",
  "notifyProviderSignedOut",
  "notifyQuietWhen",
  "notifySoundAttention",
  "notifySoundCueAttention",
  "notifySoundCueInputNeeded",
  "notifySoundCueTurnComplete",
  "notifySoundInputNeeded",
  "notifySoundTurnComplete",
  "notifyThreadAttention",
  "notifyTurnComplete",
  "notifyWorkflowAttention",
] as const satisfies readonly (keyof BackendSettings)[];

// Keys a settings answer leaves out while empty (`omitempty`). Every other key is in
// every answer of this build, so an answer without one is from a release without it.
export const SETTINGS_KEYS_OMITTED_WHEN_EMPTY = [
  "$schemaVersion",
  "accountAutoContinue",
  "agyCustomEnv",
  "agyHiddenModels",
  "agyPromptOverrides",
  "browserAllowOutsideWorkspace",
  "browserChromiumPath",
  "claudeCustomEnv",
  "claudeDisabledTools",
  "claudeHiddenModels",
  "claudeOutputStyle",
  "claudePromptOverrides",
  "claudeTodoRemindersDisabled",
  "claudeToolMemoryLimit",
  "codexCustomEnv",
  "codexDisabledTools",
  "codexHiddenModels",
  "codexPromptOverrides",
  "dictationAPIDelay",
  "dictationAPIEnabled",
  "dictationAPIKeywords",
  "dictationAPILanguages",
  "dictationAPIPrompt",
  "dictationSubscriptionEnabled",
  "readAloudAPIEnabled",
] as const;

// The model family text generation runs the newest listed model of when
// textGenerationModel is blank, per provider (settings.TextGenerationDefaultFamily).
export const TEXT_GENERATION_DEFAULT_FAMILIES: Readonly<Record<string, string>> = {"agy":"gemini-4-hydrogen","claude":"claude-haiku","codex":"gpt-luna"};

export const BACKEND_SETTING_OPTIONS: Partial<Record<keyof BackendSettings, readonly string[]>> = {
  "accountAutoSwitchStrategy": ["account-order","soonest-reset"],
  "claudeOwnMemoryOff": ["agentOverflowMemory","always","never"],
  "codexOwnMemoryOff": ["agentOverflowMemory","always","never"],
  "notifyQuietWhen": ["focused","focusedAndThreadVisible","never","threadVisible"],
};

export const BACKEND_SETTING_PATTERNS: Partial<Record<keyof BackendSettings, string>> = {
  "notifySoundCueTurnComplete": "^(?:swoosh|marimba|chord|knock|pop|hum|chime|system|custom:[a-z0-9][a-z0-9-]{0,63})$",
  "notifySoundCueInputNeeded": "^(?:swoosh|marimba|chord|knock|pop|hum|chime|system|custom:[a-z0-9][a-z0-9-]{0,63})$",
  "notifySoundCueAttention": "^(?:swoosh|marimba|chord|knock|pop|hum|chime|system|custom:[a-z0-9][a-z0-9-]{0,63})$",
};

export const BACKEND_SETTING_RANGES: Partial<Record<keyof BackendSettings, readonly [number, number]>> = {
  claudeMaxCommandTimeoutHours: [2, 168],
  accountAutoSwitchThreshold: [50, 100],
  accountAutoSwitchWeeklyThreshold: [50, 100],
  subThreadLevels: [1, 4],
};
