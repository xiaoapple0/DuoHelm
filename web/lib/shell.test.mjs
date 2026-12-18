// index.html / styles.css / 运行脚本的静态契约：严格 CSP 友好、状态栏常驻、主题变量一致。
// 这里没有浏览器，只能对源码做结构性断言；真实渲染效果（响应式布局、对比度）需人工在浏览器里目视确认。
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import test from "node:test";

import { REQUIRED_IDS } from "../app.js";

const read = (p) => readFileSync(new URL(p, import.meta.url), "utf8");
const html = read("../index.html");
const css = read("../styles.css").replace(/\/\*[\s\S]*?\*\//g, ""); // 去掉注释，避免注释文字混进选择器

test("index.html 含 app.js 依赖的全部元素 id", () => {
  for (const id of REQUIRED_IDS) {
    assert.match(html, new RegExp(`[ \\t\\n]id="${id}"`), `缺少 #${id}`);
  }
});

test("index.html 严格 CSP 友好：无内联脚本 / 内联事件 / 内联样式 / 外链", () => {
  const scripts = [...html.matchAll(/<script\b[^>]*>/gi)].map((m) => m[0]);
  assert.ok(scripts.length >= 1);
  for (const tag of scripts) assert.match(tag, /\bsrc="[^"]+"/, `内联脚本: ${tag}`);
  assert.equal(/<script\b[^>]*>\s*\S/i.test(html.replace(/<script\b[^>]*\bsrc=[^>]*>\s*<\/script>/gi, "")), false);
  assert.equal(/\son[a-z]+\s*=/i.test(html), false, "不得使用 onclick 等内联事件属性");
  assert.equal(/\sstyle\s*=/i.test(html), false, "不得使用内联 style 属性");
  assert.equal(/<style\b/i.test(html), false);
  assert.equal(/javascript:/i.test(html), false);
  assert.equal(/(?:src|href)\s*=\s*["'](?:https?:)?\/\//i.test(html), false, "不得引用外链资源");
  assert.match(html, /<script type="module" src="app\.js"><\/script>/);
  const csp = /http-equiv="Content-Security-Policy"\s+content="([^"]+)"/.exec(html);
  assert.ok(csp, "缺少 CSP meta");
  assert.match(csp[1], /script-src 'self'/);
  assert.match(csp[1], /default-src 'self'/);
  assert.equal(/unsafe-inline|unsafe-eval|https?:/.test(csp[1]), false);
});

test("状态栏是 .shell 的直接子元素，位于 <main> 之后、不在滚动区与导航内", () => {
  const mainEnd = html.indexOf("</main>");
  const bar = html.indexOf('id="statusbar"');
  assert.ok(mainEnd > 0 && bar > mainEnd, "statusbar 必须在 </main> 之后");
  const navEnd = html.indexOf("</nav>");
  assert.ok(navEnd < bar);
  // 急停按钮与原因输入都在状态栏内
  for (const id of ["halt-button", "halt-reason", "status-halt"]) {
    assert.ok(html.indexOf(`id="${id}"`) > bar, `#${id} 应在状态栏内`);
  }
});

// 取出 CSS 里选择器包含 needle 的规则块（不含 @media 外层），用于检查某元素的全部规则。
function rulesFor(source, needle) {
  const out = [];
  for (const m of source.matchAll(/([^{}]+)\{([^{}]*)\}/g)) {
    if (m[1].includes(needle)) out.push({ selector: m[1].trim(), body: m[2] });
  }
  return out;
}

test("styles.css：状态栏与急停按钮在任何宽度都不被隐藏或移出文档流", () => {
  for (const needle of [".statusbar", ".btn-halt", ".halt-zone", ".status-items"]) {
    const rules = rulesFor(css, needle);
    assert.ok(rules.length > 0, needle);
    for (const r of rules) {
      assert.equal(/display\s*:\s*none/.test(r.body), false, `${r.selector} 不得 display:none`);
      assert.equal(/visibility\s*:\s*hidden/.test(r.body), false, `${r.selector} 不得 visibility:hidden`);
      assert.equal(/position\s*:\s*(absolute|fixed)/.test(r.body), false, `${r.selector} 不得脱离文档流`);
    }
  }
  assert.match(css, /@media \(max-width: 640px\)/);
  // 状态栏所在的网格行不随内容滚动：.shell 固定为视口高度，只有 .view 滚动
  assert.match(rulesFor(css, ".shell").find((r) => r.selector === ".shell").body, /height:\s*100dvh/);
  assert.match(rulesFor(css, ".view").find((r) => r.selector === ".view").body, /overflow:\s*auto/);
});

test("styles.css：窄屏改为顶部紧凑导航（单列四行：横幅、导航、视图、状态栏最后一行）", () => {
  const media = /@media \(max-width: 640px\)\s*\{([\s\S]*)\r?\n\}\s*$/.exec(css);
  assert.ok(media, "窄屏媒体查询应在文件末尾");
  assert.match(media[1], /grid-template-areas:\s*"banner"\s*"nav"\s*"view"\s*"status"/);
  assert.match(media[1], /\.nav\s*\{[^}]*flex-direction:\s*row/);
});

test("styles.css：无外链字体 / CDN / @import / 远程 url()", () => {
  assert.equal(/@import|@font-face/.test(css), false);
  assert.equal(/url\(\s*['"]?(?:https?:)?\/\//i.test(css), false);
  assert.equal(/https?:\/\//.test(css), false);
});

function declarations(body) {
  return Object.fromEntries(
    [...body.matchAll(/(--[\w-]+)\s*:\s*([^;]+);/g)].map((m) => [m[1], m[2].trim()]),
  );
}

test("styles.css：深色变量在 prefers-color-scheme 与 data-theme=dark 两处完全一致，且覆盖浅色全部变量", () => {
  const light = declarations(/:root\s*\{([^}]*)\}/.exec(css)[1]);
  const media = /@media \(prefers-color-scheme: dark\)\s*\{\s*:root:not\(\[data-theme="light"\]\)\s*\{([^}]*)\}/.exec(css);
  const forced = /:root\[data-theme="dark"\]\s*\{([^}]*)\}/.exec(css);
  assert.ok(media && forced, "缺少深色主题规则");
  const a = declarations(media[1]);
  const b = declarations(forced[1]);
  assert.deepEqual(a, b);
  // 与主题无关的变量（字体、尺寸）不需要在深色里重复
  const themed = Object.keys(light).filter((k) => !["--font", "--mono", "--nav-w"].includes(k));
  assert.deepEqual(Object.keys(a).sort(), themed.sort());
});

test("styles.css：用到的 CSS 变量都已定义", () => {
  const defined = new Set(Object.keys(declarations(/:root\s*\{([^}]*)\}/.exec(css)[1])));
  for (const m of css.matchAll(/var\((--[\w-]+)/g)) assert.ok(defined.has(m[1]), `未定义的变量 ${m[1]}`);
});

test("styles.css：已急停的高亮不只靠颜色（斜纹边框 + 固定文字由 app.js 提供）", () => {
  const rule = rulesFor(css, '.statusbar[data-halt="halted"]').find((r) => r.selector === '.statusbar[data-halt="halted"]');
  assert.ok(rule);
  assert.match(rule.body, /border-image:\s*repeating-linear-gradient/);
});

test("运行脚本不使用 innerHTML / eval / 内联样式等与严格 CSP 冲突的写法", () => {
  for (const f of ["../app.js", "../lib/ui.js", "../lib/remote.js", "../pages/common.js", "../pages/plugins.js", "../pages/tasks.js", "../pages/audit.js", "../pages/remote.js"]) {
    const src = read(f);
    for (const bad of [/\.innerHTML\b/, /\.outerHTML\b/, /insertAdjacentHTML/, /document\.write/, /\beval\s*\(/, /new Function\b/, /setAttribute\(\s*["']style["']/, /\.cssText\b/]) {
      assert.equal(bad.test(src), false, `${f} 含 ${bad}`);
    }
  }
});
