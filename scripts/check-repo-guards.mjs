#!/usr/bin/env node
/**
 * 仓库级机械守卫（Repository Governance Guards）
 *
 * 将核心 Agent 自动化开发约束固化为可离线、零依赖的自动检查：
 * 1. 必需治理文档完整性；
 * 2. CLAUDE.md 同时注入 @AGENTS.md 与 @LESSONS.md；
 * 3. LESSONS.md 第 1 行是 reviewed-through 审计水位线，且其中是 7–40 位十六进制提交 SHA（与夜间复盘共用 parseWatermark）；
 * 4. 治理与设计文档中的相对 Markdown 链接不得断链；
 * 5. docs/subsystems/ 下（含子目录）每份子系统设计参考均已登记至 docs/subsystems/README.md；
 * 6. 会在 push 到 main 时运行的 CI 工作流，cancel-in-progress 必须是 false，或在 push 到 main 的上下文中
 *    求值为假的表达式（evaluateExpression；无法求值的表达式按不安全处理）。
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

/**
 * 解析 LESSONS.md 第 1 行的审计水位线，返回其中的提交 SHA（7–40 位十六进制）；格式不对返回 null。
 * PR 守卫与夜间复盘（scripts/nightly-audit.mjs）共用这一份解析，避免守卫放行而夜间任务无法使用。
 */
export function parseWatermark(firstLine) {
  const m = /^<!--\s*reviewed-through:\s*([0-9a-f]{7,40})(?:\s[^>]*)?\s*-->$/.exec(String(firstLine ?? '').trim());
  return m ? m[1] : null;
}

