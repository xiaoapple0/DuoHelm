"""就绪文件的原子发布。

内核等待 DUOHELM_READY_FILE 出现后才会拨号，所以插件必须保证内核读到的永远是完整内容：
先在同目录写临时文件（POSIX 权限 0600），再用 os.replace 原子重命名到目标路径。
Windows 上 chmod(0o600) 不设置 NTFS DACL，隔离靠内核创建的私有目录（受保护的 DACL，对子对象可继承）与会话 Token。
"""

from __future__ import annotations

import contextlib
import os
import tempfile
import time

# Windows 上目标文件刚被内核（或杀毒软件）短暂打开时 os.replace 会抛 PermissionError；有界重试。
_REPLACE_ATTEMPTS = 25
_REPLACE_PAUSE_SECONDS = 0.02


def publish_ready_file(path: str, endpoint: str) -> None:
    """把 endpoint 原样（不规范化、不加换行）原子发布到 path。"""
    directory = os.path.dirname(path)
    fd, tmp = tempfile.mkstemp(dir=directory, prefix=os.path.basename(path) + ".tmp-")
    try:
        with os.fdopen(fd, "wb") as f:
            f.write(endpoint.encode("utf-8"))
            f.flush()
        if os.name == "posix":
            os.chmod(tmp, 0o600)  # mkstemp 已是 0600，这里显式收紧，不依赖实现细节
        _replace_with_retry(tmp, path)
    except BaseException:
        with contextlib.suppress(OSError):
            os.unlink(tmp)
        raise


def _replace_with_retry(src: str, dst: str) -> None:
    for attempt in range(_REPLACE_ATTEMPTS):
        try:
            os.replace(src, dst)
            return
        except PermissionError:
            if os.name != "nt" or attempt == _REPLACE_ATTEMPTS - 1:
                raise
            time.sleep(_REPLACE_PAUSE_SECONDS)
