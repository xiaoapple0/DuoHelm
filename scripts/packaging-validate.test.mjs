/** packaging/lib/validate.mjs 的离线测试：版本号口径、产品/格式/平台矩阵、命名与 probes/ 路径段判定。 */
import assert from 'node:assert/strict';
import test from 'node:test';

import { assertNoForbidden, forbiddenSegment, validateRequest, validateVersion } from '../packaging/lib/validate.mjs';

const ok = { product: 'cli', format: 'archive', version: '1.2.3', goos: 'linux', goarch: 'amd64' };

test('版本号与 internal/update.ParseSemVer 同口径：只接受严格 SemVer', () => {
  for (const v of ['0.0.1', '1.2.3', '10.20.30', '1.0.0-rc.1', '1.0.0-alpha-1', '1.0.0-0.3.7']) assert.equal(validateVersion(v), v);
  for (const v of ['dev', '', 'v1.2.3', '1.2', '1.2.3.4', '01.2.3', '1.02.3', '1.2.03', '1.2.3+build', '1.2.3-', '1.2.3-01', ' 1.2.3', '1.2.3\n', '1.2.3-a b', '1.2.3"', undefined, null, 123]) {
    assert.throws(() => validateVersion(v), /SemVer|版本号/, `应拒绝 ${JSON.stringify(v)}`);
  }
});

test('产品 / 格式 / 平台矩阵白名单，不在其中一律拒绝', () => {
  const r = validateRequest(ok);
  assert.equal(r.baseName, 'duohelm-1.2.3-linux-amd64');
  assert.equal(r.artifactName, 'duohelm-1.2.3-linux-amd64.tar.gz');
  assert.equal(r.channel, 'archive');
  assert.deepEqual(r.binaries, ['duohelm']);

  const win = validateRequest({ ...ok, goos: 'windows' });
  assert.equal(win.artifactName, 'duohelm-1.2.3-windows-amd64.zip');
  assert.deepEqual(win.binaries, ['duohelm.exe']);

  const gw = validateRequest({ product: 'gateway', format: 'nsis', version: '1.2.3', goos: 'windows', goarch: 'amd64' });
  assert.equal(gw.artifactName, 'duohelm-gateway-1.2.3-windows-amd64-setup.exe');
  assert.equal(gw.channel, 'nsis');
  const desk = validateRequest({ product: 'desktop', format: 'nsis', version: '1.2.3', goos: 'windows', goarch: 'amd64' });
  assert.deepEqual(desk.binaries, ['duohelm-desktop.exe', 'duohelm.exe']);
  const green = validateRequest({ product: 'desktop', format: 'archive', version: '1.2.3', goos: 'windows', goarch: 'amd64' });
  assert.equal(green.artifactName, 'duohelm-desktop-1.2.3-windows-amd64.zip');
  assert.equal(green.channel, 'archive');
  assert.deepEqual(green.binaries, ['duohelm-desktop.exe', 'duohelm.exe']);

  for (const bad of [
    { product: 'probe' }, { product: '__proto__' }, { product: 'constructor' }, { format: 'dmg' }, { format: 'toString' },
    { goos: 'freebsd' }, { goarch: '386' }, { goos: 'windows', goarch: 'arm64' },
    { product: 'desktop', format: 'archive', goos: 'linux' }, // 桌面压缩包（绿色版）只有 Windows
    { product: 'desktop', format: 'archive', goos: 'darwin' },
    { product: 'desktop', format: 'nsis', goos: 'linux' }, // NSIS 只在 Windows
    { product: 'gateway', format: 'archive', goos: 'linux' }, // 网关本阶段只有 Windows
    { product: 'cli', format: 'nsis', goos: 'windows' }, // 无桌面版没有安装包
    { version: 'dev' },
  ]) {
    assert.throws(() => validateRequest({ ...ok, ...bad }), Error, `应拒绝 ${JSON.stringify(bad)}`);
  }
  assert.throws(() => validateRequest(undefined), Error);
});

test('probes/ 路径段判定：大小写不敏感，两种分隔符，只按整段匹配', () => {
  assert.equal(forbiddenSegment('app/probes/x'), 'probes');
  assert.equal(forbiddenSegment('PROBES\\x'), 'PROBES');
  assert.equal(forbiddenSegment('probes'), 'probes');
  assert.equal(forbiddenSegment('app/probes-not/x'), null);
  assert.equal(forbiddenSegment('plugins/sim-echo/a.py'), null);
  assert.throws(() => assertNoForbidden(['a/b', 'c/Probes/d']), /probes/i);
  assert.doesNotThrow(() => assertNoForbidden(['a/b', 'c/d']));
});
