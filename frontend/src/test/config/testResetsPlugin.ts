// Registers each module that has a between-test reset with the test reset
// registry when the module loads (testResets.ts says what runs); every other
// source module tells the registry when it has loaded. The line
// is appended to the module's test transform only: product code carries no
// hook, and the line imports nothing, so a module gains no import-graph
// edge to the test setup and a test file selects only what it imports.
//
// A source module's top level is also bracketed for the `unit` runner
// (sharedWorker.ts), which charges what it installs to the worker rather
// than to the file open when it loaded. Vite hoists the module's imports
// above the opening call, so the bracket holds its own statements only.
// The opening call shares the module's first line, so stack line numbers
// do not move.
//
// A worker or page evaluates a helper module once, so the transform refuses
// one that registers a test hook at its top level (refuseTopLevelHooks).
//
// Svelte's runtime latches its delegated-event slot until a timer it sets
// clears it. Charged to the file that clicked, or faked by its test, that
// timer would be dropped and the latch would hold the last clicked element
// for the worker; the timer takes the worker's own setTimeout instead.
import { posix, relative, sep } from 'node:path';
import { parseAst, type Plugin } from 'vite';
import { MODULE_LOAD_KEY, WORKER_TIMEOUT_KEY } from './sharedWorkerKeys.ts';
import { RESET_NAME, RESET_REGISTRY_KEY, RESTART_SUFFIX, stepExports, WIRE_NAME } from './testResets.ts';

type Node = { type: string; [key: string]: unknown };

const TEST_FILE = /\.(?:test|spec|fixture)\.[tj]s$|\.manual\.ts$/;
// What testResets.ts names, read once: every transformed module looks
// itself up here.
const STEPS = stepExports();
const RESET_TEXT = /(?:reset|clear)\w*ForTest|\bcreateStore\b|\bwire[A-Z]/;
const MISNAMED_RESET = /^(?:__)?(?:reset|clear)\w*ForTests$/;
// The module that exports createStore: its key, and the end of an aliased
// (non-relative) path to it.
const STORE_KEY = /^src\/lib\/utils\/store\.svelte(?:\.ts)?$/;
const STORE_ALIASED = /\/utils\/store\.svelte(?:\.ts)?$/;

/** Whether `source`, imported by the module `key`, is the store module. */
function importsStore(key: string, source: string): boolean {
  if (!source.startsWith('.')) return STORE_ALIASED.test(source);
  return STORE_KEY.test(posix.join(posix.dirname(key), source));
}

/** The module key testResets.ts names a module by, or null for a module
 * that is never registered. */
export function moduleKey(root: string, file: string): string | null {
  const packaged = file.lastIndexOf('/node_modules/');
  if (packaged >= 0) return file.slice(packaged + '/node_modules/'.length);
  const path = relative(root, file).split(sep).join('/');
  if (!path.startsWith('src/') || TEST_FILE.test(path)) return null;
  return path;
}

function functionOf(node: Node | undefined, declared: Map<string, Node>, name: string, seen = new Set<string>()): Node {
  if (node?.type === 'FunctionDeclaration' || node?.type === 'FunctionExpression' || node?.type === 'ArrowFunctionExpression') return node;
  if (node?.type === 'Identifier' && !seen.has(node.name as string)) {
    seen.add(node.name as string);
    return functionOf(declared.get(node.name as string), declared, name, seen);
  }
  throw new Error(`cannot tell whether ${name} takes an argument: declare it as a function`);
}

function requiresArgument(fn: Node): boolean {
  return (fn.params as Node[]).some((param) => param.type !== 'AssignmentPattern' && param.type !== 'RestElement');
}

/** The line that runs `call` on the registry, failing when it is missing. */
function registryLine(key: string, call: string, before = ''): string {
  const missing = `the test reset registry is not installed: the setup file must import src/test/resetRegistry.ts before ${key} loads`;
  const guard = before === '' ? '' : `\n  ${before}`;
  return `
;{${guard}
  const registry = globalThis[Symbol.for(${JSON.stringify(RESET_REGISTRY_KEY)})];
  if (registry === undefined) throw new Error(${JSON.stringify(missing)});
  registry.${call};
}
`;
}

/** Every identifier a declaration's binding pattern binds. */
function boundNames(id: Node, out: string[] = []): string[] {
  switch (id.type) {
    case 'Identifier':
      out.push(id.name as string);
      break;
    case 'ObjectPattern':
      for (const property of id.properties as Node[]) boundNames((property.type === 'RestElement' ? property.argument : property.value) as Node, out);
      break;
    case 'ArrayPattern':
      for (const element of id.elements as (Node | null)[]) if (element) boundNames(element, out);
      break;
    case 'AssignmentPattern':
      boundNames(id.left as Node, out);
      break;
    case 'RestElement':
      boundNames(id.argument as Node, out);
      break;
  }
  return out;
}

