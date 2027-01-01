"""延迟加载 baostock，并检查插件用到的函数、属性与常量都在。

baostock 会带入 pandas，导入较慢（握手时限默认只有 5 秒），所以不在启动时导入。这里用 importlib 加载、
用 Protocol 描述用到的部分：sdk/python 的环境不装 baostock 也能做类型检查和测试。

`python -m duohelm_baostock.library` 只做这项检查，并核对库里的服务器地址与 duohelm.toml 一致，不联网。
"""

from __future__ import annotations

import importlib
import inspect
import sys
import tomllib
from collections.abc import Callable
from dataclasses import dataclass
from pathlib import Path
from typing import Any, Protocol, cast

MANIFEST = Path(__file__).resolve().parents[1] / "duohelm.toml"


class Result(Protocol):
    """baostock 的 ResultData 里会话层用到的部分。"""

    error_code: str
    error_msg: str
    data: list[list[str]]
    fields: list[str]

    def next(self) -> bool: ...

    def get_row_data(self) -> list[str]: ...


class Api(Protocol):
    """baostock 包顶层的函数。日期格式不对时库会返回 None。"""

    def login(self) -> Result | None: ...

    def query_history_k_data_plus(
        self, code: str, fields: str, start_date: str, end_date: str, frequency: str, adjustflag: str
    ) -> Result | None: ...

    def query_adjust_factor(self, code: str, start_date: str, end_date: str) -> Result | None: ...

    def query_trade_dates(self, start_date: str, end_date: str) -> Result | None: ...

    def query_hs300_stocks(self) -> Result | None: ...


@dataclass(frozen=True)
class Library:
    api: Api
    # SocketUtil 类：会话层替换它的 connect。
    socket_util: type
    # baostock.common.context：库的全局连接变量 default_socket 放在这里。
    context: Any
    host: str
    port: int
    per_page: int
    success_code: str
    no_login_code: str
    network_codes: frozenset[str]
    # 网络类里“接收错误”这一个：库在本地解析失败时也返回它。
    receive_code: str
    # 来源不认这个品种或代码。
    invalid_codes: frozenset[str]


class LibraryError(Exception):
    """baostock 缺少插件用到的部分。"""


# 函数名 → 插件调用它时传的实参个数（签名对不上同样算缺失）。
_API = {
    "login": 0,
    "query_history_k_data_plus": 6,
    "query_adjust_factor": 3,
    "query_trade_dates": 2,
    "query_hs300_stocks": 0,
}
_NETWORK_CODES = (
    "BSERR_SOCKET_ERR",
    "BSERR_CONNECT_FAIL",
    "BSERR_CONNECT_TIMEOUT",
    "BSERR_RECVCONNECTION_CLOSED",
    "BSERR_SENDSOCK_FAIL",
    "BSERR_SENDSOCK_TIMEOUT",
    "BSERR_RECVSOCK_FAIL",
    "BSERR_RECVSOCK_TIMEOUT",
)
_INVALID_CODES = ("BSERR_CODE_INVALIED", "BSERR_NO_SUPPORT_CODES_MARKET")
_RESULT_ATTRS = ("error_code", "error_msg", "data", "fields", "next", "get_row_data")


def _accepts(fn: Any, args: int) -> bool:
    try:
        inspect.signature(fn).bind(*([""] * args))
    except (TypeError, ValueError):
        return False
    return True


def load_library(import_module: Callable[[str], Any] = importlib.import_module) -> Library:
    api = import_module("baostock")
    socketutil = import_module("baostock.util.socketutil")
    context = import_module("baostock.common.context")
    constants = import_module("baostock.common.contants")  # 库里就是这个拼写
    resultset = import_module("baostock.data.resultset")

    missing: list[str] = []
    for name, args in _API.items():
        fn = getattr(api, name, None)
        if not callable(fn) or not _accepts(fn, args):
            missing.append(f"baostock.{name}（{args} 个参数）")
    socket_util = getattr(socketutil, "SocketUtil", None)
    connect = getattr(socket_util, "connect", None)
    if not isinstance(socket_util, type) or not _accepts(connect, 2):  # self 与 api_key
        missing.append("SocketUtil.connect(self, api_key)")
    if not callable(getattr(socketutil, "send_msg", None)):
        missing.append("socketutil.send_msg")

    def constant(name: str, kind: type) -> Any:
        value = getattr(constants, name, None)
        if not isinstance(value, kind):
            missing.append(f"contants.{name}")
            return kind()
        return value

    host = constant("BAOSTOCK_SERVER_IP", str)
    port = constant("BAOSTOCK_SERVER_PORT", int)
    per_page = constant("BAOSTOCK_PER_PAGE_COUNT", int)
    success = constant("BSERR_SUCCESS", str)
    no_login = constant("BSERR_NO_LOGIN", str)
    network = frozenset(cast(str, constant(name, str)) for name in _NETWORK_CODES)
    receive = constant("BSERR_RECVSOCK_FAIL", str)
    invalid = frozenset(cast(str, constant(name, str)) for name in _INVALID_CODES)

    result_class = getattr(resultset, "ResultData", None)
    if not callable(result_class):
        missing.append("resultset.ResultData")
    else:
        result = result_class()
        missing.extend(f"ResultData.{name}" for name in _RESULT_ATTRS if not hasattr(result, name))

    if missing:
        raise LibraryError("baostock 缺少插件用到的部分：" + "、".join(missing))
    return Library(
        api=cast(Api, api),
        socket_util=cast(type, socket_util),
        context=context,
        host=host,
        port=port,
        per_page=per_page,
        success_code=success,
        no_login_code=no_login,
        network_codes=network,
        receive_code=receive,
        invalid_codes=invalid,
    )


def check_manifest(library: Library, manifest: Path = MANIFEST) -> None:
    declared = tomllib.loads(manifest.read_text(encoding="utf-8"))["permissions"]["network"]
    expected = [f"tcp://{library.host}:{library.port}"]
    if declared != expected:
        raise LibraryError(f"清单的 permissions.network 是 {declared}，库里的服务器地址是 {expected}")


def utf8_output() -> None:
    """Windows 上接管道的输出用本地编码（例如 cp1252），打印中文会抛 UnicodeEncodeError；baostock 库也打印中文。"""
    for stream in (sys.stdout, sys.stderr):
        reconfigure = getattr(stream, "reconfigure", None)
        if reconfigure is not None:
            reconfigure(encoding="utf-8", errors="backslashreplace")


def main(load: Callable[[], Library] = load_library, manifest: Path = MANIFEST) -> int:
    utf8_output()
    try:
        library = load()
        check_manifest(library, manifest)
    except (LibraryError, ImportError) as exc:
        print(f"baostock 检查失败：{exc}", file=sys.stderr)
        return 1
    print(f"baostock 检查通过：用到的部分都在，服务器地址 {library.host}:{library.port} 与清单一致")
    return 0


if __name__ == "__main__":
    sys.exit(main())
