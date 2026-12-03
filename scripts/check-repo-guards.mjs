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
 * 6. 会在 push 到 main 时运行的 CI 工作流，cancel-in-progress 只能是 false 或引用 ref/事件的条件表达式。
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

function stripYamlComment(line) {
  let quote = null;
  for (let i = 0; i < line.length; i++) {
    const c = line[i];
    if (quote) {
      if (c === quote) quote = null;
      continue;
    }
    if (c === '"' || c === "'") {
      quote = c;
    } else if (c === '#' && (i === 0 || /\s/.test(line[i - 1]))) {
      return line.slice(0, i).trimEnd();
    }
  }
  return line.trimEnd();
}

function unquoteYaml(value) {
  const v = value.trim();
  if (v.length >= 2 && (v[0] === '"' || v[0] === "'") && v[v.length - 1] === v[0]) {
    return v.slice(1, -1);
  }
  return v;
}

function parseFlowList(value) {
  return value
    .trim()
    .replace(/^\[/, '')
    .replace(/\]$/, '')
    .split(',')
    .map(unquoteYaml)
    .filter(Boolean);
}

function yamlLines(text) {
  return text
    .split(/\r?\n/)
    .map(stripYamlComment)
    .filter((l) => l.trim() !== '')
    .map((l) => ({ indent: l.length - l.trimStart().length, text: l.trim() }));
}

/** 返回 lines[idx] 之后、缩进大于 parentIndent 的连续子行。 */
function childBlock(lines, idx, parentIndent) {
  const out = [];
  for (let i = idx + 1; i < lines.length && lines[i].indent > parentIndent; i++) {
    out.push(lines[i]);
  }
  return out;
}

/** 解析列表值：内联 flow list、内联标量，或子块中的 "- item"。 */
function readList(inline, children) {
  if (inline.startsWith('[')) return parseFlowList(inline);
  if (inline) return [unquoteYaml(inline)];
  return children.filter((l) => l.text.startsWith('-')).map((l) => unquoteYaml(l.text.slice(1)));
}

/** 读取 mapping 子块的直接子键（与第一子行同缩进）。 */
function directKeys(children) {
  const keys = new Map();
  if (children.length === 0) return keys;
  const indent = children[0].indent;
  children.forEach((line, i) => {
    if (line.indent !== indent) return;
    const m = line.text.match(/^(['"]?)([\w-]+)\1\s*:(.*)$/);
    if (!m) return;
    const nested = [];
    for (let j = i + 1; j < children.length && children[j].indent > indent; j++) nested.push(children[j]);
    keys.set(m[2], { inline: m[3].trim(), children: nested });
  });
  return keys;
}

function globToRegExp(pattern) {
  let re = '';
  for (let i = 0; i < pattern.length; i++) {
    const c = pattern[i];
    if (c === '*') {
      if (pattern[i + 1] === '*') {
        re += '.*';
        i++;
      } else {
        re += '[^/]*';
      }
    } else {
      re += c.replace(/[.+?^$|()[\]{}\\]/g, '\\$&');
    }
  }
  return new RegExp('^' + re + '$');
}

/** GitHub 分支过滤：按顺序求值，"!" 前缀的模式撤销此前的匹配。 */
function branchPatternsMatch(patterns, branch) {
  let matched = false;
  for (const p of patterns) {
    if (p.startsWith('!')) {
      if (globToRegExp(p.slice(1)).test(branch)) matched = false;
    } else if (globToRegExp(p).test(branch)) {
      matched = true;
    }
  }
  return matched;
}

function pushFiltersReachMain(filters) {
  if (filters.has('branches')) {
    const f = filters.get('branches');
    return branchPatternsMatch(readList(f.inline, f.children), 'main');
  }
  if (filters.has('branches-ignore')) {
    const f = filters.get('branches-ignore');
    return !branchPatternsMatch(readList(f.inline, f.children), 'main');
  }
  // 只声明 tags / tags-ignore 时，分支推送不会触发
  if (filters.has('tags') || filters.has('tags-ignore')) return false;
  return true;
}

/** 工作流是否会在 push 到 main 时运行（支持标量、flow list、block list、mapping 四种 on: 写法）。 */
export function workflowRunsOnMainPush(text) {
  const lines = yamlLines(text);
  const onKey = /^(['"]?)(on|true)\1\s*:/;
  const onIdx = lines.findIndex((l) => l.indent === 0 && onKey.test(l.text));
  if (onIdx === -1) return false;
  const inline = lines[onIdx].text.replace(onKey, '').trim();
  const children = childBlock(lines, onIdx, 0);

  if (inline.startsWith('[')) return parseFlowList(inline).includes('push');
  if (inline.startsWith('{')) return /(?:^|[{,\s])push\s*:/.test(inline);
  if (inline) return unquoteYaml(inline) === 'push';
  if (children.length > 0 && children[0].text.startsWith('-')) {
    return readList('', children).includes('push');
  }

  const events = directKeys(children);
  if (!events.has('push')) return false;
  const push = events.get('push');
  if (push.inline && !/^(\{\s*\}|null|~)$/.test(push.inline)) {
    // flow mapping 形式的过滤器无法可靠解析，保守地视为会触发 main
    return true;
  }
  return pushFiltersReachMain(directKeys(push.children));
}

/** cancel-in-progress 只允许 false，或引用 ref / 事件类型的条件表达式。 */
function isSafeCancelValue(raw) {
  const value = unquoteYaml(raw);
  if (value === 'false') return true;
  const expr = value.match(/^\$\{\{([\s\S]*)\}\}$/);
  return Boolean(expr && /github\.(ref|head_ref|base_ref|ref_name|event_name)\b/.test(expr[1]));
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
    if (!workflowRunsOnMainPush(text)) continue;

    for (const line of yamlLines(text)) {
      const m = line.text.match(/^cancel-in-progress\s*:(.*)$/);
      if (m && !isSafeCancelValue(m[1])) {
        errors.push(
          `${rel}: workflows running on push to main must not set "cancel-in-progress: ${m[1].trim()}" ` +
            `(use false or "\${{ github.ref != 'refs/heads/main' }}")`
        );
      }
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