/** Whether `init` calls createStore, through `factories` (its local names)
 * or `namespaces` (namespace imports of its module). */
function callsCreateStore(init: Node | null | undefined, factories: Set<string>, namespaces: Set<string>): boolean {
  if (init?.type !== 'CallExpression') return false;
  const callee = init.callee as Node;
  if (callee.type === 'Identifier') return factories.has(callee.name as string);
  if (callee.type !== 'MemberExpression' || callee.computed) return false;
  const object = callee.object as Node;
  const property = callee.property as Node;
  return object.type === 'Identifier' && namespaces.has(object.name as string) && property.name === 'createStore';
}

// Nodes that run later than module load: function bodies and a class's
// instance fields. Static fields and static blocks run as the class loads.
const FUNCTIONS = new Set(['FunctionDeclaration', 'FunctionExpression', 'ArrowFunctionExpression']);
const deferred = (node: Node): boolean => FUNCTIONS.has(node.type) || (node.type === 'PropertyDefinition' && node.static !== true);

/** The nodes of `node` that run at module load and satisfy `match`. */
function atModuleLoad(node: unknown, match: (node: Node) => boolean, out: Node[] = []): Node[] {
  if (Array.isArray(node)) {
    for (const child of node) atModuleLoad(child, match, out);
  } else if (node !== null && typeof node === 'object' && typeof (node as Node).type === 'string' && !deferred(node as Node)) {
    if (match(node as Node)) out.push(node as Node);
    for (const value of Object.values(node)) if (value !== null && typeof value === 'object') atModuleLoad(value, match, out);
  }
  return out;
}

export type CalledByName = {
  /** What runs after every test, by registered name: stores first. */
  auto: string[];
  /** Exported name to local binding: the reset exports that run by name
   * and the exports a step names. knip exempts exactly these. */
  passed: Map<string, string>;
  /** Registered name to the reset of a top-level `createStore()` binding
   * that runs between tests or that a step names. */
  stores: Map<string, string>;
  /** The module's own exported bindings, which keep its registration alive
   * (resetRegistry.ts); empty when it registers no store. */
  owners: string[];
  /** The wiring exports, which run as the module loads and before every test. */
  wires: string[];
};

/** What the registry calls in `code`, the transformed module `key`: each
 * top-level `const x = createStore()` registers `x.reset` under the name
 * `x`; each reset-named export with a local binding that takes no required
 * argument runs by name. testResets.ts may name either kind; what it names
 * does not run by name, and a step passes it to its `run`. */
