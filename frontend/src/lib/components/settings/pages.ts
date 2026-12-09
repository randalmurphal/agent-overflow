// Page id → page component. Typed as a total record over SettingsSection,
// so adding a page to `stores/settingsSections.ts` without a component here is a
// compile error, and `fields.test.ts` mounts every page through this map, so the
// search index is checked against exactly what the router renders.

import type { Component } from 'svelte';
import type { SettingsSection } from '../../stores/settingsSections';
import ThemeSettings from './ThemeSettings.svelte';
import TypographySettings from './TypographySettings.svelte';
import ChatSettings from './ChatSettings.svelte';
import WorkingIndicatorSettings from './WorkingIndicatorSettings.svelte';
import ThreadSettings from './ThreadSettings.svelte';
import SidebarSettings from './SidebarSettings.svelte';
import PerformanceSettings from './PerformanceSettings.svelte';
import KeybindingsSettings from './KeybindingsSettings.svelte';
import NotificationsSection from './NotificationsSection.svelte';
import UpdatesSettings from './UpdatesSettings.svelte';
import ExperimentalSettings from './ExperimentalSettings.svelte';
import VoiceSettings from './VoiceSettings.svelte';
import ClaudeSettings from './ClaudeSettings.svelte';
import CodexSettings from './CodexSettings.svelte';
import AgySettings from './AgySettings.svelte';
import CommitMessageSettings from './CommitMessageSettings.svelte';
import BrowserSettings from './BrowserSettings.svelte';
import ThreadToolsSettings from './ThreadToolsSettings.svelte';
import AgentGuideSettings from './AgentGuideSettings.svelte';
import AgentProfilesSettings from './AgentProfilesSettings.svelte';
import MemorySettings from './MemorySettings.svelte';
import ProjectsSettings from './ProjectsSettings.svelte';
import GitSettings from './GitSettings.svelte';
import EditorSection from './EditorSection.svelte';
import TrackerConnectionsSettings from './TrackerConnectionsSettings.svelte';
import TrackerBoardsSettings from './TrackerBoardsSettings.svelte';
import TrackerStatusesSettings from './TrackerStatusesSettings.svelte';
import TrackerFieldsSettings from './TrackerFieldsSettings.svelte';
import TrackerStartWorkSettings from './TrackerStartWorkSettings.svelte';
import TrackerPointsSettings from './TrackerPointsSettings.svelte';
import TrackerTimeSettings from './TrackerTimeSettings.svelte';
import TrackerAgentsSettings from './TrackerAgentsSettings.svelte';
import RemoteAccessSettings from './RemoteAccessSettings.svelte';
import SystemsSection from './SystemsSection.svelte';
import AgentAccessSettings from './AgentAccessSettings.svelte';
import ObservabilitySettings from './ObservabilitySettings.svelte';
import StorageSettings from './StorageSettings.svelte';

export const SETTINGS_PAGES: Record<SettingsSection, Component> = {
  theme: ThemeSettings,
  typography: TypographySettings,
  chat: ChatSettings,
  'working-indicator': WorkingIndicatorSettings,
  threads: ThreadSettings,
  sidebar: SidebarSettings,
  performance: PerformanceSettings,
  keybindings: KeybindingsSettings,
  notifications: NotificationsSection,
  voice: VoiceSettings,
  updates: UpdatesSettings,
  experimental: ExperimentalSettings,
  claude: ClaudeSettings,
  codex: CodexSettings,
  agy: AgySettings,
  'commit-messages': CommitMessageSettings,
  browser: BrowserSettings,
  'thread-tools': ThreadToolsSettings,
  'agent-profiles': AgentProfilesSettings,
  'agent-guide': AgentGuideSettings,
  memory: MemorySettings,
  projects: ProjectsSettings,
  git: GitSettings,
  editor: EditorSection,
  'tracker-connections': TrackerConnectionsSettings,
  'tracker-boards': TrackerBoardsSettings,
  'tracker-statuses': TrackerStatusesSettings,
  'tracker-fields': TrackerFieldsSettings,
  'tracker-start-work': TrackerStartWorkSettings,
  'tracker-points': TrackerPointsSettings,
  'tracker-time': TrackerTimeSettings,
  'tracker-agents': TrackerAgentsSettings,
  remote: RemoteAccessSettings,
  systems: SystemsSection,
  'agent-access': AgentAccessSettings,
  observability: ObservabilitySettings,
  storage: StorageSettings,
};
