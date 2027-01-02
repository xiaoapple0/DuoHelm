"""自己编写的假 eltdx：由测试控制建连、答复、推送、探活、K 线查询和断线，不打开任何网络连接。

[FakeSource.import_module] 提供插件用到的那几个模块，直接交给 library.load_library；子进程用例经 [write_package]
在临时目录写出一个同名包。
"""

from __future__ import annotations

import os
import queue
import threading
import time
from collections.abc import Callable, Sequence
from dataclasses import dataclass
from datetime import datetime, timedelta, timezone
from pathlib import Path
from types import SimpleNamespace
from typing import Any

from duohelm_eltdx.library import LinkFactory, load_library

REFRESH, KLINES = 0x0547, 0x052D
SHANGHAI = timezone(timedelta(hours=8))
ENV_MARKER = "ELTDX_FAKE_MARKER"
ENV_HANG = "ELTDX_FAKE_HANG"


@dataclass
class Level:
    price: float
    volume: int


@dataclass
class Quote:
    exchange: str
    code: str
    last_price: float
    last_close_price: float
    open_price: float
    total_hand: int
    update_time_raw: int
    buy_levels: Sequence[Level]
    sell_levels: Sequence[Level]


@dataclass
class Bar:
    time: datetime
    open_price_milli: int
    high_price_milli: int
    low_price_milli: int
    close_price_milli: int
    volume_wire_value: float


def quote(
    symbol: str,
    *,
    last: float = 10.5,
    previous: float = 10.0,
    opening: float = 10.1,
    hand: int = 100,
    clock: int = 0,
    bids: Sequence[tuple[float, int]] = ((10.49, 3), (10.48, 4)),
    asks: Sequence[tuple[float, int]] = ((10.51, 5), (10.52, 6)),
) -> Quote:
    digits, exchange = symbol.split(".")
    return Quote(
        exchange=exchange.lower(),
        code=digits,
        last_price=last,
        last_close_price=previous,
        open_price=opening,
        total_hand=hand,
        update_time_raw=clock,
        buy_levels=[Level(*level) for level in bids],
        sell_levels=[Level(*level) for level in asks],
    )


def bar(day: str, end: str, *, price: int = 10_000, volume: float = 100.0) -> Bar:
    """来源的一根 1 分钟 K 线：时间是结束时刻，价格是千分价。"""
    moment = datetime.fromisoformat(f"{day}T{end}:00").replace(tzinfo=SHANGHAI)
    return Bar(moment, price, price + 30, price - 20, price + 10, volume)


def symbol_from_wire(code: str) -> str:
    return f"{code[2:]}.{code[:2].upper()}"


def _xor(data: bytes) -> bytes:
    return bytes(byte ^ 0x93 for byte in data)


def _marker(code: str) -> bytes:
    """载荷里一条记录的开头：市场字节（深 0、沪 1）加六位代码。"""
    return bytes([{"sz": 0, "sh": 1}[code[:2]]]) + code[2:].encode()


class Payload(bytes):
    """一帧推送的载荷：字节按真实布局带条数和各记录的标记（整体异或 0x93），记录内容另挂在属性上。"""

    records: list[Quote]

    @classmethod
    def of(cls, records: Sequence[Quote]) -> Payload:
        body = b"".join(_marker(record.exchange + record.code) + bytes(8) for record in records)
        payload = cls(_xor(len(records).to_bytes(2, "little") + body))
        payload.records = list(records)
        return payload


class FakeTransport:
    """假的 SocketTransport。"""

    source: FakeSource

    def __init__(
        self,
        *,
        hosts: list[str],
        timeout: float,
        heartbeat_interval: float,
        push_queue_size: int,
        push_queue_bytes: int,
    ) -> None:
        self.host = hosts[0]
        self.timeout = timeout
        self.pushes: queue.Queue[object] = queue.Queue()
        self.subscribed: list[str] = []  # 最近一次订阅请求的代码（600000.SH 格式）
        self.refreshes: list[tuple[list[str], dict[str, int]]] = []
        self.generation = 0
        self.state = "DOWN"
        self.closed = threading.Event()
        self.source.transports.append(self)

    # -- SocketTransport 的接口 ------------------------------------------------------------------

    def connect(self) -> None:
        self.source.connect_hosts.append(self.host)
        self.source.on_connect(self)
        self.generation += 1
        self.state = "READY"

    def close(self) -> None:
        self.state = "DOWN"
        self.closed.set()

    @property
    def diagnostics(self) -> Any:
        actor = SimpleNamespace(
            tcp_generation=self.generation, tcp_state=SimpleNamespace(name=self.state), actor_alive=True
        )
        return SimpleNamespace(actor=actor)

    def poll_push(self, timeout: float | None = 0.0, *, parse: bool = False) -> Any:
        try:
            item = self.pushes.get(timeout=timeout) if timeout else self.pushes.get_nowait()
        except queue.Empty:
            return None
        return SimpleNamespace(msg_type=REFRESH, data=item)

    def sdk_quotes(self, command: int, payload: dict[str, Any]) -> Any:
        assert command == REFRESH
        codes = [symbol_from_wire(code) for code in payload["codes"]]
        self.refreshes.append((codes, dict(payload["cursors"])))
        self.subscribed = codes
        return SimpleNamespace(records=self.source.answer(self, codes))

    def sdk_bars(
        self, command: int, payload: dict[str, Any], *, collect: bool, max_pages: int | None, bar_time: str = "start"
    ) -> Any:
        assert command == KLINES and payload["period"] == "1m" and not collect and bar_time == "start"
        self.source.bar_requests.append((self.host, payload["code"], payload["start"], payload["count"]))
        page = self.source.bars(self, payload["start"], payload["count"])
        return SimpleNamespace() if page is None else SimpleNamespace(bars=page)

    def sdk_security_pages(self, market: str, page_size: int) -> list[Any]:
        self.source.security_requests.append(market)
        return []

    # -- 测试控制 --------------------------------------------------------------------------------

    def push(self, *records: Quote) -> None:
        self.pushes.put(Payload.of(records))

    def push_broken(self) -> None:
        self.pushes.put(b"broken")

    def drop(self) -> None:
        self.state = "DOWN"


