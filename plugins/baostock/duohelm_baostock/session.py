"""与 baostock 的会话：接管连接、登录、串行、超时、请求计数与上限、重新登录、翻页。

baostock 的协议代码原样使用，只把 SocketUtil.connect 换成本模块的实现，给连接套一层守卫：

- 库每发一条消息恰好调用一次 send（登录和翻页都算），守卫在那里计数并检查上限；
- 库没有超时，对端关闭时接收循环会空转，守卫给收发设时限、把空读当作失败；
- 库会吞掉异常（翻页失败时 next() 只返回 False，看起来和读完一样），守卫把失败原因记在当前调用里，
  所以每次库调用返回后先看这个原因，再看库的错误码。

退出或作废会话时只关闭连接，不调用 logout()：它会多发一次不属于任何调用的请求。
"""

from __future__ import annotations

import enum
import errno
import select
import socket
import threading
import time
from collections.abc import Callable
from dataclasses import dataclass
from functools import partial
from typing import TypeVar

from duohelm_baostock.library import Api, Library, Result, load_library

CONNECT_TIMEOUT_SECONDS = 15.0
# 从发送到收完一次响应的总时限，不是每次 recv 各算一次。
RESPONSE_TIMEOUT_SECONDS = 60.0
POLL_SECONDS = 0.5
# 1 个执行、3 个等待。SDK 默认 16 个工作线程，不设上限会占满线程、让 Health 超时。
MAX_ADMITTED = 4

# send_msg 靠这个结尾判断响应收完了。
_END = b"<![CDATA[]]>\n"
_IN_PROGRESS = {0, errno.EINPROGRESS, errno.EWOULDBLOCK, getattr(errno, "WSAEWOULDBLOCK", errno.EWOULDBLOCK)}
_MESSAGE_LIMIT = 200


class Kind(enum.Enum):
    INVALID_ARGUMENT = enum.auto()
    UNAVAILABLE = enum.auto()
    RESOURCE_EXHAUSTED = enum.auto()
    INTERNAL = enum.auto()
    CANCELLED = enum.auto()


class SessionError(Exception):
    """一次查询失败。upstream_requests 是失败前已经计下的请求次数。"""

    def __init__(self, kind: Kind, message: str, *, relogin: bool = False) -> None:
        super().__init__(message)
        self.kind = kind
        self.message = message
        # 会话失效或连接断开：换一个新会话可能成功。
        self.relogin = relogin
        self.upstream_requests = 0


@dataclass(frozen=True)
class Table:
    """读完所有页的查询结果。"""

    fields: list[str]
    rows: list[list[str]]
    upstream_requests: int


Query = Callable[[Api], "Result | None"]
_T = TypeVar("_T")


class _Call:
    """一次查询的计数与守卫记下的失败原因。"""

    def __init__(self, max_requests: int, cancelled: Callable[[], bool]) -> None:
        self.max_requests = max_requests
        self.cancelled = cancelled
        self.used = 0
        self.failure: SessionError | None = None

    def fail(self, kind: Kind, message: str, *, relogin: bool = False) -> OSError:
        """记下第一个失败原因，返回一个可以抛进库里的异常（库会吞掉它）。"""
        if self.failure is None:
            self.failure = SessionError(kind, message, relogin=relogin)
        return OSError(message)


class _Guard:
    """套在真实 socket 外面，只提供库会用到的 send、recv、close。"""

    def __init__(self, sock: socket.socket, session: Session) -> None:
        self._sock = sock
        self._session = session
        self._deadline = 0.0
        self._tail = b""
        self.closed = False
        self.response_complete = False

    def send(self, data: bytes) -> int:
        call = self._session.current
        if call is None or self.closed:
            raise OSError("连接已关闭")
        if call.failure is not None:
            raise OSError(call.failure.message)
        if call.cancelled():
            raise call.fail(Kind.CANCELLED, "调用已取消")
        if call.used >= call.max_requests:
            raise call.fail(Kind.RESOURCE_EXHAUSTED, f"请求次数上限 {call.max_requests} 已用完")
        call.used += 1  # 先计数再发送：发送失败时只会多计，不会少计
        self._deadline = time.monotonic() + self._session.response_timeout
        self._tail, self.response_complete = b"", False
        view = memoryview(data)
        while view:
            view = view[self._io(call, partial(self._sock.send, view)) :]
        return len(data)

    def recv(self, size: int) -> bytes:
        call = self._session.current
        if call is None or self.closed:
            raise OSError("连接已关闭")
        chunk = self._io(call, partial(self._sock.recv, size))
        if not chunk:
            raise self._broken(call, Kind.UNAVAILABLE, "对端关闭了连接", relogin=True)
        self._tail = (self._tail + chunk)[-len(_END) :]
        self.response_complete = self._tail == _END
        return chunk

    def close(self) -> None:
        self.closed = True
        self._sock.close()

    def _broken(self, call: _Call, kind: Kind, message: str, *, relogin: bool = False) -> OSError:
        # 发出请求之后的任何失败都要关掉连接：迟到的响应会被当成下一次请求的结果。
        self.close()
        return call.fail(kind, message, relogin=relogin)

    def _io(self, call: _Call, op: Callable[[], _T]) -> _T:
        while True:
            if call.cancelled():
                raise self._broken(call, Kind.CANCELLED, "调用已取消")
            remaining = self._deadline - time.monotonic()
            if remaining <= 0:
                raise self._broken(call, Kind.UNAVAILABLE, "等待来源响应超时")
            try:
                self._sock.settimeout(min(self._session.poll_interval, remaining))
                return op()
            except TimeoutError:
                continue
            except OSError as exc:
                raise self._broken(call, Kind.UNAVAILABLE, f"连接断开：{exc}", relogin=True) from exc


