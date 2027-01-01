"""假 baostock 与回环假服务端。数据全部人工编造。

假库照抄真实库（0.9.4）里插件依赖的行为：SocketUtil.connect 写全局连接变量、每条消息只调一次 send、
send_msg 吞掉一切异常返回 None、next() 只在当前页满时请求下一页，请求失败时错误码保持原值。
"""

from __future__ import annotations

import json
import socket
import threading
import time
from collections.abc import Callable, Generator
from contextlib import contextmanager
from dataclasses import dataclass
from types import SimpleNamespace
from typing import Any

from duohelm_baostock.library import Library, load_library

END = b"<![CDATA[]]>\n"
PER_PAGE = 3  # 真实库是 2000

SUCCESS = "0"
NO_LOGIN = "10001001"
RECV_FAIL = "10002007"


@dataclass(frozen=True)
class Reply:
    """对一个请求的处置。data 发给客户端；close 发完后断开；delay 是发送前的等待。"""

    data: bytes = b""
    close: bool = False
    delay: float = 0.0


def encode(code: str = SUCCESS, message: str = "success", **body: Any) -> bytes:
    return json.dumps({"code": code, "msg": message, **body}).encode() + END


def error(code: str) -> Reply:
    return Reply(encode(code, "来源说明"))


HANG = Reply()  # 什么都不回，连接保持
CLOSE = Reply(close=True)
HALF = Reply(b'{"code": "0", "ms', close=False)
UNDECODABLE = Reply(b"\xff\xfe" + END)  # send_msg 里解码失败，被库吞掉
GARBLED = Reply(b"not json" + END)  # 收完了，解析时在 send_msg 之外抛出


class Server:
    def __init__(self) -> None:
        self.tables: dict[str, tuple[list[str], list[list[str]]]] = {}
        self.requests: list[dict[str, Any]] = []
        self.connections = 0
        # 按到达顺序逐个消费；None 表示照常答复。
        self.script: list[Reply | None] = []
        self.reply_delay = 0.0
        self.max_outstanding = 0
        self._outstanding = 0
        self._changed = threading.Condition()
        self._sockets: list[socket.socket] = []
        self._threads: list[threading.Thread] = []
        self._listener = socket.create_server(("127.0.0.1", 0))
        self.port: int = self._listener.getsockname()[1]
        self._closed = threading.Event()
        self._spawn(self._accept)

    def _spawn(self, target: Callable[..., None], *args: Any) -> None:
        thread = threading.Thread(target=target, args=args, daemon=True)
        self._threads.append(thread)
        thread.start()

    def _accept(self) -> None:
        self._listener.settimeout(0.05)
        while not self._closed.is_set():
            try:
                conn, _ = self._listener.accept()
            except TimeoutError:
                continue
            except OSError:
                return
            with self._changed:
                self.connections += 1
                self._sockets.append(conn)
            self._spawn(self._serve, conn)

    def _serve(self, conn: socket.socket) -> None:
        conn.settimeout(0.05)
        buffer = b""
        while not self._closed.is_set():
            try:
                chunk = conn.recv(4096)
            except TimeoutError:
                continue
            except OSError:
                break
            if not chunk:
                break
            buffer += chunk
            while b"\n" in buffer:
                line, buffer = buffer.split(b"\n", 1)
                if not self._answer(conn, json.loads(line)):
                    conn.close()
                    return
        conn.close()

    def _answer(self, conn: socket.socket, request: dict[str, Any]) -> bool:
        with self._changed:
            self.requests.append(request)
            self._outstanding += 1
            self.max_outstanding = max(self.max_outstanding, self._outstanding)
            reply = self.script.pop(0) if self.script else None
            self._changed.notify_all()
        if reply is None:
            reply = Reply(self._default(request), delay=self.reply_delay)
        if reply.delay:
            self._closed.wait(reply.delay)
        with self._changed:
            self._outstanding -= 1
        try:
            conn.sendall(reply.data)
        except OSError:
            return False
        return not reply.close

    def _default(self, request: dict[str, Any]) -> bytes:
        if request["method"] == "login":
            return encode()
        fields, rows = self.tables[request["method"]]
        start = (request["page"] - 1) * PER_PAGE
        return encode(fields=fields, rows=rows[start : start + PER_PAGE])

    def wait_requests(self, count: int) -> None:
        with self._changed:
            if not self._changed.wait_for(lambda: len(self.requests) >= count, timeout=10):
                raise AssertionError(f"只收到 {len(self.requests)} 个请求，期望 {count}")

    def methods(self) -> list[str]:
        return [r["method"] for r in self.requests]

    def drop_connections(self) -> None:
        """服务端主动断开现有连接（模拟空闲连接被回收）。"""
        with self._changed:
            sockets, self._sockets = self._sockets, []
        for conn in sockets:
            try:
                conn.shutdown(socket.SHUT_RDWR)
            except OSError:
                pass

    def close(self) -> None:
        self._closed.set()
        self._listener.close()
        deadline = time.monotonic() + 10
        for thread in list(self._threads):
            thread.join(max(0.0, deadline - time.monotonic()))
            assert not thread.is_alive(), "假服务端线程没有退出"


