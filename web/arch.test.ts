import fs from 'node:fs';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import ts from 'typescript';
import { describe, expect, it } from 'vitest';

const rootDir = path.dirname(fileURLToPath(import.meta.url));
const srcDir = path.join(rootDir, 'src');

const FORBIDDEN_DIRS = new Set([
  'common',
  'shared',
  'util',
  'utils',
  'helper',
  'helpers',
  'misc',
  'model',
  'models',
  'orchestrator',
]);

// Shared stateless UI primitive modules inside components/ that sibling views may import.
const SHARED_COMPONENT_LEAVES = new Set(['Icons', 'MessageParts']);
// Public narrow exit gate for src/api/: outside callers must go through api/client or api/types (never api/parse).
const ALLOWED_API_EXPORTS = new Set(['api/client', 'api/types']);

function walkSourceFiles(dir: string): string[] {
  const out: string[] = [];
  for (const entry of fs.readdirSync(dir, { withFileTypes: true })) {
    const full = path.join(dir, entry.name);
    if (entry.isDirectory()) {
      out.push(...walkSourceFiles(full));
    } else if (entry.name.endsWith('.ts') || entry.name.endsWith('.tsx')) {
      out.push(full);
    }
  }
  return out;
}

function collectDirs(dir: string): string[] {
  const out: string[] = [];
  for (const entry of fs.readdirSync(dir, { withFileTypes: true })) {
    if (entry.isDirectory()) {
      const full = path.join(dir, entry.name);
      out.push(full, ...collectDirs(full));
    }
  }
  return out;
}

function layerOf(relSlash: string): 'main' | 'components' | 'logic' | 'api' | 'root' {
  if (relSlash === 'main.tsx' || relSlash === 'main') return 'main';
  if (relSlash === 'components' || relSlash.startsWith('components/')) return 'components';
  if (relSlash === 'logic' || relSlash.startsWith('logic/')) return 'logic';
  if (relSlash === 'api' || relSlash.startsWith('api/')) return 'api';
  return 'root';
}

function unwrapParens(expr: ts.Expression): ts.Expression {
  let cur = expr;
  while (ts.isParenthesizedExpression(cur)) {
    cur = cur.expression;
  }
  return cur;
}

