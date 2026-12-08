"""publish_ready_file：同目录临时文件 + os.replace 原子发布。"""

import os
import stat
import sys
from pathlib import Path

import pytest

from duohelm_sdk import ready
from duohelm_sdk.ready import publish_ready_file


@pytest.fixture
def work(tmp_path: Path) -> Path:
    """只含本测试产物的空目录（tmp_path 里还放着沙箱的 home / tmp）。"""
    directory = tmp_path / "work"
    directory.mkdir()
    return directory


def test_publishes_exact_bytes_without_newline(work: Path) -> None:
    target = work / "ready"
    publish_ready_file(str(target), "127.0.0.1:43210")
    assert target.read_bytes() == b"127.0.0.1:43210"
    assert [p.name for p in work.iterdir()] == ["ready"], "不得残留临时文件"


def test_overwrites_an_existing_file_atomically(work: Path) -> None:
    target = work / "ready"
    target.write_bytes(b"stale")
    publish_ready_file(str(target), "127.0.0.1:1")
    assert target.read_bytes() == b"127.0.0.1:1"


@pytest.mark.skipif(sys.platform == "win32", reason="Windows 的 chmod 不设置 NTFS DACL")
def test_ready_file_is_private_on_posix(work: Path) -> None:
    target = work / "ready"
    publish_ready_file(str(target), "x")
    assert stat.S_IMODE(target.stat().st_mode) == 0o600


def test_target_appears_only_through_os_replace_of_a_sibling_temp(work: Path, monkeypatch: pytest.MonkeyPatch) -> None:
    # 目标路径在 os.replace 之前必须不存在（内核看不到半成品），且临时文件与目标同目录（同卷，replace 才是原子的）。
    target = work / "ready"
    calls: list[tuple[str, str, bool, bytes]] = []
    real_replace = os.replace

    def spy(src: str | os.PathLike[str], dst: str | os.PathLike[str]) -> None:
        calls.append((str(src), str(dst), target.exists(), Path(src).read_bytes()))
        real_replace(src, dst)

    monkeypatch.setattr(ready.os, "replace", spy)
    publish_ready_file(str(target), "127.0.0.1:7")
    assert len(calls) == 1
    src, dst, existed_before, content = calls[0]
    assert (Path(src).parent, dst) == (work, str(target))
    assert (existed_before, content) == (False, b"127.0.0.1:7"), "replace 之前目标不得存在，临时文件须已写完整"


def test_failed_replace_cleans_the_temp_file_and_leaves_no_target(work: Path, monkeypatch: pytest.MonkeyPatch) -> None:
    def boom(src: object, dst: object) -> None:
        raise OSError("磁盘错误")

    monkeypatch.setattr(ready.os, "replace", boom)
    with pytest.raises(OSError, match="磁盘错误"):
        publish_ready_file(str(work / "ready"), "x")
    assert list(work.iterdir()) == []


def test_permission_error_is_retried_only_on_windows(work: Path, monkeypatch: pytest.MonkeyPatch) -> None:
    attempts = 0
    real_replace = os.replace

    def flaky(src: str | os.PathLike[str], dst: str | os.PathLike[str]) -> None:
        nonlocal attempts
        attempts += 1
        if attempts < 3:
            raise PermissionError("目标被短暂占用")
        real_replace(src, dst)

    monkeypatch.setattr(ready.os, "replace", flaky)
    monkeypatch.setattr(ready, "_REPLACE_PAUSE_SECONDS", 0)
    target = work / "ready"
    if os.name == "nt":
        publish_ready_file(str(target), "ok")
        assert (attempts, target.read_bytes()) == (3, b"ok")
    else:
        with pytest.raises(PermissionError):
            publish_ready_file(str(target), "ok")
        assert attempts == 1


def test_missing_directory_raises_and_creates_nothing(work: Path) -> None:
    with pytest.raises(OSError):
        publish_ready_file(str(work / "nope" / "ready"), "x")
    assert list(work.iterdir()) == []
