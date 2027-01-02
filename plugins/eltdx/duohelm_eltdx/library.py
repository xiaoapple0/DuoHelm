"""唯一接触 eltdx 的地方：延迟加载、检查用到的接口、包装成“一个连接”。

启动、握手和 Health 不导入本模块以外的任何 eltdx 代码，本模块自己也只在第一次 [load_library] 时经 importlib 加载它，
用 Protocol 描述用到的部分，所以 sdk/python 的环境不装 eltdx 也能做类型检查和测试。

以下结论来自阅读锁定版本（3.4.3）的源码，升级版本时要重新核对：

- 只用单连接的 `SocketTransport`，只给它一个地址：它不测速、不换服务器、导入和建连时不联网检查更新也不写文件。
- 它在连接断开后的下一次请求时会自动重连同一地址，且关不掉。本模块记下建连时的连接代次，代次或状态一变就报告断开，
  由调用方关闭整个连接，重连和选服务器只由插件决定。
- 订阅是 0x0547：请求返回各代码自游标以来的数据，服务端之后主动推帧；续期就是带整组代码再发一次。协议没有退订命令，
  退订只是续期时不再带上，之后迟到的推送由调用方丢弃。
- 原生解析靠传入的代码表切分一帧里的记录（最多 100 个）：第一条不用匹配，之后每条都要在表里，否则整帧报
  marker not found（不会静默并进相邻记录）。记录以市场字节（深 0、沪 1）加六位代码开头，载荷整体异或 0x93。
  满 100 只的连接换过名单后，当前代码和退订代码放不进一张表，这时只传这一帧里实际出现的那些。
- 沪市代码表的价格精度登记在原生扩展里，整个进程共用：任一连接拉过一次，其他连接、重连后的连接和推送帧的
  解析都用得到（对照本机回环上的假服务器实测）。
- 推送队列有界，满了丢最旧的帧，下一次 poll 会抛错（不是静默丢弃）。
- 库解析推送帧时不带代码列表，一帧多条记录就会失败，所以这里取原始帧，带上本连接的代码列表自己调解析。

`python -m duohelm_eltdx.library` 只做接口检查，并核对服务器地址与 duohelm.toml 一致，不联网。
"""

from __future__ import annotations

import importlib
import inspect
import sys
import threading
import tomllib
from collections.abc import Callable, Sequence
from datetime import datetime
from pathlib import Path
from typing import Any, Protocol

MANIFEST = Path(__file__).resolve().parents[1] / "duohelm.toml"
INSTALL_COMMAND = "uv sync --frozen --directory plugins/eltdx"

# 固定的行情服务器。取自锁定版本 eltdx 自带的列表，且同时出现在以 MIT 许可公开的 injoyai/tdx 地址表里。
# 清单与 duohelm.toml 的 permissions.network 一致（`python -m duohelm_eltdx.library` 与单元测试核对）。
SERVERS: tuple[str, ...] = (
    "116.205.183.150:7709",
    "111.230.186.52:7709",
    "124.71.187.122:7709",
    "122.51.120.217:7709",
    "124.70.133.119:7709",
    "111.229.247.189:7709",
    "101.35.121.35:7709",
    "81.70.151.186:7709",
)

# 库按代码前缀推断价格小数位时认作三位小数的前缀；沪市 5 开头但不在其中的代码要先拉一次代码表。
_THREE_DECIMAL_PREFIXES = ("50", "51", "52", "53", "56", "58")
_SECURITY_PAGE_SIZE = 1600
_HEARTBEAT_SECONDS = 30.0
_PUSH_QUEUE_FRAMES = 8192
_PUSH_QUEUE_BYTES = 32 * 1024 * 1024
_CODE_LIMIT = 100  # 库的刷新解析器一次最多接受的代码数
_RETIRED_LIMIT = 400  # 一个连接上记住的最近退订代码数
_CURSOR_REWIND_SECONDS = 3600


class LibraryError(Exception):
    """eltdx 没有安装，或缺少插件用到的部分。"""


class LinkError(Exception):
    """连接建立、请求、推送失败，或连接已经断开。调用方应关闭这个连接。"""


class Level(Protocol):
    @property
    def price(self) -> float: ...
    @property
    def volume(self) -> int: ...