class FakeSource:
    """假来源：默认建连成功、订阅逐只答复、查询没有数据。测试换掉 on_connect / answer / bars 来造故障。"""

    def __init__(self) -> None:
        self.transports: list[FakeTransport] = []
        self.connect_hosts: list[str] = []
        self.bar_requests: list[tuple[str, str, int, int]] = []
        self.security_requests: list[str] = []
        self.on_connect: Callable[[FakeTransport], None] = lambda transport: None
        self.answer: Callable[[FakeTransport, list[str]], list[Quote]] = lambda transport, codes: [
            quote(code) for code in codes
        ]
        self.bars: Callable[[FakeTransport, int, int], list[Bar] | None] = lambda transport, start, count: []
        source = self

        class Transport(FakeTransport):
            pass

        Transport.source = source
        self.transport_class: type[FakeTransport] = Transport
        self.modules: dict[str, Any] = {
            "eltdx.transport": SimpleNamespace(SocketTransport=Transport),
            "eltdx.transport.native": SimpleNamespace(
                call_native=call_native, native_module=lambda: SimpleNamespace(parse_command_response=parse)
            ),
            "eltdx._native_models": SimpleNamespace(response_from_dto=response_from_dto),
            "eltdx.protocol.commands": SimpleNamespace(command_code=command_code),
        }

    def import_module(self, name: str) -> Any:
        if name not in self.modules:
            raise ImportError(f"No module named {name!r}")
        return self.modules[name]

    def load(self) -> LinkFactory:
        return load_library(self.import_module)


def call_native(function: Callable[..., Any], /, *args: Any) -> Any:
    return function(*args)


def parse(command: int, response: bytes, payload: dict[str, Any] | None = None) -> object:
    """照库的解析规则：代码最多 100 个；第一条记录不用代码切分，之后的每条都要在代码里，否则整帧失败。"""
    assert command == REFRESH and payload is not None
    codes: list[str] = payload["codes"]
    if len(codes) > 100:
        raise ValueError("codes contains too many items")
    if response == b"broken":
        raise ValueError("unexpected end of payload")
    body = _xor(response)
    count = int.from_bytes(body[:2], "little")
    if isinstance(response, Payload):
        if any(record.exchange + record.code not in codes for record in response.records[1:]):
            raise ValueError("refresh record marker not found")
        return response.records
    # 接口检查自己构造的载荷：只按标记切出代码。
    found = sorted((body.find(_marker(code)), code) for code in codes if _marker(code) in body)
    if len(found) != count:
        raise ValueError("refresh record marker not found")
    return [SimpleNamespace(exchange=code[:2], code=code[2:]) for _, code in found]


def response_from_dto(dto: Any) -> Any:
    return SimpleNamespace(records=dto)


def command_code(name: str) -> int:
    return {"refresh_stream": REFRESH, "klines": KLINES}[name]


# -- 子进程 ----------------------------------------------------------------------------------------


def write_package(directory: Path) -> None:
    """在 directory 下写出名为 eltdx 的假包：导入与建连时写标记文件（路径取自环境变量）。"""
    files = {
        "eltdx/__init__.py": "import eltdx_fake\neltdx_fake.mark('import')\n",
        "eltdx/transport/__init__.py": "import eltdx_fake\nSocketTransport = eltdx_fake.subprocess_transport()\n",
        "eltdx/transport/native.py": (
            "from eltdx_fake import call_native, parse\n"
            "class native_module_type:\n    parse_command_response = staticmethod(parse)\n"
            "def native_module():\n    return native_module_type\n"
        ),
        "eltdx/_native_models.py": "from eltdx_fake import response_from_dto\n",
        "eltdx/protocol/__init__.py": "",
        "eltdx/protocol/commands.py": "from eltdx_fake import command_code\n",
    }
    for name, content in files.items():
        path = directory / name
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_text(content, encoding="utf-8")


def mark(event: str) -> None:
    target = os.environ.get(ENV_MARKER)
    if target:
        with open(target, "a", encoding="utf-8") as stream:
            stream.write(event + "\n")


def subprocess_transport() -> type[FakeTransport]:
    source = FakeSource()
    source.on_connect = lambda transport: mark("connect")

    def bars(transport: FakeTransport, start: int, count: int) -> list[Bar]:
        if os.environ.get(ENV_HANG) == "bars":
            mark("bars")
            time.sleep(600)
        return []

    source.bars = bars
    return source.transport_class
