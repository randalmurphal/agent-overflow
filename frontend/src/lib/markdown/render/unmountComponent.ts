import { unmount, type mount } from 'svelte';
import { reportFrontendDiagnostic } from '../../utils/frontendErrorCapture';
import { errString } from '../../utils/errors';

export type Mounted = ReturnType<typeof mount>;

function reportFailure(error: unknown): void {
	reportFrontendDiagnostic('Markdown component unmount failed', errString(error));
}

// Both imperative mounts release their DOM synchronously. Teardown can
// throw before Svelte returns its completion promise, or reject later.
export function unmountComponent(instance: Mounted): void {
	try {
		void unmount(instance).catch(reportFailure);
	} catch (error) {
		reportFailure(error);
	}
}
