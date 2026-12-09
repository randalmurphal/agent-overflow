// Where a computer's paired devices, networks and passkeys are managed.
// Transport refusals name it, and transport cannot import the settings
// registry, so the path is a string here; `stores/settingsSections.test.ts`
// pins it to `settingsBreadcrumb('remote')`.
export const ACCESS_SETTINGS_PATH = 'Settings → Devices → Access & network';
