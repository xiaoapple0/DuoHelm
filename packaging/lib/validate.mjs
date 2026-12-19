/**
 * 打包请求的参数校验与命名约定（Issue #87 P8.3a-1）。
 *
 * 所有进入文件名、路径、NSIS 常量与 `-ldflags` 的字符串都先经这里：版本号必须是与
 * `internal/update.ParseSemVer` 同口径的严格 SemVer（拒绝 `dev`、`v` 前缀、前导零、构建元数据），
 * 目标平台与产品/格式组合只接受白名单。不在白名单里的组合一律报错，不退化为默认值。
 */

// 与 internal/update/semver.go 的 semverRe 逐字符一致；改动任一边都必须同步另一边（scripts/packaging-validate.test.mjs 锁定样例）。
const SEMVER_RE = /^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(?:-([0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*))?$/;

/** 校验并返回版本号；`dev` 等未经注入的开发版本不能打包（更新器会拒绝对 `dev` 自动更新）。 */
export function validateVersion(version) {
  if (typeof version !== 'string' || !SEMVER_RE.test(version)) {
    throw new Error(`版本号 ${JSON.stringify(version)} 不是严格 SemVer（X.Y.Z 或 X.Y.Z-预发布，数字不带前导零，不接受 v 前缀、空白与构建元数据）`);
  }
  const pre = SEMVER_RE.exec(version)[4];
  if (pre) {
    for (const id of pre.split('.')) {
      if (/^[0-9]+$/.test(id) && id.length > 1 && id.startsWith('0')) {
        throw new Error(`版本号 ${JSON.stringify(version)} 的预发布标识符 ${JSON.stringify(id)} 含前导零`);
      }
    }
  }
  return version;
}

/** 受支持的目标平台。 */
export const TARGETS = Object.freeze([
  { goos: 'windows', goarch: 'amd64' },
  { goos: 'linux', goarch: 'amd64' },
  { goos: 'linux', goarch: 'arm64' },
  { goos: 'darwin', goarch: 'amd64' },
  { goos: 'darwin', goarch: 'arm64' },
]);

/**
 * 产品矩阵。`binaries` 是安装目录根下的可执行文件（文件名不含 .exe）；`formats` 是该产品在本子任务（P8.3a-1）内可用的格式；
 * `goos` 限定可用的操作系统。macOS .app 与 Linux deb / AppImage 属 P8.3a-2，不在这里。
 */
export const PRODUCTS = Object.freeze({
  // 无桌面版：纯 Go 内核/CLI，三平台压缩包。
  cli: { binaries: ['duohelm'], formats: ['archive'], goos: ['windows', 'linux', 'darwin'], display: 'DuoHelm' },
  // 独立网关版：Windows 压缩包与 NSIS 安装包。
  gateway: { binaries: ['duohelm-gateway'], formats: ['archive', 'nsis'], goos: ['windows'], display: 'DuoHelm Gateway' },
  // 桌面版：Windows NSIS（macOS DMG、Linux deb 属 P8.3a-2）。
  desktop: { binaries: ['duohelm-desktop', 'duohelm'], formats: ['nsis'], goos: ['windows'], display: 'DuoHelm' },
});

/** 安装渠道标记文件（与 internal/update.ChannelMarkerName 一致）及各格式对应的渠道名。 */
export const CHANNEL_MARKER_NAME = '.duohelm-install-channel';
export const FORMAT_CHANNEL = Object.freeze({ archive: 'archive', nsis: 'nsis' });

/**
 * 校验打包请求并返回规范化后的对象（含派生的 exe 后缀、归档基名与渠道名）。
 * @param {{product:string, format:string, version:string, goos:string, goarch:string}} req
 */
export function validateRequest(req) {
  const { product, format, version, goos, goarch } = req ?? {};
  const spec = Object.hasOwn(PRODUCTS, product) ? PRODUCTS[product] : undefined;
  if (!spec) throw new Error(`未知产品 ${JSON.stringify(product)}，只支持 ${Object.keys(PRODUCTS).join('、')}`);
  if (!Object.hasOwn(FORMAT_CHANNEL, format)) {
    throw new Error(`未知格式 ${JSON.stringify(format)}，只支持 ${Object.keys(FORMAT_CHANNEL).join('、')}`);
  }
  if (!TARGETS.some((t) => t.goos === goos && t.goarch === goarch)) {
    throw new Error(`不支持的目标平台 ${JSON.stringify(`${goos}/${goarch}`)}，只支持 ${TARGETS.map((t) => `${t.goos}/${t.goarch}`).join('、')}`);
  }
  if (!spec.goos.includes(goos)) {
    throw new Error(`产品 ${product} 不提供 ${goos} 版本（只提供 ${spec.goos.join('、')}）`);
  }
  if (!spec.formats.includes(format)) {
    throw new Error(`产品 ${product} 在本阶段不提供 ${format} 格式（只提供 ${spec.formats.join('、')}）`);
  }
  validateVersion(version);
  const exe = goos === 'windows' ? '.exe' : '';
  const prefix = product === 'cli' ? 'duohelm' : `duohelm-${product}`;
  const baseName = `${prefix}-${version}-${goos}-${goarch}`;
  return {
    product,
    format,
    version,
    goos,
    goarch,
    exe,
    baseName,
    channel: FORMAT_CHANNEL[format],
    binaries: spec.binaries.map((b) => b + exe),
    display: spec.display,
    // 压缩包扩展名：Windows 用 zip，其余 tar.gz；NSIS 安装包以 -setup.exe 结尾。
    artifactName: format === 'nsis' ? `${baseName}-setup.exe` : `${baseName}.${goos === 'windows' ? 'zip' : 'tar.gz'}`,
    archiveFormat: format === 'archive' ? (goos === 'windows' ? 'zip' : 'tar.gz') : null,
  };
}

/** 发布产物里任何位置都不允许出现的路径段（大小写不敏感）。P8.3b 的机械守卫复用同一判定。 */
export const FORBIDDEN_SEGMENTS = Object.freeze(['probes']);

/** 条目路径（正斜杠或反斜杠）含被禁路径段时返回该段，否则返回 null。 */
export function forbiddenSegment(entryPath) {
  for (const seg of String(entryPath).split(/[\\/]+/)) {
    if (FORBIDDEN_SEGMENTS.includes(seg.toLowerCase())) return seg;
  }
  return null;
}

/** 断言一组条目路径里没有被禁路径段，否则抛出并指出第一个违规条目。 */
export function assertNoForbidden(entryPaths) {
  for (const p of entryPaths) {
    const seg = forbiddenSegment(p);
    if (seg) throw new Error(`发布产物不得包含 ${seg}/ 路径段，发现 ${JSON.stringify(p)}`);
  }
}
