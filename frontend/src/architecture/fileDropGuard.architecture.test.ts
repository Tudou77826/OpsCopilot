import fs from 'node:fs';
import path from 'node:path';
import { describe, expect, it } from 'vitest';

const REPO_ROOT = path.resolve(__dirname, '..', '..', '..');

const SCAN_ROOTS = [
  path.join(REPO_ROOT, 'frontend', 'src'),
  path.join(REPO_ROOT, 'frontend-shell', 'src'),
];

/**
 * 唯一允许向 window/document 注册全局 dragover / drop 拦截的文件：
 * - globalFileDropGuard.tsx：应用级防 WebView2 默认导航/下载守卫（仅 preventDefault，不 stopPropagation）；
 * - FlexLayoutAdapter.tsx：兜底清理 flexlayout-react 0.9.x 静态 dragState 泄漏（不 preventDefault，不 stopPropagation）。
 */
const GLOBAL_DRAG_LISTENER_ALLOWLIST = new Set([
  'frontend-shell/src/ui/filetransfer/globalFileDropGuard.tsx',
  'frontend-shell/src/ui/FlexLayout/FlexLayoutAdapter.tsx',
]);

function collectSourceFiles(dir: string, out: string[] = []): string[] {
  if (!fs.existsSync(dir)) return out;
  for (const entry of fs.readdirSync(dir, { withFileTypes: true })) {
    const full = path.join(dir, entry.name);
    if (entry.isDirectory()) {
      if (entry.name === 'node_modules' || entry.name === 'dist') continue;
      collectSourceFiles(full, out);
    } else if (/\.(ts|tsx|js|jsx)$/.test(entry.name)) {
      if (/\.(test|spec)\.(ts|tsx|js|jsx)$/.test(entry.name) || entry.name.endsWith('.d.ts')) {
        continue;
      }
      out.push(full);
    }
  }
  return out;
}

function stripCommentsPreserveLines(source: string): string {
  return source
    .replace(/\/\*[\s\S]*?\*\//g, (m) => m.replace(/[^\n]/g, ' '))
    .replace(/(^|[^:\\])\/\/[^\n]*/g, (m, prefix) => prefix + ' '.repeat(m.length - prefix.length));
}

describe('Architecture: global file drop guard & drag isolation (Issue #84)', () => {
  it('mounts <GlobalFileDropGuard /> in both desktop and shell dev entrypoints', () => {
    const entrypoints = [
      path.join(REPO_ROOT, 'frontend', 'src', 'main.tsx'),
      path.join(REPO_ROOT, 'frontend-shell', 'src', 'dev', 'main.tsx'),
    ];

    for (const entry of entrypoints) {
      const content = fs.readFileSync(entry, 'utf8');
      expect(content, `${path.relative(REPO_ROOT, entry)} 必须挂载 <GlobalFileDropGuard />`).toMatch(
        /<GlobalFileDropGuard\b/,
      );
    }
  });

  it('forbids business components from registering global document/window dragover or drop listeners', () => {
    const violations: string[] = [];
    const globalDragListenerRe =
      /\b(?:document|window)\s*\.\s*addEventListener\s*\(\s*['"](?:dragover|drop)['"]/g;

    for (const root of SCAN_ROOTS) {
      for (const file of collectSourceFiles(root)) {
        const rel = path.relative(REPO_ROOT, file).replace(/\\/g, '/');
        if (GLOBAL_DRAG_LISTENER_ALLOWLIST.has(rel)) continue;

        const cleaned = stripCommentsPreserveLines(fs.readFileSync(file, 'utf8'));
        const lines = cleaned.split(/\r?\n/);

        lines.forEach((line, idx) => {
          globalDragListenerRe.lastIndex = 0;
          let match: RegExpExecArray | null;
          while ((match = globalDragListenerRe.exec(line)) !== null) {
            violations.push(`${rel}:${idx + 1} -> ${match[0]}`);
          }
        });
      }
    }

    expect(
      violations,
      '禁止业务组件私自绑定全局 document/window dragover/drop 监听（应由应用根入口的 GlobalFileDropGuard 统一接管）：\n' +
        violations.join('\n'),
    ).toEqual([]);
  });

  it('ensures GlobalFileDropGuard never calls stopPropagation() so managed drop panes and Wails OnFileDrop keep working', () => {
    const guardPath = path.join(REPO_ROOT, 'frontend-shell', 'src', 'ui', 'filetransfer', 'globalFileDropGuard.tsx');
    const cleaned = stripCommentsPreserveLines(fs.readFileSync(guardPath, 'utf8'));
    expect(cleaned).not.toMatch(/\bstopPropagation\s*\(/);
    expect(cleaned).not.toMatch(/\bstopImmediatePropagation\s*\(/);
  });

  it('ensures FlexLayoutAdapter clears leaked flexlayout static dragState on window capture dragend/dragenter', () => {
    const adapterPath = path.join(REPO_ROOT, 'frontend-shell', 'src', 'ui', 'FlexLayout', 'FlexLayoutAdapter.tsx');
    const cleaned = stripCommentsPreserveLines(fs.readFileSync(adapterPath, 'utf8'));
    expect(cleaned).toMatch(/clearFlexLayoutDragState/);
    expect(cleaned).toMatch(/window\.addEventListener\(\s*['"]dragend['"]/);
    expect(cleaned).toMatch(/window\.addEventListener\(\s*['"]dragenter['"]/);
  });
});
