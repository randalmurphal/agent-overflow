// Routing behavior for `familyBackend` and `noteFamilyRowsFromCall`.
// `ROUTE_BY_ID_FAMILY` itself is generated from Go signatures by
// `internal/transport/methodgen` into `./methodRoutes.ts`, so drift is prevented
// by `internal/transport/methods_gen_test.go` (`TestMethodsGen_InSync`).
import { describe, expect, it } from 'vitest';

import { familyBackend } from './methodFamilies';
import { METHOD_ROUTES } from './methodRoutes';
import {
  __resetEntityIndexForTest,
  INDEXED_RESULT_METHOD_IDS,
  noteFamilyRowsFromCall,
  noteTerminal,
  noteThread,
  noteProject,
  noteWorkflowItem,
  terminalBackend,
  workflowItemBackend,
} from './entityIndex';

const WORKFLOW_GET_ITEM = 70120675;
const WORKFLOW_LIST_ITEMS = 3037887964;
const GIT_STATUS_UNSUBSCRIBE = 3263989430;
const LIST_TERMINALS = 2445206506;
const WRITE_TERMINAL = 146795716;

describe('INDEXED_RESULT_METHOD_IDS', () => {
  it('references only method IDs registered in generated METHOD_ROUTES', () => {
    const unknown = INDEXED_RESULT_METHOD_IDS.filter((id) => !(id in METHOD_ROUTES));
    expect(unknown).toEqual([]);
  });
});

describe('familyBackend', () => {
  it('routes declared object fields without mistaking neighboring IDs for an owner', () => {
    __resetEntityIndexForTest();
    noteWorkflowItem('run', 'gpu');
    noteProject('project', 'mac');
    expect(familyBackend(595194384, [{ projectId: 'project', itemId: 'run' }])).toBe('mac');
    expect(familyBackend(595194384, [{ itemId: 'run', workflowId: 'run' }])).toBeUndefined();
    __resetEntityIndexForTest();
  });
  it('rechecks every thread in a group operation after one moves computers', () => {
    __resetEntityIndexForTest();
    noteThread('a', 'mac', 0);
    noteThread('b', 'mac', 0);
    expect(familyBackend(2514763466, [['a', 'b'], ''])).toBe('mac');
    noteThread('b', 'gpu', 1);
    expect(() => familyBackend(2514763466, [['a', 'b'], ''])).toThrow('same computer');
    expect(() => familyBackend(2514763466, [['b', 'a'], ''])).toThrow('same computer');
    expect(() => familyBackend(2514763466, [['missing', 'b'], ''])).toThrow('no longer available');
    expect(() => familyBackend(2514763466, [['b', 'missing'], ''])).toThrow('no longer available');
    __resetEntityIndexForTest();
  });
  it('answers undefined for a method that names no family', () => {
    expect(familyBackend(WORKFLOW_LIST_ITEMS, ['project-1'])).toBeUndefined();
  });

  it('answers undefined for an id the index has never seen, so the route decides', () => {
    __resetEntityIndexForTest();
    expect(familyBackend(WORKFLOW_GET_ITEM, ['item-1'])).toBeUndefined();
    __resetEntityIndexForTest();
  });

  it('answers the backend a terminal was opened on', () => {
    __resetEntityIndexForTest();
    noteTerminal('term-1', 'laptop');
    expect(familyBackend(WRITE_TERMINAL, ['term-1'])).toBe('laptop');
    __resetEntityIndexForTest();
  });

  it('answers undefined for a missing or non-string first argument', () => {
    expect(familyBackend(GIT_STATUS_UNSUBSCRIBE, [])).toBeUndefined();
    expect(familyBackend(GIT_STATUS_UNSUBSCRIBE, [7])).toBeUndefined();
    expect(familyBackend(GIT_STATUS_UNSUBSCRIBE, [''])).toBeUndefined();
  });
});

describe('learning family ids from what a call answered', () => {
  it('indexes a list answer row by row', () => {
    __resetEntityIndexForTest();
    noteFamilyRowsFromCall(
      WORKFLOW_LIST_ITEMS,
      [{ id: 'item-a' }, { id: 'item-b' }, null, { id: '' }],
      'laptop',
    );
    expect(workflowItemBackend('item-a')).toBe('laptop');
    expect(workflowItemBackend('item-b')).toBe('laptop');
    __resetEntityIndexForTest();
  });

  it('indexes a single-row answer under its own id key', () => {
    __resetEntityIndexForTest();
    // ListTerminals rows carry `terminalID`, not `id` — reading the wrong
    // property would index nothing and every later write would go home.
    noteFamilyRowsFromCall(LIST_TERMINALS, [{ terminalID: 'term-9' }], 'laptop');
    expect(terminalBackend('term-9')).toBe('laptop');
    __resetEntityIndexForTest();
  });

  it('does nothing for a method that answers no family', () => {
    __resetEntityIndexForTest();
    noteFamilyRowsFromCall(WRITE_TERMINAL, [{ id: 'x' }], 'laptop');
    expect(workflowItemBackend('x')).toBeUndefined();
    expect(terminalBackend('x')).toBeUndefined();
  });
});
