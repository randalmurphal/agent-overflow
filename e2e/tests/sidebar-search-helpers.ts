// The sidebar's search field. Desktop shows it once it is asked for and
// while it filters; compact always shows it. A build from before the desktop
// field could be put away always shows it too.
import type { Locator, Page } from '@playwright/test';

/** Opens the search field where it is not showing, and answers it. */
export async function openSidebarSearch(page: Page): Promise<Locator> {
  const field = page.getByTestId('sidebar-thread-search');
  const button = page.getByTestId('sidebar-search-button');
  await field.or(button).first().waitFor();
  if (!await field.isVisible()) await button.click();
  return field;
}
