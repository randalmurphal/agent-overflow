// The caller catches each failure. The worker must still fail the test
// that made the call, the next test, and the file, respectively.
import { afterAll, describe, it, onTestFinished } from 'vitest';
import { GitCommit, GitPull, GitPush } from '../mocks/bindings-app';

function swallow(call: () => unknown): void {
  try {
    void Promise.resolve(call()).catch(() => {});
  } catch {
    // Caught, as the code under test would; the registry still saw it.
  }
}

describe('unanswered calls', () => {
  it('calls GitCommit during the test', () => {
    swallow(() => GitCommit('/w', '', [], '', ''));
  });

  it('calls GitPush after the test ended', () => {
    onTestFinished(() => swallow(() => GitPush('/w')));
  });

  it('runs after the test that called GitPush', () => {});

  afterAll(() => swallow(() => GitPull('/w')));
});