class Quote(Protocol):
    """eltdx 的 QuoteRefreshRecord 里插件用到的部分。"""

    @property
    def exchange(self) -> str: ...
    @property
    def code(self) -> str: ...
    @property
    def last_price(self) -> float: ...
    @property
    def last_close_price(self) -> float: ...
    @property
    def open_price(self) -> float: ...
    @property
    def total_hand(self) -> int: ...
    @property
    def update_time_raw(self) -> int: ...
    @property
    def buy_levels(self) -> Sequence[Level]: ...
    @property
    def sell_levels(self) -> Sequence[Level]: ...


class SourceBar(Protocol):
    """eltdx 的 KlineBar 里插件用到的部分。价格是千分之一元的整数。"""

    @property
    def time(self) -> datetime: ...
    @property
    def open_price_milli(self) -> int: ...
    @property
    def high_price_milli(self) -> int: ...
    @property
    def low_price_milli(self) -> int: ...
    @property
    def close_price_milli(self) -> int: ...
    @property
    def volume_wire_value(self) -> float: ...


class Link(Protocol):
    """一个到行情服务器的连接。除 close 外只由持有它的那一个线程调用；代码一律是 `600000.SH` 格式。"""

    def connect(self) -> None: ...

    def refresh(self, symbols: Sequence[str], fresh: Sequence[str]) -> list[Quote]:
        """订阅并续期整组代码（最多 100 只）。fresh 里的代码从头订阅；返回服务端这次答复的行情。"""
        ...

    def poll(self, timeout: float) -> list[Quote] | None:
        """取一帧推送；没有时返回 None，空帧返回空列表。"""
        ...

    def alive(self) -> bool:
        """connect 建立的那条连接是否还在。"""
        ...

    def bars(self, symbol: str, start: int, count: int) -> list[SourceBar]:
        """一页 1 分钟 K 线；start 从最新一根往前数，页内按时间升序。空列表表示来源明确答复没有数据。"""
        ...

    def close(self) -> None: ...


LinkFactory = Callable[[str, float], Link]


def _wire_code(symbol: str) -> str:
    digits, exchange = symbol.split(".")
    return exchange.lower() + digits


def _record_marker(code: str) -> bytes:
    return (b"\x00" if code.startswith("sz") else b"\x01") + code[2:].encode()


def _mask(data: bytes) -> bytes:
    """刷新载荷的异或掩码，正反相同。"""
    return bytes(byte ^ 0x93 for byte in data)


def _day_seconds(raw: int) -> int:
    """HHMMSS → 当天第几秒。"""
    return raw // 10_000 * 3600 + raw // 100 % 100 * 60 + raw % 100


