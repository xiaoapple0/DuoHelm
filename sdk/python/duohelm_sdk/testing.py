"""测试辅助：零污染沙箱 fixture。仅供测试导入（依赖 pytest，运行期插件进程不会导入本模块）。

与 Go 侧 internal/testsandbox 同一口径：把 HOME / USERPROFILE / XDG_* / APPDATA / LOCALAPPDATA 与临时目录
重定向到测试私有目录，清理代理与 DUOHELM_* / GIT_* 变量。它通过修改本进程环境变量生效，只约束按环境变量取路径的代码；
它不是进程级断网，所以测试仍然不得依赖真实外网。SDK 与插件的测试都经 pytest 的 `-p duohelm_sdk.testing`
（见 sdk/python/pyproject.toml 的 addopts）把它作为 autouse 插件挂上，复用同一份实现，避免各写一份后口径分叉。
"""

from __future__ import annotations

import os
from collections.abc import Iterator
from pathlib import Path

import pytest

_CLEARED_PREFIXES = ("DUOHELM_", "GIT_")
_CLEARED_NAMES = frozenset(
    name.lower() for name in ("HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "NO_PROXY", "GRPC_PROXY")
)


def is_cleared_env_name(name: str) -> bool:
    """该环境变量是否要在沙箱里清掉。大小写无关：POSIX 上 `git_dir`、`http_proxy` 同样会被工具读取。"""
    return name.upper().startswith(_CLEARED_PREFIXES) or name.lower() in _CLEARED_NAMES


@pytest.fixture(autouse=True)
def sandbox(tmp_path: Path, monkeypatch: pytest.MonkeyPatch) -> Iterator[Path]:
    """返回沙箱里的 HOME 目录。作为 autouse 插件加载后自动对每个测试生效。"""
    home = tmp_path / "home"
    home.mkdir()
    for name in ("HOME", "USERPROFILE", "APPDATA", "LOCALAPPDATA"):
        monkeypatch.setenv(name, str(home))
    for name in ("XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_CACHE_HOME", "XDG_STATE_HOME"):
        monkeypatch.setenv(name, str(home / name.lower()))
    scratch = tmp_path / "tmp"
    scratch.mkdir()
    for name in ("TMPDIR", "TMP", "TEMP"):
        monkeypatch.setenv(name, str(scratch))
    for name in list(os.environ):
        if is_cleared_env_name(name):
            monkeypatch.delenv(name)
    yield home
