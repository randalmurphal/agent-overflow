// Every wire RPC has a caller and every event channel has a subscriber.
//
// A bound App method is reachable by every session holding its scope, so a
// method nothing calls is attack surface with no user. A registered channel
// nothing subscribes to costs a ring, a policy row and a frontend contract
// for frames nobody reads. This test scans the clients of the wire for a
// use of each one:
//
//   - the frontend (non-test sources, by an identifier or, for the
//     transport's own calls such as step-up, a method ID in code, never in
//     a comment or string; the generated mirrors and the gap classifier,
//     which list every method or channel, are not callers);
//   - the Android shell's sources;
//   - the Playwright suite and its harness client (by quoted name);
//   - the Go clients that dial the wire: the CLI, the peer-call allowlists
//     in attachedbackends, the Windows launcher and its directive packages,
//     and every command under cmd/ (by quoted name, or by eventchan constant
//     for a channel outside a producer's token declaration).
//
// A Go client that starts calling methods from another package is added to
// GO_CLIENTS. Emitters are checked on the Go side: eventgen refuses a
// channel whose token no production code uses (validateEmitters).
//
// The allowlists only shrink. An entry names why the contract stays without
// a caller, and the test fails once the entry has one.
import { describe, expect, it } from 'vitest';
import methodsGen from '../../../internal/transport/methods_gen.go?raw';
import channelsGo from '../../../internal/eventchan/channels.go?raw';
import { EVENT_CHANNELS } from './generated/eventContracts';

type Sources = Record<string, string>;

const FRONTEND: Sources = import.meta.glob<string>(
  [
    '/src/**/*.{ts,svelte}',
    '!/src/test/**',
    '!**/*.{test,spec}.ts',
    '!/src/lib/generated/**',
    '!/src/lib/transport/methodRoutes.ts',
    '!/src/lib/transport/entityIndex.ts',
  ],
  { query: '?raw', import: 'default', eager: true },
);
const MOBILE: Sources = import.meta.glob<string>(
  ['../../../mobile/android/app/src/main/**/*.{java,kt}', '../../../mobile/*.ts'],
  { query: '?raw', import: 'default', eager: true },
);
const E2E: Sources = import.meta.glob<string>(
  ['../../../e2e/src/**/*.ts', '../../../e2e/tests/**/*.ts'],
  { query: '?raw', import: 'default', eager: true },
);
const GO_CLIENTS: Sources = import.meta.glob<string>(
  [
    '../../../internal/{aocli,attachedbackends,notify,selfupdate,webview2host,wsllauncher}/*.go',
    '../../../cmd/**/*.go',
    '!../../../**/*_test.go',
  ],
  { query: '?raw', import: 'default', eager: true },
);

const BINDINGS_FILE = '/src/lib/stores/bindings.ts';
const GAP_CLASSIFIER = '/src/lib/stores/eventsTransportGap.ts';

/** Methods that stay bound with no caller in the scanned clients. */
const UNCALLED_METHODS: Readonly<Record<string, string>> = {
  AutoResumeThread:
    'no-op retained for older client wire compatibility (internal/app/app_session_bindings.go); '
    + 'current clients no longer send this redundant RPC on thread switch',
  GetThreadUserMessageTicks:
    'retained for older client wire compatibility; current clients use GetTimelineNavTicks + GetTimelineUserMessageTicks',
};

/** Channels that stay registered with no subscriber in the scanned clients. */
const UNSUBSCRIBED_CHANNELS: Readonly<Record<string, string>> = {
  'activity:recording':
    'the push half of the recorder state (tracker-backend.md); GetActivityRecording is the pull half, '
    + 'and the Time screen that shows the state is not built',
  'harness:forge':
    'harness wire API for external harness drivers: every recorded forge call (agent-harness.md)',
  'harness:replay':
    'harness wire API for external harness drivers: replay status a driver awaits (agent-harness.md)',
};

/**
 * One file as the scan reads it: `text` without comments, for an exact
 * quoted wire name (`rpc('Name')`, `"provider:usage"`), and `code` without
 * comments or string literals, for a reference by identifier or method ID,
 * so a name in a log line (`console.error('Name failed')`) is no caller.
 */