export function checkLessonsWatermark(rootDir) {
  const errors = [];
  const lessonsPath = path.join(rootDir, 'LESSONS.md');
  if (!fs.existsSync(lessonsPath)) return errors;

  const firstLine = readUtf8(lessonsPath).split(/\r?\n/, 1)[0] ?? '';
  if (!parseWatermark(firstLine)) {
    errors.push(
      'LESSONS.md line 1 must declare an audit watermark like "<!-- reviewed-through: <sha> (...) -->" ' +
        'where <sha> is a 7-40 character lowercase hex commit id'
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

  // 递归收集子目录里的设计文档；只有索引页自己（顶层 README.md）免于登记
  const docs = [];
  collectSubsystemDocs(subDir, '', docs);
  for (const rel of docs) {
    if (rel === 'README.md') continue;
    if (!readmeLinks.has(rel)) {
      errors.push(`docs/subsystems/${rel} is not indexed in docs/subsystems/README.md`);
    }
  }

  return errors;
}

/** 返回 baseDir 下所有 .md 文件相对 baseDir 的 POSIX 路径；读不到目录时抛出（unknown 不等于 empty）。 */
function collectSubsystemDocs(baseDir, relDir, out) {
  const entries = fs.readdirSync(path.join(baseDir, relDir), { withFileTypes: true });
  for (const entry of entries) {
    const rel = relDir ? `${relDir}/${entry.name}` : entry.name;
    if (entry.isDirectory()) {
      collectSubsystemDocs(baseDir, rel, out);
    } else if (entry.isFile() && entry.name.endsWith('.md')) {
      out.push(rel);
    }
  }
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

/**
 * 推送到 main 时 GitHub 表达式可见的上下文。表达式引用这里以外的任何值都无法静态判断，
 * 守卫按不安全处理（fail closed）。
 */
const MAIN_PUSH_CONTEXT = new Map([
  ['github.ref', 'refs/heads/main'],
  ['github.ref_name', 'main'],
  ['github.ref_type', 'branch'],
  ['github.event_name', 'push'],
  ['github.head_ref', ''],
  ['github.base_ref', ''],
]);

class UnsupportedExpression extends Error {}

function tokenizeExpression(src) {
  const tokens = [];
  let i = 0;
  while (i < src.length) {
    const ch = src[i];
    if (/\s/.test(ch)) {
      i += 1;
    } else if (ch === "'") {
      let value = '';
      i += 1;
      for (;;) {
        if (i >= src.length) throw new UnsupportedExpression('unterminated string');
        if (src[i] === "'") {
          if (src[i + 1] === "'") {
            value += "'";
            i += 2;
            continue;
          }
          i += 1;
          break;
        }
        value += src[i];
        i += 1;
      }
      tokens.push({ type: 'str', value });
    } else if (/[0-9]/.test(ch) || (ch === '-' && /[0-9]/.test(src[i + 1] ?? ''))) {
      const m = src.slice(i).match(/^-?(0x[0-9a-f]+|[0-9]+(\.[0-9]+)?(e[+-]?[0-9]+)?)/i);
      tokens.push({ type: 'num', value: Number(m[0]) });
      i += m[0].length;
    } else if (/[A-Za-z_]/.test(ch)) {
      const m = src.slice(i).match(/^[A-Za-z_][A-Za-z0-9_-]*(\.[A-Za-z_][A-Za-z0-9_-]*)*/);
      tokens.push({ type: 'ident', value: m[0] });
      i += m[0].length;
    } else {
      const op = ['==', '!=', '&&', '||', '!', '(', ')', ','].find((o) => src.startsWith(o, i));
      if (!op) throw new UnsupportedExpression(`unsupported token "${ch}"`);
      tokens.push({ type: 'op', value: op });
      i += op.length;
    }
  }
  return tokens;
}

function toNumber(value) {
  if (value === null) return 0;
  if (typeof value === 'boolean') return value ? 1 : 0;
  if (typeof value === 'number') return value;
  if (value.trim() === '') return 0;
  const n = Number(value.trim());
  return Number.isNaN(n) ? NaN : n;
}

/** GitHub 表达式的 == 语义：同类型直接比较（字符串忽略大小写），不同类型先转成数字。 */
function looseEquals(a, b) {
  if (typeof a === 'string' && typeof b === 'string') return a.toLowerCase() === b.toLowerCase();
  if (typeof a === typeof b && a !== null && b !== null) return a === b;
  if (a === null && b === null) return true;
  return toNumber(a) === toNumber(b);
}

function toStr(value) {
  if (value === null) return '';
  return String(value);
}

function isTruthy(value) {
  return !(value === false || value === null || value === '' || value === 0 || Number.isNaN(value));
}

const EXPRESSION_FUNCTIONS = {
  startswith: (a, b) => toStr(a).toLowerCase().startsWith(toStr(b).toLowerCase()),
  endswith: (a, b) => toStr(a).toLowerCase().endsWith(toStr(b).toLowerCase()),
  contains: (a, b) => toStr(a).toLowerCase().includes(toStr(b).toLowerCase()),
};

/** 极简 GitHub 表达式求值器：字面量、MAIN_PUSH_CONTEXT、== != && || !、括号、startsWith/endsWith/contains。 */
export function evaluateExpression(src, context = MAIN_PUSH_CONTEXT) {
  const tokens = tokenizeExpression(src);
  let pos = 0;
  const peek = () => tokens[pos];
  const isOp = (value) => peek()?.type === 'op' && peek().value === value;
  const expectOp = (value) => {
    if (!isOp(value)) throw new UnsupportedExpression(`expected "${value}"`);
    pos += 1;
  };

  function parseOr() {
    let left = parseAnd();
    while (isOp('||')) {
      pos += 1;
      const right = parseAnd();
      left = isTruthy(left) ? left : right;
    }
    return left;
  }
  function parseAnd() {
    let left = parseEquality();
    while (isOp('&&')) {
      pos += 1;
      const right = parseEquality();
      left = isTruthy(left) ? right : left;
    }
    return left;
  }
  function parseEquality() {
    let left = parseUnary();
    while (isOp('==') || isOp('!=')) {
      const op = peek().value;
      pos += 1;
      const right = parseUnary();
      const eq = looseEquals(left, right);
      left = op === '==' ? eq : !eq;
    }
    return left;
  }
  function parseUnary() {
    if (isOp('!')) {
      pos += 1;
      return !isTruthy(parseUnary());
    }
    return parsePrimary();
  }
  function parsePrimary() {
    const tok = peek();
    if (!tok) throw new UnsupportedExpression('unexpected end of expression');
    pos += 1;
    if (tok.type === 'str' || tok.type === 'num') return tok.value;
    if (tok.type === 'op' && tok.value === '(') {
      const value = parseOr();
      expectOp(')');
      return value;
    }
    if (tok.type === 'ident') {
      const name = tok.value.toLowerCase();
      if (isOp('(')) {
        const fn = EXPRESSION_FUNCTIONS[name];
        if (!fn) throw new UnsupportedExpression(`unsupported function ${tok.value}`);
        pos += 1;
        const args = [];
        if (!isOp(')')) {
          args.push(parseOr());
          while (isOp(',')) {
            pos += 1;
            args.push(parseOr());
          }
        }
        expectOp(')');
        if (args.length !== fn.length) throw new UnsupportedExpression(`${tok.value} expects ${fn.length} arguments`);
        return fn(...args);
      }
      if (name === 'true') return true;
      if (name === 'false') return false;
      if (name === 'null') return null;
      if (context.has(name)) return context.get(name);
      throw new UnsupportedExpression(`unknown context value ${tok.value}`);
    }
    throw new UnsupportedExpression(`unexpected "${tok.value}"`);
  }

  const result = parseOr();
  if (pos !== tokens.length) throw new UnsupportedExpression(`unexpected "${peek().value}"`);
  return result;
}

/**
 * cancel-in-progress 只允许 false，或在“推送到 main”上下文中求值为假的表达式。
 * 无法求值（未知上下文、不支持的语法）一律视为不安全。
 */
function isSafeCancelValue(raw) {
  const value = unquoteYaml(raw);
  if (value === 'false') return true;
  const expr = value.match(/^\$\{\{([\s\S]*)\}\}$/);
  if (!expr) return false;
  try {
    return !isTruthy(evaluateExpression(expr[1]));
  } catch (err) {
    if (err instanceof UnsupportedExpression) return false;
    throw err;
  }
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
            `(use false, or an expression that evaluates to false for a push to main such as ` +
            `"\${{ github.ref != 'refs/heads/main' }}")`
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