export function calledByName(key: string, code: string): CalledByName {
  const named = STEPS.get(key);
  const steps = named ?? new Set<string>();
  const packaged = !key.startsWith('src/');
  const none: CalledByName = { auto: [], passed: new Map(), stores: new Map(), owners: [], wires: [] };
  if (named === undefined && (packaged || !RESET_TEXT.test(code))) return none;
  const program = parseAst(code) as unknown as { body: Node[] };
  // Top-level bindings: the function or initializer each name is bound to.
  const declared = new Map<string, Node>();
  // Exported name to local name, for exports with a local binding.
  const exported = new Map<string, string>();
  // Exported locals, including destructured ones.
  const exportedLocals = new Set<string>();
  const imported = new Set<string>();
  const factories = new Set<string>();
  const namespaces = new Set<string>();
  const storeBindings: string[] = [];
  const storeInits = new Set<Node>();
  for (const statement of program.body) {
    if (statement.type === 'ImportDeclaration') {
      const fromStore = importsStore(key, (statement.source as Node).value as string);
      for (const specifier of statement.specifiers as Node[]) {
        const local = (specifier.local as Node).name as string;
        imported.add(local);
        if (!fromStore) continue;
        if (specifier.type === 'ImportNamespaceSpecifier') namespaces.add(local);
        else if (specifier.type === 'ImportSpecifier' && ((specifier.imported as Node).name ?? (specifier.imported as Node).value) === 'createStore') factories.add(local);
      }
      continue;
    }
    const declaration = (statement.type === 'ExportNamedDeclaration' ? statement.declaration : statement) as Node | null;
    const isExported = statement !== declaration;
    if (declaration?.type === 'FunctionDeclaration' || declaration?.type === 'ClassDeclaration') {
      const name = (declaration.id as Node).name as string;
      declared.set(name, declaration);
      if (isExported) {
        exported.set(name, name);
        exportedLocals.add(name);
      }
    } else if (declaration?.type === 'VariableDeclaration') {
      for (const declarator of declaration.declarations as Node[]) {
        const id = declarator.id as Node;
        if (isExported) for (const name of boundNames(id)) exportedLocals.add(name);
        if (id.type !== 'Identifier') continue;
        declared.set(id.name as string, declarator.init as Node);
        if (isExported) exported.set(id.name as string, id.name as string);
        if (declaration.kind === 'const' && callsCreateStore(declarator.init as Node, factories, namespaces)) {
          storeBindings.push(id.name as string);
          storeInits.add(declarator.init as Node);
        }
      }
    } else if (statement.type === 'ExportDefaultDeclaration') {
      const value = statement.declaration as Node;
      const name = value.type === 'Identifier' ? value.name : (value.id as Node | null | undefined)?.name;
      if (typeof name === 'string') exportedLocals.add(name);
    }
    if (statement.type === 'ExportNamedDeclaration' && statement.source == null) {
      for (const specifier of statement.specifiers as Node[]) {
        const local = specifier.local as Node;
        const name = specifier.exported as Node;
        exported.set((name.name ?? name.value) as string, local.name as string);
        exportedLocals.add(local.name as string);
      }
    }
  }
  if (factories.size > 0 || namespaces.size > 0) {
    const unbound = atModuleLoad(program.body, (node) => callsCreateStore(node, factories, namespaces) && !storeInits.has(node));
    if (unbound.length > 0) {
      throw new Error(`${key} calls createStore() at module load other than as \`const store = createStore()\`; bind the store alone that way (passing \`store\` on to a factory) so the test transform resets it between tests`);
    }
  }
  for (const name of named ?? []) {
    if (!exported.has(name) && !storeBindings.includes(name)) throw new Error(`testResets.ts names ${name} in ${key}, which does not export it`);
  }
  const stores = new Map(storeBindings.map((name) => [name, `${name}.reset`]));
  if (!packaged) {
    for (const name of exported.keys()) {
      if (MISNAMED_RESET.test(name) && !named?.has(name)) {
        throw new Error(`${key} exports ${name}, which misses the between-test reset name pattern: rename it to singular ...ForTest so the test reset registry runs it`);
      }
    }
  }
  const resets = packaged ? [] : [...exported.keys()].filter((name) => RESET_NAME.test(name));
  const autoResets = resets.filter((name) =>
    !named?.has(name) && !requiresArgument(functionOf(declared.get(exported.get(name)!), declared, name)));
  const auto = [...storeBindings.filter((name) => !named?.has(name)), ...autoResets];
  const wires = packaged ? [] : [...exported.keys()].filter((name) => WIRE_NAME.test(name) && !named?.has(name));
  for (const name of wires) {
    const local = exported.get(name)!;
    if (local !== name || declared.get(local)?.type !== 'FunctionDeclaration') {
      throw new Error(`${key} exports ${name}, a wiring, other than as \`export function ${name}()\`: declare it so, as lib/architecture.test.ts reads wirings (testResets.ts wiringExports)`);
    }
    if (requiresArgument(functionOf(declared.get(local), declared, name))) {
      throw new Error(`${key} exports ${name}, a wiring the test reset registry installs before every test with no argument: take none`);
    }
  }
  const passed = new Map([...new Set([...autoResets, ...wires, ...steps])]
    .filter((name) => !stores.has(name))
    .map((name) => [name, exported.get(name)!]));
  const owners = stores.size === 0 ? [] : [...exportedLocals].filter((name) => !imported.has(name));
  if (stores.size > 0 && owners.length === 0) {
    throw new Error(`${key} has a createStore() binding but exports no binding of its own; its exports keep the store registered, so export a named function, class or value`);
  }
  return { auto, passed, stores, owners, wires };
}

/** The line to append to `code`, the transformed module `key`: its
 * registration, or for a source module with nothing to register a notice
 * that it finished loading (a POSTURE step that waited on it may now run).
 * Null for a package with nothing to register. */
export function registration(key: string, code: string): string | null {
  // Before the registry loads (the setup files' own imports) no POSTURE
  // step can be waiting, so the notice needs no registry.
  const settled = !key.startsWith('src/') ? null
    : `\n;globalThis[Symbol.for(${JSON.stringify(RESET_REGISTRY_KEY)})]?.settled();\n`;
  const { auto, passed, stores, owners, wires } = calledByName(key, code);
  if (passed.size === 0 && stores.size === 0) return settled;
  const restarts = [...stores.keys()].map((name) => [`${name}${RESTART_SUFFIX}`, `${name}.restart`] as const);
  const members = [...stores, ...restarts, ...passed].map(([name, local]) => `${JSON.stringify(name)}: ${local}`).join(', ');
  const owning = owners.length === 0 && wires.length === 0 ? '' : `, [${owners.join(', ')}]`;
  const wiring = wires.length === 0 ? '' : `, ${JSON.stringify(wires)}`;
  const lifetimeError = JSON.stringify(`${key} uses a store's lifetime at module load; the first reset releases what it holds and module code never runs again. Acquire on first use or in a startup function, and keep permanent load-time wiring off store.lifetime`);
  const lifetimeGuard = [...stores.keys()]
    .map((name) => `if (${name}.lifetime?.size > 0) throw new Error(${lifetimeError});`)
    .join('\n  ');
  return registryLine(key, `loaded(${JSON.stringify(key)}, { ${members} }, ${JSON.stringify(auto)}${owning}${wiring})`, lifetimeGuard);
}

