import { expect, it } from 'vitest';
import { onTrackerSetupUpdated, trackerSetupUpdated } from './trackerBoardEvents';

it('stops a setup listener once its returned function runs', () => {
  const seen: string[] = [];
  const stop = onTrackerSetupUpdated((backend) => seen.push(backend));
  trackerSetupUpdated('laptop');
  stop();
  trackerSetupUpdated('desktop');
  expect(seen).toEqual(['laptop']);
});