interface View {
  text: string;
  code: string;
}

const TOKENS = /\/\*[\s\S]*?\*\/|\/\/[^\n]*|'(?:\\.|[^'\\\n])*'|"(?:\\.|[^"\\\n])*"|`(?:\\[\s\S]|[^`\\])*`/g;

function view(source: string): View {
  const isComment = (token: string) => token.startsWith('/*') || token.startsWith('//');
  return {
    text: source.replace(TOKENS, (token) => (isComment(token) ? '' : token)),
    code: source.replace(TOKENS, (token) => (isComment(token) ? '' : ' ')),
  };
}

function views(sources: Sources): Map<string, View> {
  return new Map(Object.entries(sources).map(([path, text]) => [path, view(text)]));
}

function escape(name: string): string {
  return name.replace(/[.*+?^${}()|[\]\\]/g, '\\$&');
}

function anyMatch(sources: Map<string, View>, part: keyof View, pattern: RegExp): boolean {
  for (const each of sources.values()) {
    if (pattern.test(each[part])) return true;
  }
  return false;
}

const quoted = (name: string) => new RegExp(`(['"\`])${escape(name)}\\1`);
const word = (name: string) => new RegExp(`\\b${escape(name)}\\b`);

/**
 * bindings.ts re-exports most generated functions unchanged: a re-export is
 * not a call, the importer of the name is. What remains after the re-export
 * statements is a wrapper's own import (tsc's noUnusedLocals proves it is
 * used). `export { A as B }` makes a caller of B a caller of A.
 */
function bindingsView(source: string): { body: string; aliases: Map<string, string[]> } {
  const aliases = new Map<string, string[]>();
  const body = source.replace(/export\s+(?:type\s+)?\{([^}]*)\}\s*from\s*'[^']*';?/g, (_whole, list: string) => {
    for (const entry of list.split(',')) {
      const match = /^\s*(\w+)\s+as\s+(\w+)\s*$/.exec(entry);
      if (match) aliases.set(match[1], [...(aliases.get(match[1]) ?? []), match[2]]);
    }
    return '';
  });
  return { body, aliases };
}

