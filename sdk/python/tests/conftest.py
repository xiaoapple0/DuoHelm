"""零污染测试沙箱：每个测试都在私有目录与受控环境变量下运行，不读写宿主机真实配置或凭证。

与 Go 侧 internal/testsandbox 同一口径：把 HOME / USERPROFILE / XDG_* / APPDATA / LOCALAPPDATA 与临时目录
重定向到测试私有目录，清理代理与 DUOHELM_* 变量。它通过修改本进程环境变量生效，只约束按环境变量取路径的代码；
它不是进程级断网，所以测试仍然不得依赖真实外网。
"""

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