class _Eltdx:
    """加载到的 eltdx 接口；[open] 建一个连接对象（不联网，connect 才联网）。"""

    def __init__(self, import_module: Callable[[str], Any]) -> None:
        missing: list[str] = []

        def module(name: str) -> Any:
            try:
                return import_module(name)
            except Exception as exc:  # 缺包是 ImportError；本地扩展损坏等还可能抛别的
                raise LibraryError(f"eltdx 没有安装或不完整（{exc}）") from exc

        transport = module("eltdx.transport")
        native = module("eltdx.transport.native")
        models = module("eltdx._native_models")
        commands = module("eltdx.protocol.commands")

        def need(owner: Any, name: str, label: str) -> Any:
            value = getattr(owner, name, None)
            if not callable(value):
                missing.append(label)
            return value

        def accepts(fn: Any, label: str, *args: Any, **kwargs: Any) -> None:
            try:
                inspect.signature(fn).bind(*args, **kwargs)
            except (TypeError, ValueError):
                missing.append(f"{label} 的参数")

        self.transport_class = need(transport, "SocketTransport", "SocketTransport")
        accepts(
            self.transport_class,
            "SocketTransport",
            hosts=[],
            timeout=1.0,
            heartbeat_interval=1.0,
            push_queue_size=1,
            push_queue_bytes=1,
        )
        for name, args, kwargs in (
            ("connect", 0, {}),
            ("close", 0, {}),
            ("poll_push", 1, {"parse": False}),
            ("sdk_quotes", 2, {}),
            ("sdk_bars", 2, {"collect": False, "max_pages": None, "bar_time": "start"}),
            ("sdk_security_pages", 2, {}),
        ):
            method = need(self.transport_class, name, f"SocketTransport.{name}")
            accepts(method, f"SocketTransport.{name}", None, *([None] * args), **kwargs)
        if not isinstance(getattr(self.transport_class, "diagnostics", None), property):
            missing.append("SocketTransport.diagnostics")
        self.call_native = need(native, "call_native", "call_native")
        self.native_module = need(native, "native_module", "native_module")
        self.response_from_dto = need(models, "response_from_dto", "response_from_dto")
        self.command_code = need(commands, "command_code", "command_code")
        if missing:
            raise LibraryError("eltdx 缺少插件用到的部分：" + "、".join(missing))
        try:
            self.refresh_command = int(self.command_code("refresh_stream"))
            self.klines_command = int(self.command_code("klines"))
            self.parse = self.native_module().parse_command_response
        except Exception as exc:
            raise LibraryError(f"eltdx 缺少插件用到的部分：{exc}") from exc
        self.metadata_lock = threading.Lock()
        self.metadata_loaded = False

    def transport(self, server: str, timeout: float) -> Any:
        return self.transport_class(
            hosts=[server],
            timeout=timeout,
            heartbeat_interval=_HEARTBEAT_SECONDS,
            push_queue_size=_PUSH_QUEUE_FRAMES,
            push_queue_bytes=_PUSH_QUEUE_BYTES,
        )

    def open(self, server: str, timeout: float) -> Link:
        try:
            transport = self.transport(server, timeout)
        except Exception as exc:
            raise LinkError(f"创建连接失败：{exc}") from exc
        return _EltdxLink(self, transport)

    def parse_quotes(self, command: int, data: Any, codes: list[str]) -> list[Quote]:
        page = self.response_from_dto(self.call_native(self.parse, command, data, {"codes": codes}))
        return list(page.records)


class _EltdxLink:
    def __init__(self, library: _Eltdx, transport: Any) -> None:
        self._library = library
        self._transport = transport
        self._generation: int | None = None
        self._cursors: dict[str, int] = {}
        # 最近退订的代码：协议没有退订命令，之后的帧里仍可能有它们，解析时要认得。
        self._retired: dict[str, None] = {}

    def connect(self) -> None:
        try:
            self._transport.connect()
            self._generation = self._transport.diagnostics.actor.tcp_generation
        except Exception as exc:
            raise LinkError(f"连接失败：{exc}") from exc

    def alive(self) -> bool:
        try:
            actor = self._transport.diagnostics.actor
            return bool(
                actor is not None
                and actor.actor_alive
                and actor.tcp_state.name == "READY"
                and actor.tcp_generation == self._generation
            )
        except Exception:
            return False

    def refresh(self, symbols: Sequence[str], fresh: Sequence[str]) -> list[Quote]:
        codes = [_wire_code(symbol) for symbol in symbols]
        for symbol in fresh:
            self._cursors.pop(_wire_code(symbol), None)
        self._retired.update(dict.fromkeys(code for code in self._cursors if code not in codes))
        self._cursors = {code: self._cursors.get(code, 0) for code in codes}
        for code in codes:
            self._retired.pop(code, None)
        for code in list(self._retired)[:-_RETIRED_LIMIT]:
            del self._retired[code]
        try:
            self._load_metadata(codes)
            page = self._transport.sdk_quotes(
                self._library.refresh_command, {"codes": codes, "cursors": dict(self._cursors)}
            )
            return self._remember(list(page.records))
        except Exception as exc:
            raise LinkError(f"订阅请求失败：{exc}") from exc

    def _load_metadata(self, codes: list[str]) -> None:
        """库按前缀推断小数位；沪市其他 5 开头的基金要靠代码表里的精度，否则价格会差十倍。进程内只拉一次。"""
        if not any(code.startswith("sh5") and code[2:4] not in _THREE_DECIMAL_PREFIXES for code in codes):
            return
        with self._library.metadata_lock:
            if not self._library.metadata_loaded:
                self._transport.sdk_security_pages("sh", _SECURITY_PAGE_SIZE)
                self._library.metadata_loaded = True

    def _remember(self, records: list[Quote]) -> list[Quote]:
        """记下各代码的续期游标（服务端的更新时间原始值，HHMMSS）。"""
        for record in records:
            code = record.exchange + record.code
            old = self._cursors.get(code)
            if old is None:
                continue
            new = record.update_time_raw
            # 排队的旧推送在订阅答复之后才处理，不能让游标后退；后退超过一小时是换了交易日，照常更新。
            if new >= old or _day_seconds(old) - _day_seconds(new) > _CURSOR_REWIND_SECONDS:
                self._cursors[code] = new
        return records

    def _split_codes(self, data: bytes) -> list[str]:
        """切分这一帧用的代码表。"""
        known = [*self._cursors, *self._retired]
        if len(known) <= _CODE_LIMIT:
            return known
        body = _mask(data)
        return [code for code in known if _record_marker(code) in body]

    def poll(self, timeout: float) -> list[Quote] | None:
        try:
            frame = self._transport.poll_push(timeout, parse=False)
            if frame is None:
                return None
            if frame.msg_type != self._library.refresh_command:
                raise LinkError(f"收到认不出的推送类型 {frame.msg_type:#06x}")
            return self._remember(
                self._library.parse_quotes(self._library.refresh_command, frame.data, self._split_codes(frame.data))
            )
        except LinkError:
            raise
        except Exception as exc:  # 解析失败或推送队列溢出：不知道哪只代码有缺口
            raise LinkError(f"推送读取失败：{exc}") from exc

    def bars(self, symbol: str, start: int, count: int) -> list[SourceBar]:
        payload = {
            "code": _wire_code(symbol),
            "period": "1m",
            "start": start,
            "count": count,
            "adjust": None,
            "anchor_date": None,
            "kind": "stock",
            "include_raw": False,
        }
        try:
            series = self._transport.sdk_bars(
                self._library.klines_command, payload, collect=False, max_pages=None, bar_time="start"
            )
            # 没有 bars 属性就说不清是没有数据还是失败，按失败处理。
            return list(series.bars)
        except Exception as exc:
            raise LinkError(f"K 线查询失败：{exc}") from exc

    def close(self) -> None:
        self._transport.close()


