"""运行时：本机绑定、就绪文件顺序、Shutdown 先响应后停止、信号优雅退出、启动失败不留残局。"""

from __future__ import annotations

import logging
import os
import shutil
import signal
import socket
import stat
import sys
import tempfile
import threading
import time
from collections.abc import Iterator
from concurrent import futures as futures_t
from pathlib import Path

import grpc
import pytest
from support import INFO, TOKEN, WRONG_TOKEN, LifecycleClient, register_echo, tcp_env

from duohelm_sdk import server as server_mod
from duohelm_sdk.env import ENV_ENDPOINT, ENV_READY_FILE, ENV_SESSION_TOKEN, ENV_TRANSPORT, PluginEnv
from duohelm_sdk.server import (
    EXIT_BAD_ENV,
    EXIT_OK,
    EXIT_STARTUP_FAILED,
    PluginRuntime,
    PluginStartupError,
    bind_server,
    run_plugin,
)


@pytest.fixture
def short_dir() -> Iterator[Path]:
    """路径很短的私有目录：macOS 的 sun_path 上限只有 104 字节，pytest 的 tmp_path 在 CI 上会超长。"""
    directory = Path(tempfile.mkdtemp(prefix="dh", dir="/tmp"))
    try:
        yield directory
    finally:
        shutil.rmtree(directory, ignore_errors=True)


@pytest.fixture
def work(tmp_path: Path) -> Path:
    """只含本测试产物的空目录（tmp_path 里还放着沙箱的 home / tmp）。"""
    directory = tmp_path / "work"
    directory.mkdir()
    return directory


class FakeBinder:
    def __init__(self, result: int | Exception = 4242) -> None:
        self.addresses: list[str] = []
        self._result = result

    def add_insecure_port(self, address: str) -> int:
        self.addresses.append(address)
        if isinstance(self._result, Exception):
            raise self._result
        return self._result


def uds_env(path: Path) -> PluginEnv:
    return PluginEnv(transport="uds", endpoint=str(path), ready_file=str(path) + ".ready", token=TOKEN)


# -- bind_server ---------------------------------------------------------------------------------------


@pytest.mark.parametrize("requested", ["127.0.0.1:0", "127.0.0.1:5555"])
def test_tcp_binds_only_the_ipv4_loopback_address(requested: str, work: Path) -> None:
    binder = FakeBinder(4242)
    env = PluginEnv(transport="tcp", endpoint=requested, ready_file=str(work / "r"), token=TOKEN)
    endpoint = bind_server(binder, env)
    assert binder.addresses == [requested]
    assert endpoint == "127.0.0.1:4242"
    for address in binder.addresses:
        assert not address.startswith(("0.0.0.0", "[::", ":")), address


@pytest.mark.parametrize("failure", [0, RuntimeError("端口被占用")])
def test_bind_failure_is_a_startup_error(failure: int | Exception, work: Path) -> None:
    with pytest.raises(PluginStartupError):
        bind_server(FakeBinder(failure), tcp_env(work))


@pytest.mark.skipif(sys.platform == "win32", reason="Windows 上 grpcio 不支持 UDS 监听")
def test_uds_socket_is_private_and_umask_is_restored(short_dir: Path) -> None:
    sock = short_dir / "s"  # 路径短：sun_path 有长度上限
    server = grpc.server(futures_pool())
    before = os.umask(0o022)
    try:
        endpoint = bind_server(server, uds_env(sock))
        assert os.umask(0o022) == 0o022, "bind_server 必须在返回前还原 umask"
    finally:
        os.umask(before)
        server.stop(0)
    assert endpoint == str(sock), "UDS 端点必须逐字等于内核分配的路径"
    assert stat.S_IMODE(sock.stat().st_mode) == 0o600


@pytest.mark.skipif(sys.platform == "win32", reason="Windows 上 grpcio 不支持 UDS 监听")
def test_uds_umask_is_tightened_while_binding(tmp_path: Path) -> None:
    seen: list[int] = []

    class Spy:
        def add_insecure_port(self, address: str) -> int:
            seen.append(os.umask(0o077))
            Path(address.removeprefix("unix:")).touch()
            return 1

    bind_server(Spy(), uds_env(tmp_path / "s"))
    assert seen == [0o077]