class Session:
    def __init__(
        self,
        loader: Callable[[], Library] = load_library,
        *,
        connect_timeout: float = CONNECT_TIMEOUT_SECONDS,
        response_timeout: float = RESPONSE_TIMEOUT_SECONDS,
        poll_interval: float = POLL_SECONDS,
    ) -> None:
        self._loader = loader
        self._library: Library | None = None
        self.connect_timeout = connect_timeout
        self.response_timeout = response_timeout
        self.poll_interval = poll_interval
        self._slots = threading.BoundedSemaphore(MAX_ADMITTED)
        self._lock = threading.Lock()
        self._guard: _Guard | None = None
        self._logged_in = False
        # 持锁的那次调用；守卫和接管后的 connect 经它取计数与取消状态。
        self.current: _Call | None = None

    def fetch(self, query: Query, max_requests: int, cancelled: Callable[[], bool]) -> Table:
        """执行一次查询并读完所有页。同一时刻只有一个查询在访问来源。"""
        if not self._slots.acquire(blocking=False):
            raise SessionError(Kind.UNAVAILABLE, "排队已满，稍后再试")
        try:
            while not self._lock.acquire(timeout=self.poll_interval):
                if cancelled():
                    raise SessionError(Kind.CANCELLED, "排队中被取消")
            try:
                if cancelled():
                    raise SessionError(Kind.CANCELLED, "排队中被取消")
                return self._locked_fetch(query, _Call(max_requests, cancelled))
            finally:
                self._lock.release()
        finally:
            self._slots.release()

    def close(self) -> None:
        """只断开连接，不向来源发任何请求。"""
        guard = self._guard
        if guard is not None:
            guard.close()

    def _locked_fetch(self, query: Query, call: _Call) -> Table:
        self.current = call
        try:
            library = self._load()
            while True:
                fresh = not self._logged_in
                try:
                    if fresh:
                        self._login(library, call)
                    return self._read(library, query, call)
                except SessionError as exc:
                    # 只有沿用下来的会话才值得重登一次；刚登录就失败的不再试。
                    if fresh or not exc.relogin:
                        raise
                    self._drop(library)
                    call.failure = None
        except SessionError as exc:
            exc.upstream_requests = call.used
            raise
        except Exception as exc:
            self._logged_in = False
            self.close()
            error = SessionError(Kind.INTERNAL, f"调用 baostock 失败：{_short(exc)}")
            error.upstream_requests = call.used
            raise error from exc
        finally:
            self.current = None

    def _load(self) -> Library:
        if self._library is None:
            try:
                library = self._loader()
            except Exception as exc:
                raise SessionError(Kind.INTERNAL, f"加载 baostock 失败：{_short(exc)}") from exc

            def connect(_socket_util: object, api_key: str) -> None:
                self._connect(library)

            setattr(library.socket_util, "connect", connect)  # noqa: B010 - 接管库的建连方法
            self._library = library
        return self._library

    def _drop(self, library: Library) -> None:
        self._logged_in = False
        self.close()
        self._guard = None
        library.context.default_socket = None

    def _login(self, library: Library, call: _Call) -> None:
        self._drop(library)
        self._invoke(library, call, library.api.login)
        self._logged_in = True

    def _connect(self, library: Library) -> None:
        """代替 SocketUtil.connect。失败时全局连接变量保持为空，原因记在当前调用里。"""
        self.close()
        self._guard = None
        library.context.default_socket = None
        call = self.current
        if call is None:
            return
        if call.used >= call.max_requests:
            call.fail(Kind.RESOURCE_EXHAUSTED, f"请求次数上限 {call.max_requests} 已用完")
            return
        try:
            sock = self._open(library.host, library.port, call)
        except OSError as exc:
            call.fail(Kind.UNAVAILABLE, f"连接 {library.host}:{library.port} 失败：{exc}")
            return
        if sock is not None:
            self._guard = _Guard(sock, self)
            library.context.default_socket = self._guard

    def _open(self, host: str, port: int, call: _Call) -> socket.socket | None:
        """分段等待连接完成，期间检查取消；取消时记下原因并返回 None。"""
        deadline = time.monotonic() + self.connect_timeout
        family, kind, proto, _, address = socket.getaddrinfo(host, port, socket.AF_INET, socket.SOCK_STREAM)[0]
        sock = socket.socket(family, kind, proto)
        connected = False
        try:
            sock.setblocking(False)
            code = sock.connect_ex(address)
            if code not in _IN_PROGRESS:
                raise OSError(code, "建立连接失败")
            while True:
                if call.cancelled():
                    call.fail(Kind.CANCELLED, "调用已取消")
                    return None
                remaining = deadline - time.monotonic()
                if remaining <= 0:
                    raise TimeoutError("建立连接超时")
                # Windows 把连接失败报在异常集合里，不在可写集合里。
                _, writable, failed = select.select([], [sock], [sock], min(self.poll_interval, remaining))
                if writable or failed:
                    code = sock.getsockopt(socket.SOL_SOCKET, socket.SO_ERROR)
                    if code or failed:
                        raise OSError(code, "建立连接失败")
                    connected = True
                    return sock
        finally:
            if not connected:
                sock.close()

    def _read(self, library: Library, query: Query, call: _Call) -> Table:
        result = self._invoke(library, call, lambda: query(library.api))
        rows: list[list[str]] = []
        while True:
            try:
                more = result.next()
            except Exception as exc:
                raise self._unexpected(library, call, exc) from exc
            self._check(library, call, result)
            if not more:
                break
            rows.append(list(result.get_row_data()))
        # 停在满页上说明下一页没取成：库在本地解码失败时 next() 返回 False，错误码仍是成功。
        if len(result.data) == library.per_page:
            self._drop(library)
            raise SessionError(Kind.INTERNAL, "翻页中断，结果不完整")
        return Table(fields=list(result.fields), rows=rows, upstream_requests=call.used)

    def _invoke(self, library: Library, call: _Call, op: Callable[[], Result | None]) -> Result:
        try:
            result = op()
        except Exception as exc:
            raise self._unexpected(library, call, exc) from exc
        return self._check(library, call, result)

    def _unexpected(self, library: Library, call: _Call, exc: Exception) -> SessionError:
        """库抛出了异常：守卫记过原因就以它为准，否则是返回内容解析不了。"""
        self._drop(library)
        if call.failure is not None:
            return call.failure
        return SessionError(Kind.INTERNAL, f"解析来源返回失败：{_short(exc)}")

    def _check(self, library: Library, call: _Call, result: Result | None) -> Result:
        """每次库调用之后：先看守卫记下的原因，再看库的错误码。"""
        guard = self._guard
        failure = call.failure
        if failure is not None:
            if guard is None or guard.closed:
                self._drop(library)
            raise failure
        if result is None:
            self._drop(library)
            raise SessionError(Kind.INTERNAL, "baostock 没有返回结果")
        code = result.error_code
        if code == library.success_code:
            return result
        message = f"来源错误 {code}：{str(result.error_msg)[:_MESSAGE_LIMIT]}"
        if code in library.invalid_codes:
            raise SessionError(Kind.INVALID_ARGUMENT, message)
        if code == library.no_login_code:
            self._drop(library)
            raise SessionError(Kind.INTERNAL, message, relogin=True)
        if code in library.network_codes:
            # 响应已经完整收到、库仍报“接收错误”，是它在本地没解析出来。
            garbled = code == library.receive_code and guard is not None and guard.response_complete
            self._drop(library)
            raise SessionError(Kind.INTERNAL if garbled else Kind.UNAVAILABLE, message)
        # 不认识的错误码（例如账号受限）不当作可重试的网络错误。登录没成功时 _logged_in 仍是 False。
        raise SessionError(Kind.INTERNAL, message)


def _short(exc: Exception) -> str:
    return f"{type(exc).__name__}: {exc}"[:_MESSAGE_LIMIT]
