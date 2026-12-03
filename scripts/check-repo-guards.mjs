#!/usr/bin/env node
/**
 * 仓库级机械守卫（Repository Governance Guards）
 *
 * 将核心 Agent 自动化开发约束固化为可离线、零依赖的自动检查：
 * 1. 必需治理文档完整性；
 * 2. CLAUDE.md 同时注入 @AGENTS.md 与 @LESSONS.md；
 * 3. LESSONS.md 具备有效的 reviewed-through 审计水位线；
 * 4. 治理与设计文档中的相对 Markdown 链接不得断链；
 * 5. docs/subsystems/ 下每份子系统设计参考均已登记至 docs/subsystems/README.md；
 * 6. 触发 main 分支 push 的 CI 工作流不得设置无条件 cancel-in-progress: true。
 */

import fs from 'node:fs';
import path from 'node:path';
import { fileURLToPath } from 'node:url';

export const REQUIRED_FILES = [
  'CLAUDE.md',
  'AGENTS.md',
  'LESSONS.md',
  'docs/code-standards.md',
  'docs/subsystems/README.md',
  'docs/contributors.md',
  'docs/agent-operations.md',
  '.github/pull_request_template.md',
];

function readUtf8(filePath) {
  return fs.readFileSync(filePath, 'utf8').replace(/^\uFEFF/, '');
}

function toPosix(relPath) {
  return relPath.split(path.sep).join('/');
}

function collectMarkdownFiles(rootDir) {
  const results = [];
  const topLevel = [
    'README.md',
    'CLAUDE.md',
    'AGENTS.md',
    'LESSONS.md',
    '.github/pull_request_template.md',
  ];

  for (const rel of topLevel) {
    const abs = path.join(rootDir, rel);
    if (fs.existsSync(abs) && fs.statSync(abs).isFile()) {
      results.push(abs);
    }
  }

  const docsDir = path.join(rootDir, 'docs');
  if (fs.existsSync(docsDir) && fs.statSync(docsDir).isDirectory()) {
    walkMarkdown(docsDir, results);
  }

  return results.sort();
}

function walkMarkdown(dir, out) {
  const entries = fs.readdirSync(dir, { withFileTypes: true });
  for (const entry of entries) {
    if (entry.name.startsWith('.')) continue;
    const full = path.join(dir, entry.name);
    if (entry.isDirectory()) {
      walkMarkdown(full, out);
    } else if (entry.isFile() && entry.name.endsWith('.md')) {
      out.push(full);
    }
  }
}