@pytest.mark.skipif(sys.platform != "win32", reason="仅 Windows 拒绝 UDS")
def test_uds_is_refused_on_windows(tmp_path: Path) -> None:
    with pytest.raises(PluginStartupError, match="UDS"):
        bind_server(FakeBinder(), uds_env(tmp_path / "s"))


def futures_pool() -> futures_t.ThreadPoolExecutor:
    return futures_t.ThreadPoolExecutor(max_workers=1)


# -- 运行时 --------------------------------------------------------------------------------------------


@pytest.fixture
def runtime(work: Path) -> Iterator[PluginRuntime]:
    rt = PluginRuntime(INFO, [register_echo], tcp_env(work), default_grace_seconds=1.0)
    yield rt
    rt.request_shutdown(0)
    rt.stop()


def connect(rt: PluginRuntime) -> grpc.Channel:
    return grpc.insecure_channel(rt.endpoint)


def test_start_publishes_the_endpoint_and_serves_authenticated_rpcs(runtime: PluginRuntime, work: Path) -> None:
    assert runtime.health() == (False, "尚未就绪")
    runtime.start()
    assert runtime.endpoint.startswith("127.0.0.1:") and not runtime.endpoint.endswith(":0")
    assert (work / "ready").read_text(encoding="utf-8") == runtime.endpoint
    assert runtime.health() == (True, "就绪")
    with connect(runtime) as channel:
        assert LifecycleClient(channel).handshake().plugin_id == INFO.plugin_id
        assert LifecycleClient(channel).health().ready is True
        for bad in (None, WRONG_TOKEN):
            with pytest.raises(grpc.RpcError) as info:
                LifecycleClient(channel, bad).health()
            assert isinstance(info.value, grpc.Call)
            assert info.value.code() == grpc.StatusCode.UNAUTHENTICATED


