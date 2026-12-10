import { describe, expect, it } from 'vitest';
import viteConfigSource from '../../vite.config.ts?raw';
import {
  annotatePureCreateCalls,
  splitGeneratedBindingsModule,
  virtualSymbolId,
} from '../../scripts/bindingsTreeShake';

const ALL_GENERATED_BINDINGS = import.meta.glob<string>(
  ['../../bindings/agent-overflow/app.ts', '../../bindings/agent-overflow/**/models.ts'],
  { query: '?raw', import: 'default', eager: true },
);

describe('annotatePureCreateCalls', () => {
  it('marks pure $Create factory calls and is idempotent', () => {
    const input = [
      'const $$createType0 = $Create.Array(Foo.createFrom);',
      'const $$createType1 = $Create.Nullable($$createType0);',
      'const $$createType2 = $Create.Map($Create.Any, $$createType1);',
      'const $$createType3 = $Create.Struct({ a: $Create.ByteSlice });',
    ].join('\n');
    const once = annotatePureCreateCalls(input);
    expect(once).toContain('/*@__PURE__*/ $Create.Array(');
    expect(once).toContain('/*@__PURE__*/ $Create.Nullable(');
    expect(once).toContain('/*@__PURE__*/ $Create.Map(');
    expect(once).toContain('/*@__PURE__*/ $Create.Struct(');
    expect(once).not.toContain('/*@__PURE__*/ $Create.Any');
    expect(annotatePureCreateCalls(once)).toBe(once);
  });
});

