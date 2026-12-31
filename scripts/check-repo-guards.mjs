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
 * 6. 会在 push 到 main 时运行的 CI 工作流，以及它们经 `uses: ./.github/workflows/*.yml` 直接或间接调用的工作流，
 *    cancel-in-progress 必须是 false，或在 push 到 main 的上下文中求值为假的表达式（evaluateExpression；无法求值
 *    的表达式按不安全处理）。被调用的文件不存在、或 uses 的值没有写在同一行时也算失败。只跟进 `./` 开头的本地
 *    调用，不跟进 `owner/repo/…@ref` 形式。
 * 7. README.md 的“工具链版本”表与真源文件（go.mod、Taskfile.yml、go.yml、buf.gen.yaml、各工作流的 node-version）一致；
 *    仓库没有任何 Go 工具链文件时不适用；有任何一个时，缺少真源、读不出版本、表缺行或版本不同都算失败。
 */

import fs from 'node:fs';
import path from 'node:path';
import { fileURLToPath } from 'node:url';

import { isDirectRun } from './lib/direct-run.mjs';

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

/**
 * 工作流里经 job 的 `uses: ./.github/workflows/<文件>` 调用的本地工作流文件名。
 * uses 的值读不出来（空、块标量、锚点 / 别名）时记进 unreadable，由调用方按失败处理。
 */