const methodIDs = new Map<string, string>(
  [...methodsGen.matchAll(/\{Name: "(\w+)", ID: (\d+),/g)].map((match) => [match[1], match[2]]),
);
const methodNames = [...methodIDs.keys()];
const channelConstants = new Map<string, string>(
  [...channelsGo.matchAll(/^\s*(?:const\s+)?(\w+)\s+Channel = "([^"]+)"/gm)].map((match) => [match[2], match[1]]),
);

/**
 * A Go client subscribes to a channel by its eventchan constant; a token
 * declaration (`eventchan.Typed[P](eventchan.X)`) is the producer's, not a
 * subscription.
 */
const GO_TOKEN_DECLARATION = /eventchan\.(?:Typed\[.*?\]|Signal|EmptySignal)\(\s*eventchan\.\w+\s*\)/g;

function goSubscriberView(each: View): View {
  return { text: each.text, code: each.code.replace(GO_TOKEN_DECLARATION, ' ') };
}

const frontend = views(FRONTEND);
const bindings = bindingsView(view(FRONTEND[BINDINGS_FILE] ?? '').text);
const bindingsCode = view(bindings.body).code;
frontend.delete(BINDINGS_FILE);
const mobile = views(MOBILE);
const e2e = views(E2E);
const goClients = new Map([...views(GO_CLIENTS)].map(([path, each]) => [path, goSubscriberView(each)]));
const subscriberFrontend = new Map([...frontend].filter(([path]) => path !== GAP_CLASSIFIER));

function methodHasCaller(name: string): boolean {
  const names = [name, ...(bindings.aliases.get(name) ?? [])];
  const id = methodIDs.get(name);
  return names.some((each) => anyMatch(frontend, 'code', word(each)))
    || (id !== undefined && anyMatch(frontend, 'code', word(id)))
    || word(name).test(bindingsCode)
    || anyMatch(mobile, 'code', word(name))
    || anyMatch(mobile, 'text', quoted(name))
    || anyMatch(e2e, 'text', quoted(name))
    || anyMatch(goClients, 'text', quoted(name));
}

function channelHasSubscriber(channel: string): boolean {
  const constant = channelConstants.get(channel);
  return anyMatch(subscriberFrontend, 'text', quoted(channel))
    || anyMatch(mobile, 'text', quoted(channel))
    || anyMatch(e2e, 'text', quoted(channel))
    || anyMatch(goClients, 'text', quoted(channel))
    || (constant !== undefined && anyMatch(goClients, 'code', new RegExp(`\\beventchan\\.${constant}\\b`)));
}

describe('wire contract callers', () => {
  it('reads every scanned client', () => {
    expect(methodNames.length).toBeGreaterThan(500);
    expect(channelConstants.size).toBe(EVENT_CHANNELS.length);
    expect(frontend.size).toBeGreaterThan(500);
    expect(bindingsCode.length).toBeGreaterThan(0);
    expect(subscriberFrontend.size).toBe(frontend.size - 1);
    expect(Object.keys(MOBILE).length).toBeGreaterThan(0);
    expect(Object.keys(E2E).length).toBeGreaterThan(100);
    expect(Object.keys(GO_CLIENTS).some((path) => path.includes('/internal/attachedbackends/'))).toBe(true);
    expect(Object.keys(GO_CLIENTS).some((path) => path.endsWith('_test.go'))).toBe(false);
  });

  it('a name in a comment, a log line or a producer declaration is no use', () => {
    const logged = view(`console.error('FooBar failed:', err); // FooBar\nconst note = "calls FooBar";`);
    expect(word('FooBar').test(logged.code)).toBe(false);
    expect(quoted('FooBar').test(logged.text)).toBe(false);
    const called = view(`await FooBar(id);\nawait harness.rpc('FooBar', id);`);
    expect(word('FooBar').test(called.code)).toBe(true);
    expect(quoted('FooBar').test(called.text)).toBe(true);

    const subscribes = new RegExp('\\beventchan\\.BackendAttach\\b');
    const produced = goSubscriberView(view('const attach = eventchan.Typed[[]store.Attached](eventchan.BackendAttach)'));
    expect(subscribes.test(produced.code)).toBe(false);
    const subscribed = goSubscriberView(view('channels = append(channels, string(eventchan.BackendAttach))'));
    expect(subscribes.test(subscribed.code)).toBe(true);
  });

  it('every bound method has a caller, or UNCALLED_METHODS says why not', () => {
    const uncalled = methodNames.filter((name) => !methodHasCaller(name) && !(name in UNCALLED_METHODS));
    expect(uncalled, 'bound methods no client calls: delete them, mark them //wails:ignore when '
      + 'only Go calls them in-process, or list them in UNCALLED_METHODS with the reason').toEqual([]);
    const stale = Object.keys(UNCALLED_METHODS).filter((name) => !methodNames.includes(name) || methodHasCaller(name));
    expect(stale, 'UNCALLED_METHODS entries that are gone or now have a caller: delete them').toEqual([]);
  });

  it('every event channel has a subscriber, or UNSUBSCRIBED_CHANNELS says why not', () => {
    const unsubscribed = EVENT_CHANNELS.filter((channel) => !channelHasSubscriber(channel) && !(channel in UNSUBSCRIBED_CHANNELS));
    expect(unsubscribed, 'event channels no client subscribes to: delete them, make a Go-only '
      + 'reaction a Go callback, or list them in UNSUBSCRIBED_CHANNELS with the reason').toEqual([]);
    const known: readonly string[] = EVENT_CHANNELS;
    const stale = Object.keys(UNSUBSCRIBED_CHANNELS).filter((channel) => !known.includes(channel) || channelHasSubscriber(channel));
    expect(stale, 'UNSUBSCRIBED_CHANNELS entries that are gone or now have a subscriber: delete them').toEqual([]);
  });
});
