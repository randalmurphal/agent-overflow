// Renders the sidebar's sections over the model `Sidebar.svelte` gives them.
import { render } from '@testing-library/svelte';
import type { ComponentProps } from 'svelte';
import ProjectsSection from '../../lib/components/sidebar/ProjectsSection.svelte';
import { sidebarSearchQuery } from '../../lib/components/sidebar/sidebarListing';
import { createSidebarModel } from '../../lib/components/sidebar/sidebarModel.svelte';

type Props = Omit<ComponentProps<typeof ProjectsSection>, 'model'>;

export function renderProjectsSection(props: Partial<Props> = {}) {
  return render(ProjectsSection, { props: { model: createSidebarModel(sidebarSearchQuery), pane: null, ...props } });
}