function extractRelativeLinks(markdownText) {
  const links = [];
  const lines = markdownText.split(/\r?\n/);
  let fenceChar = null;
  let fenceLen = 0;

  for (let idx = 0; idx < lines.length; idx++) {
    const line = lines[idx];
    const fenceMatch = line.match(/^\s*(`{3,}|~{3,})/);
    if (fenceMatch) {
      const marker = fenceMatch[1];
      if (!fenceChar) {
        fenceChar = marker[0];
        fenceLen = marker.length;
        continue;
      }
      if (marker[0] === fenceChar && marker.length >= fenceLen && /^\s*(`{3,}|~{3,})\s*$/.test(line)) {
        fenceChar = null;
        fenceLen = 0;
        continue;
      }
    }
    if (fenceChar) continue;

    // 剔除行内代码片段，避免将示例代码中的 [text](path) 误判为文档链接
    const scrubbed = line.replace(/`[^`]*`/g, ' ');
    const linkRe = /!?\[[^\]]*\]\(([^)\s]+)(?:\s+"[^"]*")?\)/g;
    let m;
    while ((m = linkRe.exec(scrubbed)) !== null) {
      const rawTarget = m[1].trim();
      if (
        !rawTarget ||
        rawTarget.startsWith('#') ||
        rawTarget.startsWith('<') ||
        /^[a-zA-Z][a-zA-Z0-9+.-]*:/.test(rawTarget)
      ) {
        continue;
      }
      links.push({ line: idx + 1, target: rawTarget });
    }
  }

  return links;
}

export function checkRequiredFiles(rootDir) {
  const errors = [];
  for (const rel of REQUIRED_FILES) {
    const abs = path.join(rootDir, rel);
    if (!fs.existsSync(abs) || !fs.statSync(abs).isFile()) {
      errors.push(`missing required governance file: ${rel}`);
    }
  }
  return errors;
}

export function checkClaudeEntrypoint(rootDir) {
  const errors = [];
  const claudePath = path.join(rootDir, 'CLAUDE.md');
  if (!fs.existsSync(claudePath)) return errors;

  const lines = readUtf8(claudePath)
    .split(/\r?\n/)
    .map((l) => l.trim())
    .filter(Boolean);

  for (const ref of ['@AGENTS.md', '@LESSONS.md']) {
    if (!lines.includes(ref)) {
      errors.push(`CLAUDE.md must include "${ref}" so every coding agent loads it`);
    }
  }
  return errors;
}

export function checkLessonsWatermark(rootDir) {
  const errors = [];
  const lessonsPath = path.join(rootDir, 'LESSONS.md');
  if (!fs.existsSync(lessonsPath)) return errors;

  const firstLine = readUtf8(lessonsPath).split(/\r?\n/, 1)[0]?.trim() ?? '';
  if (!/^<!--\s*reviewed-through:\s*\S+.*-->$/.test(firstLine)) {
    errors.push(
      'LESSONS.md line 1 must declare an audit watermark like "<!-- reviewed-through: <sha> (...) -->"'
    );
  }
  return errors;
}

export function checkMarkdownLinks(rootDir) {
  const errors = [];
  const absRoot = path.resolve(rootDir);
  const mdFiles = collectMarkdownFiles(absRoot);

  for (const mdFile of mdFiles) {
    const relFile = toPosix(path.relative(absRoot, mdFile));
    const text = readUtf8(mdFile);
    for (const { line, target } of extractRelativeLinks(text)) {
      const withoutFragment = target.split('#')[0].split('?')[0];
      if (!withoutFragment) continue;

      let decoded = withoutFragment;
      try {
        decoded = decodeURIComponent(withoutFragment);
      } catch {
        errors.push(`${relFile}:${line}: malformed URI in link "${target}"`);
        continue;
      }

      const resolved = path.resolve(path.dirname(mdFile), decoded);
      const relResolved = path.relative(absRoot, resolved);
      if (relResolved.startsWith('..') || path.isAbsolute(relResolved)) {
        errors.push(`${relFile}:${line}: relative link escapes repository root ("${target}")`);
        continue;
      }

      if (!fs.existsSync(resolved)) {
        errors.push(`${relFile}:${line}: broken relative link "${target}"`);
      }
    }
  }

  return errors;
}

export function checkSubsystemsIndex(rootDir) {
  const errors = [];
  const subDir = path.join(rootDir, 'docs', 'subsystems');
  const readmePath = path.join(subDir, 'README.md');
  if (!fs.existsSync(subDir) || !fs.existsSync(readmePath)) return errors;

  const readmeLinks = new Set();
  for (const { target } of extractRelativeLinks(readUtf8(readmePath))) {
    const clean = target.split('#')[0].split('?')[0];
    if (!clean) continue;
    const resolved = path.resolve(subDir, clean);
    readmeLinks.add(toPosix(path.relative(subDir, resolved)));
  }

  const entries = fs.readdirSync(subDir, { withFileTypes: true });
  for (const entry of entries) {
    if (!entry.isFile() || !entry.name.endsWith('.md') || entry.name === 'README.md') {
      continue;
    }
    if (!readmeLinks.has(entry.name)) {
      errors.push(
        `docs/subsystems/${entry.name} is not indexed in docs/subsystems/README.md`
      );
    }
  }

  return errors;
}

export function checkWorkflowMainConcurrency(rootDir) {
  const errors = [];
  const wfDir = path.join(rootDir, '.github', 'workflows');
  if (!fs.existsSync(wfDir) || !fs.statSync(wfDir).isDirectory()) return errors;

  const entries = fs.readdirSync(wfDir, { withFileTypes: true });
  for (const entry of entries) {
    if (!entry.isFile() || !/\.ya?ml$/i.test(entry.name)) continue;
    const full = path.join(wfDir, entry.name);
    const rel = toPosix(path.relative(rootDir, full));
    const text = readUtf8(full);
    const uncommented = text
      .split(/\r?\n/)
      .filter((l) => !/^\s*#/.test(l))
      .join('\n');

    const triggersMainPush =
      /(?:^|\n)\s*push\s*:/m.test(uncommented) &&
      (/(?:branches\s*:\s*\[[^\]]*\bmain\b[^\]]*\])/m.test(uncommented) ||
        /(?:branches\s*:\s*\n(?:\s*-\s*[^\n]+\n)*\s*-\s*['"]?main['"]?\b)/m.test(uncommented) ||
        !/(?:^|\n)\s*branches(?:-ignore)?\s*:/m.test(uncommented));

    if (triggersMainPush && /(?:^|\n)\s*cancel-in-progress\s*:\s*true(?:\s|$)/m.test(uncommented)) {
      errors.push(
        `${rel}: workflows running on push to main must not set unconditional "cancel-in-progress: true" (use "\${{ github.ref != 'refs/heads/main' }}" or false)`
      );
    }
  }

  return errors;
}

export function checkRepo(rootDir) {
  return [
    ...checkRequiredFiles(rootDir),
    ...checkClaudeEntrypoint(rootDir),
    ...checkLessonsWatermark(rootDir),
    ...checkMarkdownLinks(rootDir),
    ...checkSubsystemsIndex(rootDir),
    ...checkWorkflowMainConcurrency(rootDir),
  ];
}

function isDirectRun() {
  if (!process.argv[1]) return false;
  const a = path.resolve(process.argv[1]);
  const b = path.resolve(fileURLToPath(import.meta.url));
  return process.platform === 'win32' ? a.toLowerCase() === b.toLowerCase() : a === b;
}

if (isDirectRun()) {
  const rootDir = path.resolve(process.argv[2] ?? path.join(path.dirname(fileURLToPath(import.meta.url)), '..'));
  const errors = checkRepo(rootDir);
  if (errors.length > 0) {
    console.error(`Repository guard checks failed (${errors.length}):`);
    for (const err of errors) {
      console.error(`  - ${err}`);
    }
    process.exit(1);
  }
  console.log(`Repository guard checks passed for ${rootDir}`);
}