def test_ready_file_appears_only_after_the_server_is_serving(
    runtime: PluginRuntime, work: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    observed: list[bool] = []
    real = server_mod.publish_ready_file

    def spy(path: str, endpoint: str) -> None:
        with grpc.insecure_channel(endpoint) as channel:  # 发布瞬间就必须能被内核拨通并通过鉴权
            observed.append(LifecycleClient(channel).health().ready)
        assert not Path(path).exists()
        real(path, endpoint)

    monkeypatch.setattr(server_mod, "publish_ready_file", spy)
    runtime.start()
    assert observed == [True]
    assert (work / "ready").exists()


def test_failed_start_leaves_no_ready_file_and_no_listener(work: Path) -> None:
    def broken(server: grpc.Server) -> None:
        raise RuntimeError("注册失败")

    rt = PluginRuntime(INFO, [broken], tcp_env(work))
    with pytest.raises(RuntimeError, match="注册失败"):
        rt.start()
    assert not (work / "ready").exists()
    assert rt.health() == (False, "尚未就绪")


def test_failed_publish_stops_the_server(work: Path, monkeypatch: pytest.MonkeyPatch) -> None:
    endpoints: list[str] = []

    def boom(path: str, endpoint: str) -> None:
        endpoints.append(endpoint)
        raise OSError("磁盘错误")

    monkeypatch.setattr(server_mod, "publish_ready_file", boom)
    rt = PluginRuntime(INFO, [register_echo], tcp_env(work))
    # 发布失败要包装成 PluginStartupError（run_plugin 据此返回 EXIT_STARTUP_FAILED），而不是漏出原始 OSError。
    with pytest.raises(PluginStartupError, match="发布就绪文件失败.*磁盘错误"):
        rt.start()
    assert rt.health() == (False, "尚未就绪"), "启动失败后不得继续宣称就绪"
    with grpc.insecure_channel(endpoints[0]) as channel:
        with pytest.raises(grpc.RpcError) as info:
            LifecycleClient(channel).health()
        assert isinstance(info.value, grpc.Call)
        assert info.value.code() == grpc.StatusCode.UNAVAILABLE


@pytest.mark.skipif(sys.platform == "win32", reason="仅 POSIX 的 UDS 路径")
def test_failed_publish_removes_the_uds_socket_file(short_dir: Path, monkeypatch: pytest.MonkeyPatch) -> None:
    def boom(path: str, endpoint: str) -> None:
        raise OSError("磁盘错误")

    monkeypatch.setattr(server_mod, "publish_ready_file", boom)
    sock = short_dir / "s"
    rt = PluginRuntime(INFO, [register_echo], uds_env(sock))
    with pytest.raises(PluginStartupError):
        rt.start()
    assert not sock.exists(), "启动失败不得遗留 UDS socket 文件"


def test_run_plugin_maps_a_ready_file_failure_to_the_startup_exit_code(
    work: Path, monkeypatch: pytest.MonkeyPatch, caplog: pytest.LogCaptureFixture
) -> None:
    def boom(path: str, endpoint: str) -> None:
        raise OSError("磁盘错误")

    monkeypatch.setattr(server_mod, "publish_ready_file", boom)
    with caplog.at_level(logging.INFO):
        assert run_plugin(INFO, [register_echo], environ=good_environ(work)) == EXIT_STARTUP_FAILED
    assert TOKEN not in caplog.text


def test_request_shutdown_is_idempotent_and_first_grace_wins(runtime: PluginRuntime) -> None:
    runtime.request_shutdown(2.0)
    runtime.request_shutdown(0.1)
    assert runtime.health() == (False, "正在退出")
    runtime.wait()  # 已登记，立即返回
    assert runtime._grace == 2.0  # pyright: ignore[reportPrivateUsage]


def run_in_thread(rt: PluginRuntime) -> tuple[threading.Thread, list[int]]:
    result: list[int] = []
    thread = threading.Thread(target=lambda: result.append(rt.run(install_signal_handlers=False)), daemon=True)
    thread.start()
    return thread, result


def wait_for(path: Path, seconds: float = 10) -> None:
    deadline = time.monotonic() + seconds
    while not path.exists():
        assert time.monotonic() < deadline, f"{path} 未出现"
        time.sleep(0.02)


def test_shutdown_rpc_returns_its_response_before_the_server_stops(work: Path) -> None:
    rt = PluginRuntime(INFO, [register_echo], tcp_env(work), default_grace_seconds=2.0)
    thread, result = run_in_thread(rt)
    wait_for(work / "ready")
    with connect(rt) as channel:
        client = LifecycleClient(channel)
        # 响应必须完整送达（不是 CANCELLED / UNAVAILABLE）：stop 发生在响应之后。
        client.shutdown(2000)
    thread.join(timeout=10)
    assert not thread.is_alive(), "Shutdown 之后运行时必须自行退出"
    assert result == [EXIT_OK]
    with grpc.insecure_channel(rt.endpoint) as channel:
        with pytest.raises(grpc.RpcError) as info:
            LifecycleClient(channel).health()
        assert isinstance(info.value, grpc.Call)
        assert info.value.code() == grpc.StatusCode.UNAVAILABLE


def test_in_flight_rpc_may_finish_within_the_grace_period(work: Path) -> None:
    started, release = threading.Event(), threading.Event()

    def slow(server: grpc.Server) -> None:
        def handler(request: bytes, context: grpc.ServicerContext) -> bytes:
            started.set()
            release.wait(10)
            return b"done"

        server.add_generic_rpc_handlers(
            (grpc.method_handlers_generic_handler("t.Slow", {"Wait": grpc.unary_unary_rpc_method_handler(handler)}),)
        )

    rt = PluginRuntime(INFO, [slow], tcp_env(work), default_grace_seconds=10.0)
    thread, _ = run_in_thread(rt)
    wait_for(work / "ready")
    with connect(rt) as channel:
        call = channel.unary_unary("/t.Slow/Wait", request_serializer=bytes, response_deserializer=bytes)
        future = call.future(b"", metadata=(("authorization", "Bearer " + TOKEN),), timeout=20)
        assert started.wait(10)
        LifecycleClient(channel).shutdown(10_000)
        time.sleep(0.3)  # 退出已登记，但进行中的 RPC 仍在宽限期内
        release.set()
        assert future.result(timeout=10) == b"done"
    thread.join(timeout=10)
    assert not thread.is_alive()


def test_run_requires_the_main_thread_for_signal_handlers(work: Path) -> None:
    errors: list[BaseException] = []

    def target() -> None:
        try:
            PluginRuntime(INFO, [], tcp_env(work)).run()
        except RuntimeError as exc:
            errors.append(exc)

    thread = threading.Thread(target=target)
    thread.start()
    thread.join(5)
    assert len(errors) == 1
    assert not (work / "ready").exists(), "信号处理函数装不上就不应开始服务"


def _term_signals() -> list[signal.Signals]:
    return server_mod._termination_signals()  # pyright: ignore[reportPrivateUsage]


@pytest.mark.parametrize("sig", _term_signals(), ids=lambda s: s.name)
def test_termination_signal_triggers_graceful_exit_and_restores_handlers(sig: signal.Signals, work: Path) -> None:
    previous = {s: signal.getsignal(s) for s in _term_signals()}
    rt = PluginRuntime(INFO, [register_echo], tcp_env(work), default_grace_seconds=1.0)

    def deliver() -> None:
        wait_for(work / "ready")
        signal.raise_signal(sig)

    sender = threading.Thread(target=deliver, daemon=True)
    sender.start()
    deadline = time.monotonic() + 30
    code = rt.run()
    sender.join(5)
    assert code == EXIT_OK
    assert time.monotonic() < deadline
    assert {s: signal.getsignal(s) for s in _term_signals()} == previous


def test_signal_handler_takes_no_lock_and_wait_turns_it_into_a_shutdown(work: Path) -> None:
    # 信号处理函数运行在主线程，可能恰好打断持有 self._lock 的代码（如 stop）；它必须不取这把非可重入锁。
    rt = PluginRuntime(INFO, [], tcp_env(work))
    returned = threading.Event()

    def deliver() -> None:
        rt._on_signal(signal.SIGINT, None)  # pyright: ignore[reportPrivateUsage]
        returned.set()

    thread = threading.Thread(target=deliver, daemon=True)
    with rt._lock:  # pyright: ignore[reportPrivateUsage]
        thread.start()
        handler_finished = returned.wait(2)
    thread.join(5)  # 锁已释放：即使上面失败，也让线程收尾
    assert handler_finished, "信号处理函数在别处持锁时不得阻塞"
    assert rt.health() == (False, "正在退出")
    started = time.monotonic()
    rt.wait()  # 信号只置标志，wait 在普通上下文里把它登记成退出请求
    assert time.monotonic() - started < 5
    assert rt._grace is None  # pyright: ignore[reportPrivateUsage]


def test_termination_signal_set_matches_the_platform() -> None:
    names = {s.name for s in _term_signals()}
    assert names == ({"SIGINT", "SIGBREAK"} if sys.platform == "win32" else {"SIGTERM", "SIGINT"})


@pytest.mark.skipif(sys.platform == "win32", reason="仅 POSIX 的 UDS 路径")
def test_uds_socket_file_is_removed_on_stop(short_dir: Path) -> None:
    sock = short_dir / "s"
    rt = PluginRuntime(INFO, [register_echo], uds_env(sock), default_grace_seconds=1.0)
    rt.start()
    assert sock.exists()
    rt.request_shutdown(0)
    rt.stop()
    assert not sock.exists()


# -- run_plugin ----------------------------------------------------------------------------------------


def good_environ(work: Path) -> dict[str, str]:
    return {
        ENV_TRANSPORT: "tcp",
        ENV_ENDPOINT: "127.0.0.1:0",
        ENV_READY_FILE: str(work / "ready"),
        ENV_SESSION_TOKEN: TOKEN,
    }


def test_run_plugin_refuses_a_bad_environment_without_serving(work: Path, caplog: pytest.LogCaptureFixture) -> None:
    environ = good_environ(work)
    environ[ENV_ENDPOINT] = "0.0.0.0:0"
    with caplog.at_level(logging.INFO):
        assert run_plugin(INFO, [register_echo], environ=environ) == EXIT_BAD_ENV
    assert not (work / "ready").exists()
    assert TOKEN not in caplog.text


def test_run_plugin_reports_a_startup_failure_without_leaking_the_token(
    work: Path, caplog: pytest.LogCaptureFixture
) -> None:
    holder = socket.socket()
    holder.bind(("127.0.0.1", 0))
    holder.listen()
    try:
        environ = good_environ(work)
        environ[ENV_ENDPOINT] = f"127.0.0.1:{holder.getsockname()[1]}"
        with caplog.at_level(logging.INFO):
            code = run_plugin(INFO, [register_echo], environ=environ)
    finally:
        holder.close()
    assert code == EXIT_STARTUP_FAILED
    assert not (work / "ready").exists()
    assert TOKEN not in caplog.text