describe('splitGeneratedBindingsModule', () => {
  const resolveImport = (spec: string) => `/abs/bindings/${spec}`;

  it('splits app functions with only their needed runtime, namespace and transitive $$createType dependencies', () => {
    const src = `// generated
import { Call as $Call, CancellablePromise as $CancellablePromise, Create as $Create } from "@wailsio/runtime";
import * as app$0 from "./internal/app/models.js";
import * as unused$0 from "./internal/unused/models.js";

export function Ping(): $CancellablePromise<void> {
    return $Call.ByID(1);
}

export function ListFoos(): $CancellablePromise<app$0.Foo[]> {
    return $Call.ByID(2).then(($result: any) => {
        return $$createType1($result);
    });
}

const $$createType0 = app$0.Foo.createFrom;
const $$createType1 = $Create.Array($$createType0);
const $$createType2 = unused$0.Bar.createFrom;
`;
    const result = splitGeneratedBindingsModule(src, '/abs/bindings/app.ts', resolveImport);
    expect(result).not.toBeNull();
    expect(result!.symbolCount).toBe(2);

    const pingId = virtualSymbolId('/abs/bindings/app.ts', 'Ping');
    const pingCode = result!.modules.get(pingId)!;
    expect(pingCode).toContain('@wailsio/runtime');
    expect(pingCode).not.toContain('app$0');
    expect(pingCode).not.toContain('unused$0');
    expect(pingCode).not.toContain('$$createType');

    const listId = virtualSymbolId('/abs/bindings/app.ts', 'ListFoos');
    const listCode = result!.modules.get(listId)!;
    expect(listCode).toContain('@wailsio/runtime');
    expect(listCode).toContain('import * as app$0 from "/abs/bindings/./internal/app/models.js";');
    expect(listCode).not.toContain('unused$0');
    expect(listCode).toContain('const $$createType0 = app$0.Foo.createFrom;');
    expect(listCode).toContain('const $$createType1 = /*@__PURE__*/ $Create.Array($$createType0);');
    expect(listCode).not.toContain('$$createType2');
  });

  it('handles semicolon-terminated enums, merged const+type aliases, pure types and sibling class refs', () => {
    const src = `import { Create as $Create } from "@wailsio/runtime";
import * as ext$0 from "../ext/models.js";

export enum Phase {
    $zero = "",
    Active = "active",
};

export class Leaf {
    "name": string;
    constructor($$source: Partial<Leaf> = {}) {
        Object.assign(this, $$source);
    }
    static createFrom($$source: any = {}): Leaf {
        return new Leaf($$source);
    }
}

export class Container {
    "phase": Phase;
    "leaves": Leaf[];
    constructor($$source: Partial<Container> = {}) {
        Object.assign(this, $$source);
    }
    static createFrom($$source: any = {}): Container {
        const $$createField1_0 = $$createType1;
        $$source["leaves"] = $$createField1_0($$source["leaves"]);
        return new Container($$source);
    }
}

export const Alias = ext$0.Item;
export type Alias = ext$0.Item;
export type PureType = string;

const $$createType0 = Leaf.createFrom;
const $$createType1 = $Create.Array($$createType0);
`;
    const result = splitGeneratedBindingsModule(src, '/abs/bindings/models.ts', resolveImport);
    expect(result).not.toBeNull();
    expect(result!.symbolCount).toBe(4);
    expect(result!.barrelCode).toContain('export { Phase }');
    expect(result!.barrelCode).toContain('export { Leaf }');
    expect(result!.barrelCode).toContain('export { Container }');
    expect(result!.barrelCode).toContain('export { Alias }');
    expect(result!.barrelCode).toContain('export type PureType = string;');

    const containerCode = result!.modules.get(virtualSymbolId('/abs/bindings/models.ts', 'Container'))!;
    expect(containerCode).toContain(`import { Leaf } from ${JSON.stringify(virtualSymbolId('/abs/bindings/models.ts', 'Leaf'))};`);
    expect(containerCode).toContain(`import { Phase } from ${JSON.stringify(virtualSymbolId('/abs/bindings/models.ts', 'Phase'))};`);
    expect(containerCode).toContain('const $$createType0 = Leaf.createFrom;');
    expect(containerCode).toContain('const $$createType1 = /*@__PURE__*/ $Create.Array($$createType0);');
    expect(containerCode).not.toContain('ext$0');
  });

  it('allows self-recursive classes in one virtual module but falls back to null on mutual sibling cycles', () => {
    const selfRecursive = `import { Create as $Create } from "@wailsio/runtime";

export class TreeNode {
    "children"?: TreeNode[];
    constructor($$source: Partial<TreeNode> = {}) {
        Object.assign(this, $$source);
    }
    static createFrom($$source: any = {}): TreeNode {
        const $$createField0_0 = $$createType1;
        if ("children" in $$source) {
            $$source["children"] = $$createField0_0($$source["children"]);
        }
        return new TreeNode($$source);
    }
}

const $$createType0 = TreeNode.createFrom;
const $$createType1 = $Create.Array($$createType0);
`;
    const selfResult = splitGeneratedBindingsModule(selfRecursive, '/abs/bindings/tree.ts', resolveImport);
    expect(selfResult).not.toBeNull();
    expect(selfResult!.symbolCount).toBe(1);

    const mutualCycle = `import { Create as $Create } from "@wailsio/runtime";

export class NodeA {
    "b"?: NodeB | null;
    constructor($$source: Partial<NodeA> = {}) {
        Object.assign(this, $$source);
    }
    static createFrom($$source: any = {}): NodeA {
        const $$createField0_0 = $$createType1;
        if ("b" in $$source) {
            $$source["b"] = $$createField0_0($$source["b"]);
        }
        return new NodeA($$source);
    }
}

export class NodeB {
    "a"?: NodeA | null;
    constructor($$source: Partial<NodeB> = {}) {
        Object.assign(this, $$source);
    }
    static createFrom($$source: any = {}): NodeB {
        const $$createField0_0 = $$createType3;
        if ("a" in $$source) {
            $$source["a"] = $$createField0_0($$source["a"]);
        }
        return new NodeB($$source);
    }
}

const $$createType0 = NodeB.createFrom;
const $$createType1 = $Create.Nullable($$createType0);
const $$createType2 = NodeA.createFrom;
const $$createType3 = $Create.Nullable($$createType2);
`;
    expect(splitGeneratedBindingsModule(mutualCycle, '/abs/bindings/cycle.ts', resolveImport)).toBeNull();
  });

  it('falls back safely to null on unrecognized top-level statements', () => {
    const src = 'console.log("side effect");\nexport function Foo() {}\n';
    expect(splitGeneratedBindingsModule(src, '/abs/bindings/app.ts', resolveImport)).toBeNull();
  });

  it('splits every real generated bindings file cleanly without missing symbols or unresolved helpers', () => {
    const entries = Object.entries(ALL_GENERATED_BINDINGS).sort(([a], [b]) => a.localeCompare(b));
    expect(entries.length).toBeGreaterThanOrEqual(57);

    for (const [relPath, source] of entries) {
      const fakePath = `/abs/${relPath.replace(/^\.\.\/\.\.\//, '')}`;
      const result = splitGeneratedBindingsModule(source, fakePath, resolveImport);
      expect(result, `${relPath} must split cleanly without falling back`).not.toBeNull();

      // Every exported value declaration in the source appears in the barrel.
      const expectedValueSymbols = new Set<string>();
      for (const m of source.matchAll(/^export (?:function|class|enum|const) ([A-Za-z_$][A-Za-z0-9_$]*)\b/gm)) {
        expectedValueSymbols.add(m[1]!);
      }
      expect(result!.symbolCount, `${relPath} symbol count`).toBe(expectedValueSymbols.size);
      for (const sym of expectedValueSymbols) {
        expect(result!.barrelCode, `${relPath} barrel exports ${sym}`).toContain(`export { ${sym} }`);
      }

      // Every virtual module referencing $Call, $Create or $$createTypeN declares or imports it.
      for (const [vid, code] of result!.modules) {
        if (code.includes('$Call.')) {
          expect(code, `${vid} must import $Call`).toContain('@wailsio/runtime');
        }
        if (code.includes('$Create.')) {
          expect(code, `${vid} must import $Create`).toContain('@wailsio/runtime');
        }
        for (const ctRef of code.matchAll(/\$\$createType\d+/g)) {
          expect(code, `${vid} must define ${ctRef[0]}`).toContain(`const ${ctRef[0]} = `);
        }
      }
    }
  });
});

it('installs bindingsTreeShakePlugin in vite.config.ts', () => {
  expect(viteConfigSource).toContain('bindingsTreeShakePlugin(');
});