@contextmanager
def serving() -> Generator[Server]:
    server = Server()
    try:
        yield server
    finally:
        server.close()


class FakeBaostock:
    """一套假模块。modules 的键是真实库的模块名。"""

    def __init__(self, server: Server) -> None:
        context = SimpleNamespace()
        constants = SimpleNamespace(
            BAOSTOCK_SERVER_IP="127.0.0.1",
            BAOSTOCK_SERVER_PORT=server.port,
            BAOSTOCK_PER_PAGE_COUNT=PER_PAGE,
            BSERR_SUCCESS=SUCCESS,
            BSERR_NO_LOGIN=NO_LOGIN,
            BSERR_SOCKET_ERR="10002001",
            BSERR_CONNECT_FAIL="10002002",
            BSERR_CONNECT_TIMEOUT="10002003",
            BSERR_RECVCONNECTION_CLOSED="10002004",
            BSERR_SENDSOCK_FAIL="10002005",
            BSERR_SENDSOCK_TIMEOUT="10002006",
            BSERR_RECVSOCK_FAIL=RECV_FAIL,
            BSERR_RECVSOCK_TIMEOUT="10002008",
            BSERR_CODE_INVALIED="10004011",
            BSERR_NO_SUPPORT_CODES_MARKET="10004015",
        )
        self.context = context
        # send_msg 的异常处理本身也可能抛（真实库在非 UTF-8 控制台上打印中文就会）。
        self.handler_raises = False
        fake = self

        class SocketUtil:
            def connect(self, api_key: str) -> None:
                raise AssertionError("会话层必须接管 connect")

        def send_msg(message: str) -> str | None:
            try:
                sock = getattr(context, "default_socket", None)
                if sock is None:
                    return None
                sock.send(bytes(message + "\n", "utf-8"))
                receive = b""
                while True:
                    receive += sock.recv(8192)
                    if receive[-13:] == END:
                        break
                return receive[:-13].decode()
            except Exception as exc:
                if fake.handler_raises:
                    raise UnicodeEncodeError("ascii", "中", 0, 1, "控制台编码不支持") from exc
                return None

        class ResultData:
            def __init__(self) -> None:
                self.error_code = NO_LOGIN
                self.error_msg = ""
                self.data: list[list[str]] = []
                self.fields: list[str] = []
                self.cur_row_num = 0
                self.request: dict[str, Any] = {}

            def load(self) -> None:
                received = send_msg(json.dumps(self.request))
                if received is None:
                    self.error_code, self.error_msg = RECV_FAIL, "网络接收错误。"
                    return
                body = json.loads(received)
                self.error_code, self.error_msg = body["code"], body["msg"]
                if self.error_code == SUCCESS:
                    self.data = body.get("rows", [])
                    self.fields = body.get("fields", [])

            def next(self) -> bool:
                if not self.data:
                    return False
                if self.cur_row_num < len(self.data):
                    return True
                if len(self.data) < PER_PAGE:
                    return False
                self.request["page"] += 1
                received = send_msg(json.dumps(self.request))
                if received is None:
                    return False
                body = json.loads(received)
                self.error_code, self.error_msg = body["code"], body["msg"]
                if self.error_code != SUCCESS:
                    return False
                self.data, self.cur_row_num = body["rows"], 0
                return bool(self.data)

            def get_row_data(self) -> list[str]:
                row = self.data[self.cur_row_num]
                self.cur_row_num += 1
                return row

        def query(method: str, *args: str) -> ResultData:
            result = ResultData()
            result.request = {"method": method, "page": 1, "args": list(args)}
            result.load()
            return result

        def login() -> ResultData:
            SocketUtil().connect("0")
            return query("login")

        def query_history_k_data_plus(
            code: str, fields: str, start_date: str, end_date: str, frequency: str, adjustflag: str
        ) -> ResultData:
            method = f"query_history_k_data_plus_{frequency}"
            return query(method, code, fields, start_date, end_date, adjustflag)

        def query_adjust_factor(code: str, start_date: str, end_date: str) -> ResultData:
            return query("query_adjust_factor", code, start_date, end_date)

        def query_trade_dates(start_date: str, end_date: str) -> ResultData:
            return query("query_trade_dates", start_date, end_date)

        def query_hs300_stocks() -> ResultData:
            return query("query_hs300_stocks")

        self.modules: dict[str, Any] = {
            "baostock": SimpleNamespace(
                login=login,
                query_history_k_data_plus=query_history_k_data_plus,
                query_adjust_factor=query_adjust_factor,
                query_trade_dates=query_trade_dates,
                query_hs300_stocks=query_hs300_stocks,
            ),
            "baostock.util.socketutil": SimpleNamespace(SocketUtil=SocketUtil, send_msg=send_msg),
            "baostock.common.context": context,
            "baostock.common.contants": constants,
            "baostock.data.resultset": SimpleNamespace(ResultData=ResultData),
        }

    def load(self) -> Library:
        return load_library(self.modules.__getitem__)