describe('TypeScript frontend architecture & anti-patch AST guard', () => {
  it('enforces single-direction DAG, bans grab-bag directories, and blocks anti-patch escape hatches', () => {
    const violations: string[] = [];

    for (const dir of collectDirs(srcDir)) {
      const base = path.basename(dir).toLowerCase();
      if (FORBIDDEN_DIRS.has(base)) {
        violations.push(`${path.relative(srcDir, dir)}: forbidden grab-bag directory`);
      }
    }

    const files = walkSourceFiles(srcDir);
    for (const file of files) {
      const rel = path.relative(srcDir, file).replace(/\\/g, '/');
      const isTest = rel.endsWith('.test.ts') || rel.endsWith('.test.tsx');
      const text = fs.readFileSync(file, 'utf8');
      const kind = file.endsWith('.tsx') ? ts.ScriptKind.TSX : ts.ScriptKind.TS;
      const sf = ts.createSourceFile(file, text, ts.ScriptTarget.ES2022, true, kind);
      const fromLayer = layerOf(rel);
      const fromBase = path.basename(rel).replace(/\.(tsx|ts)$/, '');

      const lines = text.split(/\r?\n/);
      lines.forEach((line: string, idx: number) => {
        if (/@ts-ignore|@ts-expect-error|eslint-disable/.test(line)) {
          violations.push(`${rel}:${idx + 1}: forbidden lint/type suppression comment`);
        }
      });

      const checkRelativeModuleEdge = (spec: string, line: number) => {
        if (isTest || !spec.startsWith('.')) return;
        const resolved = path.resolve(path.dirname(file), spec);
        const targetRel = path.relative(srcDir, resolved).replace(/\\/g, '/');
        const targetLayer = layerOf(targetRel);
        const targetBase = path.basename(targetRel).replace(/\.(tsx|ts)$/, '');

        if (targetLayer === 'main' && fromLayer !== 'main') {
          violations.push(`${rel}:${line}: ${fromLayer}/ must not import main (${spec})`);
        }
        const targetNoExt = targetRel.replace(/\.(tsx|ts)$/, '');
        if (targetLayer === 'api' && fromLayer !== 'api' && !ALLOWED_API_EXPORTS.has(targetNoExt)) {
          violations.push(
            `${rel}:${line}: ${fromLayer}/ must only import api/client or api/types (${spec})`,
          );
        }
        if (fromLayer === 'api' && (targetLayer === 'logic' || targetLayer === 'components')) {
          violations.push(`${rel}:${line}: api/ must not import ${targetLayer}/ (${spec})`);
        }
        if (fromLayer === 'logic' && targetLayer === 'components') {
          violations.push(`${rel}:${line}: logic/ must not import components/ (${spec})`);
        }
        if (
          fromLayer === 'components' &&
          targetLayer === 'components' &&
          fromBase !== 'App' &&
          !SHARED_COMPONENT_LEAVES.has(targetBase)
        ) {
          violations.push(`${rel}:${line}: peer view components must not cross-import (${spec})`);
        }
      };

      const visit = (node: ts.Node) => {
        const line = sf.getLineAndCharacterOfPosition(node.getStart(sf)).line + 1;

        // 1. Import / re-export / dynamic import direction DAG check
        if (ts.isImportDeclaration(node) && ts.isStringLiteral(node.moduleSpecifier)) {
          checkRelativeModuleEdge(node.moduleSpecifier.text, line);
        }
        if (
          ts.isExportDeclaration(node) &&
          node.moduleSpecifier &&
          ts.isStringLiteral(node.moduleSpecifier)
        ) {
          checkRelativeModuleEdge(node.moduleSpecifier.text, line);
        }
        if (
          ts.isCallExpression(node) &&
          node.expression.kind === ts.SyntaxKind.ImportKeyword &&
          node.arguments.length > 0
        ) {
          const arg0 = node.arguments[0];
          if (arg0 && ts.isStringLiteral(arg0)) {
            checkRelativeModuleEdge(arg0.text, line);
          }
        }

        if (!isTest) {
          // 2. Ban explicit `any`
          if (node.kind === ts.SyntaxKind.AnyKeyword) {
            violations.push(`${rel}:${line}: explicit 'any' is forbidden`);
          }

          // 3. Ban non-null assertion `!`
          if (ts.isNonNullExpression(node)) {
            violations.push(`${rel}:${line}: non-null assertion '!' is forbidden`);
          }

          // 4. Ban double cast `as unknown as T` (including parenthesized forms)
          if (ts.isAsExpression(node)) {
            const inner = unwrapParens(node.expression);
            if (
              ts.isAsExpression(inner) &&
              inner.type.kind === ts.SyntaxKind.UnknownKeyword
            ) {
              violations.push(`${rel}:${line}: double cast 'as unknown as T' is forbidden`);
            }
          }

          // 5. Ban dangerouslySetInnerHTML in AST (JSX attributes or property accesses)
          if (ts.isIdentifier(node) && node.text === 'dangerouslySetInnerHTML') {
            violations.push(`${rel}:${line}: dangerouslySetInnerHTML is forbidden`);
          }

          // 6. Ban empty catch blocks
          if (ts.isCatchClause(node) && node.block.statements.length === 0) {
            violations.push(`${rel}:${line}: empty catch block is forbidden`);
          }

          // 7. Ban `| string` escape hatches on protocol union types in api/types.ts
          if (rel === 'api/types.ts' && ts.isUnionTypeNode(node)) {
            const hasEnumBranch = node.types.some(
              (t) =>
                (ts.isLiteralTypeNode(t) && ts.isStringLiteral(t.literal)) ||
                ts.isTypeReferenceNode(t),
            );
            const hasRawString = node.types.some((t) => t.kind === ts.SyntaxKind.StringKeyword);
            if (hasEnumBranch && hasRawString) {
              violations.push(
                `${rel}:${line}: protocol union type must not include '| string' escape hatch`,
              );
            }
          }
        }

        ts.forEachChild(node, visit);
      };

      visit(sf);
    }

    expect(violations).toEqual([]);
  });
});
