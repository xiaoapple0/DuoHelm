"""插件运行时：读取内核注入的环境，仅在本机回环绑定，装好 Token 鉴权，发布就绪文件，并优雅退出。"""

from __future__ import annotations

import logging
import os
import signal
import sys
import threading
from collections.abc import Callable, Sequence
from concurrent import futures
from types import FrameType
from typing import Protocol

import grpc
from duohelm.plugin.v1 import lifecycle_pb2_grpc

from duohelm_sdk.auth import BearerTokenInterceptor
from duohelm_sdk.env import PluginEnv, PluginEnvError
from duohelm_sdk.lifecycle import LifecycleService, PluginInfo
from duohelm_sdk.ready import publish_ready_file

logger = logging.getLogger("duohelm_sdk")

# 业务服务注册函数：接收已装好鉴权拦截器的 grpc.Server，把自己的服务挂上去。
ServiceRegistrar = Callable[[grpc.Server], None]

EXIT_OK = 0
EXIT_BAD_ENV = 2
EXIT_STARTUP_FAILED = 3

# 内核传来 grace_period_ms = 0（“由插件自行决定”）时使用的宽限期。
DEFAULT_GRACE_SECONDS = 5.0
# 实际传给 server.stop 的宽限期占内核给的比例：留出余量，让进程赶在内核的 Shutdown 时限之前自行退出。
GRACE_SAFETY_FACTOR = 0.8
_WAIT_POLL_SECONDS = 0.2


class PluginStartupError(RuntimeError):
    """绑定监听或发布就绪文件失败。"""


class _Binder(Protocol):
    def add_insecure_port(self, address: str) -> int: ...


def bind_server(server: _Binder, env: PluginEnv) -> str:
    """把 server 绑定到本机地址并返回应写入就绪文件的端点；永远不会监听 0.0.0.0 或 ::。

    TCP 只拼 127.0.0.1:<port>（端口 0 由 OS 分配）；UDS 在 POSIX 上绑定前把 umask 收紧到 0o077，绑定后 chmod 0600，
    Windows 上 grpcio 不支持 unix: 监听（探针 P1 实测），明确报错而不是悄悄换成别的地址。
    """
    if env.transport == "tcp":
        port = int(env.endpoint.rpartition(":")[2])
        bound = _add_port(server, f"127.0.0.1:{port}")
        return f"127.0.0.1:{bound}"
    if sys.platform == "win32":
        raise PluginStartupError("Windows 上 grpcio 不支持 UDS 监听，请使用 tcp 传输（见探针 P1）")
    old_umask = os.umask(0o077)
    try:
        _add_port(server, "unix:" + env.endpoint)
    finally:
        os.umask(old_umask)
    os.chmod(env.endpoint, 0o600)
    return env.endpoint  # 原样写回：内核要求就绪文件里的 UDS 端点逐字等于它分配的路径


def _add_port(server: _Binder, address: str) -> int:
    try:
        bound = server.add_insecure_port(address)
    except RuntimeError as exc:  # 新版 grpcio 绑定失败时抛 RuntimeError，旧版返回 0
        raise PluginStartupError(f"绑定 {address} 失败: {exc}") from exc
    if bound == 0:
        raise PluginStartupError(f"绑定 {address} 失败")
    return bound


def _termination_signals() -> list[signal.Signals]:
    # POSIX：SIGTERM + SIGINT；Windows：SIGINT + SIGBREAK（CTRL_BREAK_EVENT 兜底，主路径是应用层 Shutdown RPC）。
    if sys.platform == "win32":
        return [signal.SIGINT, signal.SIGBREAK]
    return [signal.SIGTERM, signal.SIGINT]


