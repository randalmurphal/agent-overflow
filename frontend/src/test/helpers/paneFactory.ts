// Standalone pane fixtures need the same companion factory as app boot.
// Loading the module lets the test registry install and reset its wiring.
import '../../lib/stores/threadPaneCompanions';
export { createThreadPane } from '../../lib/stores/thread.svelte';
export { createPane } from '../../lib/stores/panes.svelte';
