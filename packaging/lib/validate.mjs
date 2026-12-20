/**
 * 打包请求的参数校验与命名约定（Issue #87 P8.3a-1，P8.3a-2 扩展 dmg / deb / appimage）。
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
 * 产品矩阵。`binaries` 是安装目录根下的可执行文件（文件名不含 .exe）；`targets` 是该产品在各操作系统上可用的格式。
 * 矩阵之外的组合一律拒绝，不退化为默认值。
 *
 *   cli      无桌面版（duohelm）：三平台压缩包；Linux 另有服务端 deb（含 systemd --user 单元模板）
 *   gateway  独立网关版：仅 Windows（压缩包与 NSIS）
 *   desktop  桌面版：Windows NSIS、macOS DMG（内含 .app）、Linux deb 与 AppImage
 */
export const PRODUCTS = Object.freeze({
  cli: { binaries: ['duohelm'], display: 'DuoHelm', targets: { windows: ['archive'], linux: ['archive', 'deb'], darwin: ['archive'] } },
  gateway: { binaries: ['duohelm-gateway'], display: 'DuoHelm Gateway', targets: { windows: ['archive', 'nsis'] } },
  desktop: { binaries: ['duohelm-desktop', 'duohelm'], display: 'DuoHelm', targets: { windows: ['nsis'], darwin: ['dmg'], linux: ['deb', 'appimage'] } },
});

/**
 * 安装渠道标记文件（与 internal/update.ChannelMarkerName 一致）及各格式写入的渠道名。
 * appimage 写 archive：AppImage 的挂载点随外壳退出而卸载，常驻的 duohelm 必须落地到用户可写的固定目录
 * （packaging/linux/AppRun 负责），落地后的目录就是一个用户可写的压缩包式安装，由 archive 渠道替换。
 * dmg 写 macos-app（整体替换 .app），deb 写 deb（更新器只提示、不替换）。
 */
export const CHANNEL_MARKER_NAME = '.duohelm-install-channel';
export const FORMAT_CHANNEL = Object.freeze({ archive: 'archive', nsis: 'nsis', dmg: 'macos-app', deb: 'deb', appimage: 'archive' });

/** 个别格式只支持一部分架构（其余格式的架构由 TARGETS 限定）：appimagetool 与探针 P7c 的实测只覆盖 x86_64。 */
const FORMAT_ARCHES = Object.freeze({ appimage: ['amd64'] });

/** 非压缩包格式的产物文件名后缀。 */
const FORMAT_EXT = Object.freeze({ nsis: '-setup.exe', dmg: '.dmg', deb: '.deb', appimage: '.AppImage' });

/**
 * Debian 版本号：SemVer 的预发布号在 deb 里必须用 ~ 连接才排在正式版之前（1.0.0~rc.1 < 1.0.0）；
 * SemVer 允许的 - 在 deb 版本里是“上游版本 - 修订号”的分隔符，所以预发布标识符里的 - 也换成 ~。
 */
export function debVersion(version) {
  validateVersion(version);
  const i = version.indexOf('-');
  if (i < 0) return version;
  return `${version.slice(0, i)}~${version.slice(i + 1).replaceAll('-', '~')}`;
}

/**
 * 校验打包请求并返回规范化后的对象（含派生的 exe 后缀、归档基名、渠道名与 deb 包名）。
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
  const formats = Object.hasOwn(spec.targets, goos) ? spec.targets[goos] : undefined;
  if (!formats) {
    throw new Error(`产品 ${product} 不提供 ${goos} 版本（只提供 ${Object.keys(spec.targets).join('、')}）`);
  }
  if (!formats.includes(format)) {
    throw new Error(`产品 ${product} 在 ${goos} 上不提供 ${format} 格式（只提供 ${formats.join('、')}）`);
  }
  if (Object.hasOwn(FORMAT_ARCHES, format) && !FORMAT_ARCHES[format].includes(goarch)) {
    throw new Error(`${format} 格式只提供 ${FORMAT_ARCHES[format].join('、')} 架构，得到 ${goarch}`);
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
    // 压缩包扩展名：Windows 用 zip，其余 tar.gz；其他格式见 FORMAT_EXT。
    artifactName: format === 'archive' ? `${baseName}.${goos === 'windows' ? 'zip' : 'tar.gz'}` : `${baseName}${FORMAT_EXT[format]}`,
    archiveFormat: format === 'archive' ? (goos === 'windows' ? 'zip' : 'tar.gz') : null,
    // deb 包名：无桌面服务端版叫 duohelm，桌面版叫 duohelm-desktop（二者 Conflicts，见 packaging/linux/build-deb.mjs）。
    debPackage: format === 'deb' ? (product === 'cli' ? 'duohelm' : 'duohelm-desktop') : null,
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