def load_library(import_module: Callable[[str], Any] = importlib.import_module) -> LinkFactory:
    return _Eltdx(import_module).open


def check_manifest(manifest: Path = MANIFEST) -> None:
    declared = tomllib.loads(manifest.read_text(encoding="utf-8"))["permissions"]["network"]
    expected = [f"tcp://{server}" for server in SERVERS]
    if declared != expected:
        raise LibraryError(f"清单的 permissions.network 是 {declared}，插件的服务器清单是 {expected}")


def check_parsers(library: _Eltdx) -> None:
    """用构造的两条记录走一遍库的解析入口和连接对象的构造（不联网），确认参数形状和记录开头的布局没有变。"""
    try:
        library.transport(SERVERS[0], 1.0).diagnostics  # noqa: B018 - 只要求可读
        sample = ["sh600000", "sz000001"]
        body = len(sample).to_bytes(2, "little") + b"".join(_record_marker(code) + b"\x01" * 80 for code in sample)
        records = library.parse_quotes(library.refresh_command, _mask(body), sample)
        if [record.exchange + record.code for record in records] != sample:
            raise LibraryError("eltdx 的解析入口与插件用法不符：构造的两条记录没有按代码切开")
    except LibraryError:
        raise
    except Exception as exc:
        raise LibraryError(f"eltdx 的解析入口与插件用法不符：{exc}") from exc


def utf8_output() -> None:
    """Windows 上接管道的输出用本地编码（例如 cp1252），打印中文会抛 UnicodeEncodeError。"""
    for stream in (sys.stdout, sys.stderr):
        reconfigure = getattr(stream, "reconfigure", None)
        if reconfigure is not None:
            reconfigure(encoding="utf-8", errors="backslashreplace")


def main(import_module: Callable[[str], Any] = importlib.import_module, manifest: Path = MANIFEST) -> int:
    utf8_output()
    try:
        library = _Eltdx(import_module)
        check_parsers(library)
        check_manifest(manifest)
    except LibraryError as exc:
        print(f"eltdx 检查失败：{exc}（安装：{INSTALL_COMMAND}）", file=sys.stderr)
        return 1
    print(f"eltdx 检查通过：用到的接口都在，{len(SERVERS)} 个服务器地址与清单一致")
    return 0


if __name__ == "__main__":
    sys.exit(main())