const moduleLoad = (loading: boolean) => `;globalThis[Symbol.for(${JSON.stringify(MODULE_LOAD_KEY)})]?.(${loading});`;
const MODULE_LOAD_START = moduleLoad(true);
const MODULE_LOAD_END = `\n${moduleLoad(false)}\n`;

const SVELTE_EVENTS = 'svelte/src/internal/client/dom/elements/events.js';
/** `code`, Svelte's event module, with its one timer on the worker's own
 * setTimeout when the runner provides one. */
export function workerOwnedSvelteTimer(code: string): string {
  const calls = code.split('setTimeout(').length - 1;
  if (calls !== 1) throw new Error(`${SVELTE_EVENTS} calls setTimeout ${calls} times, expected the one that clears its event slot: update testResetsPlugin.ts for this Svelte`);
  return code.replace('setTimeout(', `(globalThis[Symbol.for(${JSON.stringify(WORKER_TIMEOUT_KEY)})] ?? setTimeout)(`);
}

// The browser project imports Svelte from Vite's dependency bundle. By the
// time normal transforms see it, events.js has already been combined.
export const prebundleSvelteTimer = {
  name: 'test-worker-svelte-event-slot',
  transform: {
    filter: { id: `**/node_modules/${SVELTE_EVENTS}` },
    handler: workerOwnedSvelteTimer,
  },
};

const HOOKS = new Set(['beforeEach', 'afterEach', 'beforeAll', 'afterAll']);
// A setup file runs again for each test file, and its hooks are that file's.
const SETUP_FILE = /^src\/test\/setup[^/]*\.ts$/;
const IMPORTS_VITEST = /\bfrom\s*['"]vitest['"]/;

/** Refuses a helper module that registers a test hook at its top level: a
 * worker or page evaluates it once, so only the first test file to import
 * it would get the hook. */
export function refuseTopLevelHooks(key: string, code: string): void {
  if (SETUP_FILE.test(key) || !IMPORTS_VITEST.test(code)) return;
  const program = parseAst(code) as unknown as { body: Node[] };
  const hooks = new Map<string, string>();
  const namespaces = new Set<string>();
  for (const statement of program.body) {
    if (statement.type !== 'ImportDeclaration' || (statement.source as Node).value !== 'vitest') continue;
    for (const specifier of statement.specifiers as Node[]) {
      const local = (specifier.local as Node).name as string;
      if (specifier.type === 'ImportNamespaceSpecifier') namespaces.add(local);
      const imported = specifier.type === 'ImportSpecifier' ? (specifier.imported as Node).name as string : '';
      if (HOOKS.has(imported)) hooks.set(local, imported);
    }
  }
  for (const call of atModuleLoad(program.body, (node) => node.type === 'CallExpression')) {
    const callee = call.callee as Node;
    const hook = callee.type === 'Identifier' ? hooks.get(callee.name as string)
      : callee.type === 'MemberExpression' && !callee.computed && (callee.object as Node).type === 'Identifier' && namespaces.has((callee.object as Node).name as string) && HOOKS.has((callee.property as Node).name as string)
        ? (callee.property as Node).name as string
        : undefined;
    if (hook !== undefined) {
      throw new Error(`${key} calls ${hook}() at its top level, which registers it only for the first test file to import the module in a worker or page: export a function that registers it, and call that from each test file`);
    }
  }
}

export function testResetsPlugin(root: string): Plugin {
  return {
    name: 'test-resets',
    enforce: 'post',
    transform(code, id) {
      if (id.includes('?')) return null;
      const key = moduleKey(root, id);
      if (key === null) return null;
      if (key === SVELTE_EVENTS) code = workerOwnedSvelteTimer(code);
      if (key.startsWith('src/')) refuseTopLevelHooks(key, code);
      const line = registration(key, code);
      if (!key.startsWith('src/')) return key === SVELTE_EVENTS || line !== null ? { code: code + (line ?? ''), map: null } : null;
      return { code: `${MODULE_LOAD_START}${code}${MODULE_LOAD_END}${line ?? ''}`, map: null };
    },
  };
}