class PluginRuntime:
    """一个插件进程的运行时。典型用法：[run_plugin]；测试可分步调用 start / wait / stop。"""

    def __init__(
        self,
        info: PluginInfo,
        registrars: Sequence[ServiceRegistrar],
        env: PluginEnv,
        *,
        max_workers: int = 16,
        default_grace_seconds: float = DEFAULT_GRACE_SECONDS,
    ) -> None:
        self._info = info
        self._registrars = list(registrars)
        self._env = env
        self._max_workers = max_workers
        self._default_grace = default_grace_seconds
        self._server: grpc.Server | None = None
        self._executor: futures.ThreadPoolExecutor | None = None
        self._lock = threading.Lock()
        self._ready = False
        self._shutdown = threading.Event()
        self._grace: float | None = None
        # 终止信号只在信号处理函数里置位这个无锁标志；真正登记退出由 wait() 在普通上下文里完成。
        self._signaled = False
        self.endpoint = ""

    # -- LifecycleHost ---------------------------------------------------------------------------------

    def health(self) -> tuple[bool, str]:
        if self._shutdown.is_set() or self._signaled:
            return False, "正在退出"
        if not self._ready:
            return False, "尚未就绪"
        return True, "就绪"

    def request_shutdown(self, grace_seconds: float | None) -> None:
        """登记退出请求并立即返回；首次请求决定宽限期，之后的重复请求被忽略。

        会取非可重入的 self._lock 并操作 threading.Event，所以只能在普通线程里调用，不能在信号处理函数里调用
        （信号处理函数运行在主线程，可能恰好打断持有同一把锁的代码而自死锁）；信号路径走 _on_signal 的无锁标志。
        """
        with self._lock:
            if self._shutdown.is_set():
                return
            self._grace = grace_seconds
            self._shutdown.set()

    # -- 生命周期 --------------------------------------------------------------------------------------

    def start(self) -> None:
        """绑定、启动服务并原子发布就绪文件。任何一步失败都会停止已启动的服务器并抛出异常。"""
        executor = futures.ThreadPoolExecutor(max_workers=self._max_workers, thread_name_prefix="duohelm-rpc")
        # 鉴权拦截器是唯一的拦截器，因此先于任何业务逻辑执行；so_reuseport=0 防止别的进程与本进程共用同一端口。
        server = grpc.server(
            executor,
            interceptors=[BearerTokenInterceptor(self._env.token)],
            options=[("grpc.so_reuseport", 0)],
        )
        bound = False  # 只清理本进程真正绑定出来的 UDS 文件，注册阶段就失败时不去碰那个路径
        try:
            lifecycle_pb2_grpc.add_PluginLifecycleServicer_to_server(LifecycleService(self._info, self), server)  # pyright: ignore[reportUnknownMemberType]
            for register in self._registrars:
                register(server)
            self.endpoint = bind_server(server, self._env)
            bound = True
            server.start()
            self._server, self._executor = server, executor
            self._ready = True
            try:
                publish_ready_file(self._env.ready_file, self.endpoint)
            except OSError as exc:
                raise PluginStartupError(f"发布就绪文件失败: {exc}") from exc
        except BaseException:
            self._ready = False
            server.stop(None).wait()
            executor.shutdown(wait=False, cancel_futures=True)
            self._server = self._executor = None
            if bound:
                self._unlink_uds()
            raise
        logger.info("插件就绪 plugin_id=%s endpoint=%s", self._info.plugin_id, self.endpoint)

    def wait(self) -> None:
        """阻塞直到有人请求退出。带超时轮询而不是一次长阻塞：Windows 上无超时的等待不会被信号打断。

        终止信号只置位 _signaled，这里每轮检查并在普通上下文里转成退出请求，所以信号到退出登记最多延迟一个轮询周期。
        """
        while True:
            if self._signaled:
                self.request_shutdown(None)
            if self._shutdown.wait(_WAIT_POLL_SECONDS):
                return

    def _unlink_uds(self) -> None:
        if self._env.transport != "uds":
            return
        try:
            os.unlink(self._env.endpoint)
        except OSError:
            pass

    def stop(self) -> None:
        """在已登记退出请求后停止服务器：宽限期内允许进行中的 RPC（包括 Shutdown 自己的响应）完成。"""
        server, executor = self._server, self._executor
        if server is None or executor is None:
            return
        with self._lock:
            requested = self._grace
        grace = (self._default_grace if requested is None else requested) * GRACE_SAFETY_FACTOR
        # 先登记后停止：Shutdown 的响应此时已交给 grpc 发送，stop(grace) 不会取消它。
        server.stop(grace).wait(grace + 1.0)
        executor.shutdown(wait=False, cancel_futures=True)
        self._server = self._executor = None
        self._unlink_uds()

    def run(self, *, install_signal_handlers: bool = True) -> int:
        """启动并阻塞到退出，返回进程退出码。信号处理函数只能在主线程安装。"""
        restore: dict[signal.Signals, object] = {}
        if install_signal_handlers:
            if threading.current_thread() is not threading.main_thread():
                raise RuntimeError("信号处理函数只能在主线程安装")
            for sig in _termination_signals():
                restore[sig] = signal.signal(sig, self._on_signal)
        try:
            self.start()
            self.wait()
            self.stop()
        finally:
            for sig, previous in restore.items():
                signal.signal(sig, previous)  # pyright: ignore[reportArgumentType]
        return EXIT_OK

    def _on_signal(self, signum: int, frame: FrameType | None) -> None:
        # 只做一次无锁的属性赋值：不取任何锁、不碰 Event，避免打断主线程里持锁代码（如 stop）时自死锁。
        self._signaled = True


def run_plugin(
    info: PluginInfo,
    registrars: Sequence[ServiceRegistrar],
    *,
    environ: dict[str, str] | None = None,
) -> int:
    """插件入口：读取并校验环境 → 运行 → 返回退出码。环境非法或启动失败时返回非零码，且从不开始提供服务。"""
    if not logging.getLogger().handlers:
        logging.basicConfig(level=logging.INFO, stream=sys.stderr, format="%(levelname)s %(name)s: %(message)s")
    try:
        env = PluginEnv.from_environ(environ)
    except PluginEnvError as exc:
        logger.error("启动环境不合法: %s", exc)
        return EXIT_BAD_ENV
    try:
        return PluginRuntime(info, registrars, env).run()
    except PluginStartupError as exc:
        logger.error("启动失败: %s", exc)
        return EXIT_STARTUP_FAILED