function localWorkflowCalls(lines) {
  // 行首的键（可带 "- "），或 flow mapping 里的键
  const usesKey = /(?:^(?:-[ \t]+)?|[{,][ \t]*)(['"]?)uses\1[ \t]*:[ \t]*("[^"]*"|'[^']*'|[^\s,}]*)/g;
  const prefix = './.github/workflows/';
  const targets = [];
  const unreadable = [];
  for (const line of lines) {
    for (const m of line.text.matchAll(usesKey)) {
      const value = unquoteYaml(m[2]);
      if (value === '' || /^[|>&*!]/.test(value)) unreadable.push(line.text);
      else if (value.startsWith(prefix)) targets.push(value.slice(prefix.length));
    }
  }
  return { targets, unreadable };
}

export function checkWorkflowMainConcurrency(rootDir) {
  const errors = [];
  const wfDir = path.join(rootDir, '.github', 'workflows');
  if (!fs.existsSync(wfDir) || !fs.statSync(wfDir).isDirectory()) return errors;

  // 按目录里的确切文件名匹配调用目标：Windows 上 existsSync 不区分大小写，GitHub 区分
  const workflows = new Map();
  for (const entry of fs.readdirSync(wfDir, { withFileTypes: true })) {
    if (!entry.isFile() || !/\.ya?ml$/i.test(entry.name)) continue;
    workflows.set(entry.name, readUtf8(path.join(wfDir, entry.name)));
  }

  /** 要检查的工作流 → 调用它的工作流（自己监听 push 到 main 的为 null）。 */
  const reached = new Map();
  for (const [name, text] of workflows) {
    if (workflowRunsOnMainPush(text)) reached.set(name, null);
  }

  // Map 在遍历中新增的键也会被访问到；已在其中的不重复加入，所以循环引用能终止
  for (const [name, caller] of reached) {
    const rel = `.github/workflows/${name}`;
    const lines = yamlLines(workflows.get(name));
    const via = caller ? ` (called from push to main via .github/workflows/${caller})` : '';

    for (const line of lines) {
      const m = line.text.match(/^cancel-in-progress\s*:(.*)$/);
      if (m && !isSafeCancelValue(m[1])) {
        errors.push(
          `${rel}${via}: workflows running on push to main must not set "cancel-in-progress: ${m[1].trim()}" ` +
            `(use false, or an expression that evaluates to false for a push to main such as ` +
            `"\${{ github.ref != 'refs/heads/main' }}")`
        );
      }
    }

    const { targets, unreadable } = localWorkflowCalls(lines);
    for (const bad of unreadable) {
      errors.push(`${rel}: cannot read the value of "${bad}"; write the whole "uses:" value on the same line`);
    }
    for (const target of targets) {
      if (!workflows.has(target)) {
        errors.push(`${rel}: calls ./.github/workflows/${target}, which does not exist`);
      } else if (!reached.has(target)) {
        reached.set(target, name);
      }
    }
  }

  return errors;
}

/** 出现其中任何一个文件，就说明仓库已有 Go 工具链，README 的工具链版本表随之生效。 */
const TOOLCHAIN_TRIGGER_FILES = ['go.mod', 'Taskfile.yml', 'proto/buf.gen.yaml'];

const PYTHON_PROJECT_FILE = 'sdk/python/pyproject.toml';
const PYTHON_LOCK_FILE = 'sdk/python/uv.lock';
/** 在 sdk/python/pyproject.toml 里以 `name==X.Y.Z` 精确固定、并要求 uv.lock 解析到同一版本的 Python 包。 */
const PYTHON_PINNED_PACKAGES = ['ruff', 'pyright', 'pytest', 'grpcio', 'grpcio-tools', 'protobuf'];

/**
 * 工具链版本的真源：re 必须带 g 标志，只取第一个捕获组，同一文件里出现多个不同取值时报错。
 * yaml / toml 标志决定读取前剥掉哪种注释（被注释掉的版本不算数）；format 把捕获值转成 README 表里的写法。
 */
const TOOLCHAIN_SOURCES = [
  { tool: 'Go', file: 'go.mod', yaml: false, re: /^go[ \t]+(\d+\.\d+(?:\.\d+)?)[ \t]*$/gm },
  { tool: 'Buf CLI', file: 'Taskfile.yml', yaml: true, re: /^[ \t]+BUF_VERSION:[ \t]*(v\d+\.\d+\.\d+)[ \t]*$/gm },
  {
    tool: 'golangci-lint',
    file: 'Taskfile.yml',
    yaml: true,
    re: /^[ \t]+GOLANGCI_LINT_VERSION:[ \t]*(v\d+\.\d+\.\d+)[ \t]*$/gm,
  },
  {
    tool: 'go-task',
    file: '.github/workflows/go.yml',
    yaml: true,
    re: /^[ \t]+TASK:[ \t]*go run github\.com\/go-task\/task\/v3\/cmd\/task@(v\d+\.\d+\.\d+)[ \t]*$/gm,
  },
  { tool: 'uv', file: 'Taskfile.yml', yaml: true, re: /^[ \t]+UV_VERSION:[ \t]*(\d+\.\d+\.\d+)[ \t]*$/gm },
  {
    tool: 'Python',
    file: PYTHON_PROJECT_FILE,
    toml: true,
    re: /^requires-python[ \t]*=[ \t]*">=(\d+\.\d+)"[ \t]*$/gm,
    format: (v) => `≥ ${v}`,
  },
  ...PYTHON_PINNED_PACKAGES.map((name) => ({
    tool: name,
    file: PYTHON_PROJECT_FILE,
    toml: true,
    // 只认 "name==X.Y.Z"（可带 [extras]）的精确固定；范围写法（>=、~=）读不到就按 unknown 报错。
    re: new RegExp(`"${name}(?:\\[[\\w,-]+\\])?==(\\d+(?:\\.\\d+)*)"`, 'g'),
  })),
  { tool: 'protoc-gen-go', file: 'proto/buf.gen.yaml', yaml: true, re: /protoc-gen-go@(v\d+\.\d+\.\d+)(?![\w.-])/g },
  { tool: 'protoc-gen-go-grpc', file: 'proto/buf.gen.yaml', yaml: true, re: /protoc-gen-go-grpc@(v\d+\.\d+\.\d+)(?![\w.-])/g },
  { tool: 'protoc-gen-connect-go', file: 'proto/buf.gen.yaml', yaml: true, re: /protoc-gen-connect-go@(v\d+\.\d+\.\d+)(?![\w.-])/g },
  // 生成器与运行库必须同版本：两行在 README 表里各查一次，任何一边漂移都会与表对不上。
  // 只认 v1 模块路径（`connectrpc.com/connect` 后必须紧跟空白，`/v2` 不算）；以 `//` 开头的注释行不匹配。
  {
    tool: 'connectrpc.com/connect',
    file: 'go.mod',
    yaml: false,
    re: /^[ \t]*(?:require[ \t]+)?connectrpc\.com\/connect[ \t]+(v\d+\.\d+\.\d+)(?:[ \t]*\/\/.*)?[ \t]*$/gm,
  },
];

/** 行文里会复述版本号的文档：除 README 的版本表外，这些文档里的 task 调用命令与 Node 要求也要与真源一致。 */
const TOOLCHAIN_PROSE_DOCS = ['README.md', 'AGENTS.md', 'docs/code-standards.md'];

/** 去掉 TOML 行内注释：只认字符串之外的 #（基本字符串与字面量字符串），不处理多行字符串。 */
export function stripTomlComment(line) {
  let quote = null;
  for (let i = 0; i < line.length; i++) {
    const c = line[i];
    if (quote) {
      if (quote === '"' && c === '\\') i++;
      else if (c === quote) quote = null;
    } else if (c === '"' || c === "'") {
      quote = c;
    } else if (c === '#') {
      return line.slice(0, i);
    }
  }
  return line;
}

/** kind：'yaml' 与 'toml' 先剥掉各自的注释，其他值（'plain'）原样返回；CR 一律去掉。 */
function readNormalized(abs, kind) {
  const text = readUtf8(abs).replace(/\r/g, '');
  if (kind === 'yaml') return text.split('\n').map(stripYamlComment).join('\n');
  if (kind === 'toml') return text.split('\n').map(stripTomlComment).join('\n');
  return text;
}

function isFile(abs) {
  return fs.existsSync(abs) && fs.statSync(abs).isFile();
}

/** 返回 { value } 或 { error }：恰好一个取值才算读出，没有或多个不同取值都是 unknown。 */
function readSingleVersion(text, re) {
  const values = [...new Set([...text.matchAll(re)].map((m) => m[1]))];
  if (values.length === 1) return { value: values[0] };
  return { error: values.length === 0 ? 'no version found' : `conflicting versions ${values.join(', ')}` };
}

/** 各工作流 node-version 的主版本；取值必须一致，且形如 22 或 22.x。 */
function readNodeMajor(rootDir) {
  const wfDir = path.join(rootDir, '.github', 'workflows');
  if (!fs.existsSync(wfDir) || !fs.statSync(wfDir).isDirectory()) return { error: '.github/workflows is missing' };
  const majors = new Set();
  for (const entry of fs.readdirSync(wfDir, { withFileTypes: true })) {
    if (!entry.isFile() || !/\.ya?ml$/i.test(entry.name)) continue;
    const text = readNormalized(path.join(wfDir, entry.name), 'yaml');
    for (const m of text.matchAll(/^[ \t]+node-version:[ \t]*(.*?)[ \t]*$/gm)) {
      const v = m[1].replace(/^(['"])(.*)\1$/, '$2');
      const major = /^(\d+)(?:\.x)?$/.exec(v);
      if (!major) return { error: `${entry.name} has node-version "${m[1]}" that is not a plain major version like 22` };
      majors.add(major[1]);
    }
  }
  if (majors.size === 0) return { error: 'no node-version found in .github/workflows' };
  if (majors.size > 1) return { error: `workflows use different node-version majors (${[...majors].join(', ')})` };
  return { value: `≥ ${[...majors][0]}` };
}

/** 读取 README 里 `| 工具 | 版本 | ... |` 形式的表格行，返回工具名 → 版本单元格（去掉反引号）的列表。 */
function readToolchainTableRows(readmeText) {
  const rows = [];
  for (const line of readmeText.split(/\r?\n/)) {
    if (!line.trim().startsWith('|')) continue;
    const cells = line
      .trim()
      .replace(/^\||\|$/g, '')
      .split('|')
      .map((c) => c.trim().replace(/`/g, ''));
    if (cells.length >= 2) rows.push({ tool: cells[0], version: cells[1] });
  }
  return rows;
}

/** 读取 uv.lock 里 `[[package]]` 的 name → version；同名包出现多个不同版本记为 null（冲突）。 */
function readLockedPackages(lockText) {
  const locked = new Map();
  for (const m of lockText.replace(/\r/g, '').matchAll(/^\[\[package\]\]\nname = "([^"]+)"\nversion = "([^"]+)"/gm)) {
    locked.set(m[1], locked.has(m[1]) && locked.get(m[1]) !== m[2] ? null : m[2]);
  }
  return locked;
}

/**
 * sdk/python/uv.lock 必须把每个固定的 Python 包解析到 pyproject.toml 里 `==` 固定的同一版本
 * （锁文件被手改或忘记重新 lock 时 `uv run --frozen` 不会报错，只有这里能抓到）；
 * grpcio-tools 生成的代码要求运行期 grpcio 不低于它，所以两者必须是同一版本。
 */
function checkPythonLock(rootDir, expected) {
  const errors = [];
  const lockAbs = path.join(rootDir, PYTHON_LOCK_FILE);
  if (!isFile(lockAbs)) return [`${PYTHON_LOCK_FILE} is missing, so the pinned Python versions cannot be checked against the lock`];
  const locked = readLockedPackages(readUtf8(lockAbs));
  for (const name of PYTHON_PINNED_PACKAGES) {
    const want = expected.find((e) => e.tool === name);
    if (!want) continue; // 读不到 pyproject 固定版本的错误已在上面报告
    const got = locked.get(name);
    if (got === undefined) errors.push(`${PYTHON_LOCK_FILE} has no locked ${name} (${PYTHON_PROJECT_FILE} pins ${want.version})`);
    else if (got === null) errors.push(`${PYTHON_LOCK_FILE} locks ${name} to several different versions`);
    else if (got !== want.version) {
      errors.push(`${PYTHON_LOCK_FILE} locks ${name} to ${got} but ${PYTHON_PROJECT_FILE} pins ${want.version}`);
    }
  }
  const grpcio = expected.find((e) => e.tool === 'grpcio');
  const grpcioTools = expected.find((e) => e.tool === 'grpcio-tools');
  if (grpcio && grpcioTools && grpcio.version !== grpcioTools.version) {
    errors.push(
      `${PYTHON_PROJECT_FILE} pins grpcio ${grpcio.version} but grpcio-tools ${grpcioTools.version}; ` +
        `generated code requires the grpcio runtime to be at least the grpcio-tools version, so keep them equal`
    );
  }
  return errors;
}

/**
 * 工作流文本里第 i 行所在的 job 的全部行（`jobs:` 下与第一个子键同缩进的键界定一个 job）。
 * 找不到 `jobs:` 结构或 i 不在任何 job 里时返回整个文件，让后续检查退化为整文件判定。
 */
function jobLinesOf(lines, i) {
  const jobsIdx = lines.findIndex((l) => /^jobs:[ \t]*$/.test(l));
  if (jobsIdx < 0 || i <= jobsIdx) return lines;
  let jobIndent = -1;
  let start = -1;
  let end = lines.length;
  for (let j = jobsIdx + 1; j < lines.length; j++) {
    const l = lines[j];
    if (l.trim() === '') continue;
    const indent = l.length - l.trimStart().length;
    if (indent === 0) {
      if (j <= i) return lines; // i 在 jobs 之后的顶层键下，不属于任何 job
      end = j;
      break;
    }
    if (jobIndent < 0) jobIndent = indent;
    if (indent !== jobIndent || !/^[ \t]*[\w-]+:/.test(l)) continue;
    if (j <= i) start = j;
    else {
      end = j;
      break;
    }
  }
  return start < 0 ? lines : lines.slice(start, end);
}

/**
 * 工作流里安装 uv 只能经 astral-sh/setup-uv，且 `version:` 必须是 Taskfile.yml 的 UV_VERSION：
 * 字面量等于它，或 `${{ env.UV_VERSION }}` 并且同一工作流里有从 Taskfile.yml 读出该值并写入 GITHUB_ENV 的步骤。
 * 缺少 `version:`（action 默认取最新版）、取值不同、用安装脚本装 uv、或用 pip / pipx 装了不是精确 `==<UV_VERSION>` 的 uv
 * 都是错误（pip 精确固定到该版本是允许的，探针工作流就是这样装的）。
 * “读取 Taskfile.yml 写入 GITHUB_ENV”的步骤按 job 判定：一个 job 里的读取步骤不能替另一个 job 兜底。
 */
function checkUvWorkflows(rootDir, uvVersion) {
  const errors = [];
  const wfDir = path.join(rootDir, '.github', 'workflows');
  if (!fs.existsSync(wfDir) || !fs.statSync(wfDir).isDirectory()) return errors;
  for (const entry of fs.readdirSync(wfDir, { withFileTypes: true })) {
    if (!entry.isFile() || !/\.ya?ml$/i.test(entry.name)) continue;
    const rel = `.github/workflows/${entry.name}`;
    const text = readNormalized(path.join(wfDir, entry.name), 'yaml');
    const lines = text.split('\n');

    // 其他安装途径：安装脚本一律不允许；pip / pipx 只允许精确固定到 Taskfile.yml 的版本。
    lines.forEach((line, i) => {
      const where = `${rel}:${i + 1}`;
      if (/astral\.sh\/uv\/(?:[^\s/]+\/)*install\.(?:sh|ps1)/.test(line)) {
        errors.push(`${where}: installs uv with the upstream install script; use astral-sh/setup-uv or pip with uv==${uvVersion}`);
      }
      // 命令串（&& || ; |）逐段看：`pip install foo && uv --version` 里的 uv 是命令而不是 pip 的参数。
      for (const segment of line.split(/&&|\|\||[;|]/)) {
        if (!/\b(?:pip3?|pipx)\b[^\n]*\binstall\b/.test(segment)) continue;
        const args = segment.slice(segment.search(/\binstall\b/));
        for (const m of args.matchAll(/(?<![\w./-])uv(?![\w.-])(?:[ \t]*(===|==|~=|>=|<=|!=|=|<|>)[ \t]*([\w.*]+))?/g)) {
          if (m[1] === '==' && m[2] === uvVersion) continue;
          errors.push(`${where}: pip installs uv "${m[1] ? `${m[1] === '==' ? '' : m[1]}${m[2]}` : 'unpinned'}" but Taskfile.yml says "${uvVersion}"; pin it exactly as uv==${uvVersion}`);
        }
      }
    });

    lines.forEach((line, i) => {
      const m = /^([ \t]*)(?:-[ \t]+)?uses:[ \t]*["']?astral-sh\/setup-uv(?:@[^\s"']*)?["']?[ \t]*$/i.exec(line);
      if (!m) return;
      const jobText = jobLinesOf(lines, i).join('\n');
      const readsTaskfile =
        /sed\b[^\n]*UV_VERSION[^\n]*Taskfile\.yml/.test(jobText) && /UV_VERSION=[^\n]*>>[ \t]*"?\$GITHUB_ENV/.test(jobText);
      const keyIndent = line.length - line.replace(/^[ \t]*(?:-[ \t]+)?/, '').length;
      const versions = [];
      for (let j = i + 1; j < lines.length; j++) {
        const next = lines[j];
        if (next.trim() === '') continue;
        const indent = next.length - next.trimStart().length;
        if (indent < keyIndent) break; // 下一个步骤（"- " 的缩进比步骤内的键浅）
        const v = /^[ \t]*version:[ \t]*(.*?)[ \t]*$/.exec(next);
        if (v && indent > keyIndent) versions.push(unquoteYaml(v[1]));
      }
      const where = `${rel}:${i + 1}`;
      if (versions.length !== 1) {
        errors.push(`${where}: astral-sh/setup-uv must set exactly one "version:" (found ${versions.length}); expected ${uvVersion} from Taskfile.yml`);
      } else if (/^\$\{\{[ \t]*env\.UV_VERSION[ \t]*\}\}$/.test(versions[0])) {
        if (!readsTaskfile) {
          errors.push(`${where}: version uses env.UV_VERSION but this job has no step that reads UV_VERSION from Taskfile.yml into $GITHUB_ENV`);
        }
      } else if (versions[0] !== uvVersion) {
        errors.push(`${where}: astral-sh/setup-uv installs uv "${versions[0]}" but Taskfile.yml says "${uvVersion}"`);
      }
    });
  }
  return errors;
}

/**
 * 其他工作流（python.yml 等）里复述的 `TASK: go run ...task@版本` 必须与 go.yml 里读到的 go-task 版本一致；
 * 否则 go.yml 升级后，这些工作流会悄悄停在旧版本，而守卫只核对了 go.yml。
 */
function checkWorkflowTaskPins(rootDir, taskVersion) {
  const errors = [];
  const wfDir = path.join(rootDir, '.github', 'workflows');
  if (!fs.existsSync(wfDir) || !fs.statSync(wfDir).isDirectory()) return errors;
  for (const entry of fs.readdirSync(wfDir, { withFileTypes: true })) {
    if (!entry.isFile() || !/\.ya?ml$/i.test(entry.name)) continue;
    const text = readNormalized(path.join(wfDir, entry.name), 'yaml');
    for (const m of text.matchAll(/go-task\/task\/v3\/cmd\/task@(\S+)/g)) {
      if (m[1] !== taskVersion) {
        errors.push(`.github/workflows/${entry.name} invokes task@${m[1]} but .github/workflows/go.yml says "${taskVersion}"`);
      }
    }
  }
  return errors;
}

/**
 * Connect 生成器（proto/buf.gen.yaml 的 protoc-gen-connect-go）与运行库（go.mod 的 connectrpc.com/connect）必须是同一版本：
 * 生成代码里的版本断言（connect.IsAtLeastVersion…）与 API 以运行库为准，两边错位会在编译期或运行期才暴露。
 * 两行各自与 README 表核对只能抓到“单边漂移”，抓不到“两边与 README 同时改成不同版本”，所以这里显式比对二者。
 */
function checkConnectVersions(expected) {
  const generator = expected.find((e) => e.tool === 'protoc-gen-connect-go');
  const runtime = expected.find((e) => e.tool === 'connectrpc.com/connect');
  if (!generator || !runtime || generator.version === runtime.version) return [];
  return [
    `${generator.file} pins protoc-gen-connect-go ${generator.version} but ${runtime.file} requires connectrpc.com/connect ${runtime.version}; ` +
      'generated Connect code must be built against the same runtime version, so keep them equal',
  ];
}

export function checkToolchainDocs(rootDir) {
  if (!TOOLCHAIN_TRIGGER_FILES.some((rel) => fs.existsSync(path.join(rootDir, rel)))) return [];

  const errors = [];
  const expected = [];
  for (const { tool, file, yaml, toml, re, format } of TOOLCHAIN_SOURCES) {
    const abs = path.join(rootDir, file);
    if (!isFile(abs)) {
      errors.push(`toolchain version source ${file} (for ${tool}) is missing`);
      continue;
    }
    const got = readSingleVersion(readNormalized(abs, yaml ? 'yaml' : toml ? 'toml' : 'plain'), re);
    if (got.error) errors.push(`cannot read the ${tool} version from ${file}: ${got.error}`);
    else expected.push({ tool, file, version: format ? format(got.value) : got.value });
  }
  const node = readNodeMajor(rootDir);
  if (node.error) errors.push(`cannot read the Node.js version from workflows: ${node.error}`);
  else expected.push({ tool: 'Node.js', file: '.github/workflows/*.yml', version: node.value });

  errors.push(...checkPythonLock(rootDir, expected));
  errors.push(...checkConnectVersions(expected));
  const uv = expected.find((e) => e.tool === 'uv');
  if (uv) errors.push(...checkUvWorkflows(rootDir, uv.version));
  const taskPin = expected.find((e) => e.tool === 'go-task');
  if (taskPin) errors.push(...checkWorkflowTaskPins(rootDir, taskPin.version));

  const readme = path.join(rootDir, 'README.md');
  if (!isFile(readme)) {
    errors.push('README.md is missing, so the toolchain version table cannot be checked');
    return errors;
  }
  const rows = readToolchainTableRows(readUtf8(readme));
  for (const { tool, file, version } of expected) {
    const matching = rows.filter((r) => r.tool === tool);
    if (matching.length !== 1) {
      errors.push(
        `README.md toolchain table must have exactly one "| ${tool} | ... |" row (found ${matching.length}); ` +
          `expected version ${version} from ${file}`
      );
    } else if (matching[0].version !== version) {
      errors.push(
        `README.md toolchain table lists ${tool} as "${matching[0].version}" but ${file} says "${version}"`
      );
    }
  }

  // 文档里表格之外的同类复制品（可复制的 task 调用命令、“Node.js ≥ N”的行文）也不得与真源分叉。
  const wanted = (tool) => expected.find((e) => e.tool === tool);
  for (const rel of TOOLCHAIN_PROSE_DOCS) {
    const abs = path.join(rootDir, rel);
    if (!isFile(abs)) continue;
    const text = readUtf8(abs);
    const task = wanted('go-task');
    if (task) {
      for (const m of text.matchAll(/go-task\/task\/v3\/cmd\/task@(v[\w.-]+)/g)) {
        if (m[1] !== task.version) {
          errors.push(`${rel} invokes task@${m[1]} but ${task.file} says "${task.version}"`);
        }
      }
    }
    const nodeVer = wanted('Node.js');
    if (nodeVer) {
      for (const m of text.matchAll(/Node(?:\.js)?[ \t]*≥[ \t]*(\d+)/g)) {
        if (`≥ ${m[1]}` !== nodeVer.version) {
          errors.push(`${rel} requires "Node.js ≥ ${m[1]}" but ${nodeVer.file} says "${nodeVer.version}"`);
        }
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
    ...checkToolchainDocs(rootDir),
  ];
}

if (isDirectRun(import.meta.url)) {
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
