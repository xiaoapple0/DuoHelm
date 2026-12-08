"""模拟回声插件：进程内行为 + 真实子进程的端到端自检（含“子进程都退出了”的检查）。"""

from __future__ import annotations

import os
import subprocess
import sys
import threading
import time
from collections.abc import Callable, Iterator
from pathlib import Path

import grpc
import pytest
from duohelm.echo.v1 import echo_pb2
from duohelm.plugin.v1 import lifecycle_pb2

from duohelm_sdk import PluginEnv, PluginRuntime
from duohelm_sdk.env import ENV_ENDPOINT, ENV_READY_FILE, ENV_SESSION_TOKEN, ENV_TRANSPORT
from duohelm_sim_echo import service
from duohelm_sim_echo.service import ENV_TEST_MODES, PLUGIN_INFO, register

TOKEN = "AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8"  # bytes(range(32)) 的 Base64URL
AUTH = (("authorization", "Bearer " + TOKEN),)
PLUGIN_ROOT = Path(__file__).resolve().parents[1]


@pytest.fixture
def work(tmp_path: Path) -> Path:
    directory = tmp_path / "work"
    directory.mkdir()
    return directory


@pytest.fixture
def channel(work: Path) -> Iterator[grpc.Channel]:
    env = PluginEnv(transport="tcp", endpoint="127.0.0.1:0", ready_file=str(work / "ready"), token=TOKEN)
    runtime = PluginRuntime(PLUGIN_INFO, [register], env, default_grace_seconds=1.0)
    runtime.start()
    with grpc.insecure_channel(runtime.endpoint) as ch:
        yield ch
    runtime.request_shutdown(0)
    runtime.stop()


def echo(channel: grpc.Channel, message: str, delay_ms: int = 0, timeout: float = 5) -> echo_pb2.EchoResponse:
    stub = channel.unary_unary(
        "/duohelm.echo.v1.EchoService/Echo",
        request_serializer=echo_pb2.EchoRequest.SerializeToString,
        response_deserializer=echo_pb2.EchoResponse.FromString,
    )
    return stub(echo_pb2.EchoRequest(message=message, delay_ms=delay_ms), metadata=AUTH, timeout=timeout)


def echo_stream(channel: grpc.Channel, messages: list[str], delay_ms: int = 0) -> list[echo_pb2.EchoStreamResponse]:
    stub = channel.stream_stream(
        "/duohelm.echo.v1.EchoService/EchoStream",
        request_serializer=echo_pb2.EchoStreamRequest.SerializeToString,
        response_deserializer=echo_pb2.EchoStreamResponse.FromString,
    )
    frames = (echo_pb2.EchoStreamRequest(message=m, delay_ms=delay_ms) for m in messages)
    return list(stub(frames, metadata=AUTH, timeout=10))


def test_plugin_info_matches_the_manifest() -> None:
    # duohelm.toml 是内核核对 Handshake 的依据：身份、版本与契约必须一致，否则内核握手会拒绝插件。
    import tomllib

    manifest = tomllib.loads((PLUGIN_ROOT / "duohelm.toml").read_text(encoding="utf-8"))["plugin"]
    assert PLUGIN_INFO.plugin_id == manifest["id"]
    assert PLUGIN_INFO.plugin_version == manifest["version"]
    assert manifest["entrypoint"] == "duohelm_sim_echo"
    assert {c.split()[0] for c in manifest["contracts"]} == set(PLUGIN_INFO.contract_versions)


def test_echo_returns_the_message_and_the_plugin_pid(channel: grpc.Channel) -> None:
    response = echo(channel, "你好")
    assert (response.message, response.pid) == ("你好", os.getpid())


def test_echo_stream_answers_every_frame_in_order(channel: grpc.Channel) -> None:
    replies = echo_stream(channel, ["a", "b", "c"])
    assert [r.message for r in replies] == ["a", "b", "c"]
    assert {r.pid for r in replies} == {os.getpid()}


def test_delay_ms_delays_the_response(channel: grpc.Channel) -> None:
    started = time.monotonic()
    assert echo(channel, "slow", delay_ms=300).message == "slow"
    assert time.monotonic() - started >= 0.25


def test_client_deadline_interrupts_a_delayed_call_and_frees_the_worker(channel: grpc.Channel) -> None:
    with pytest.raises(grpc.RpcError) as info:
        echo(channel, "never", delay_ms=60_000, timeout=0.3)
    assert isinstance(info.value, grpc.Call)
    assert info.value.code() == grpc.StatusCode.DEADLINE_EXCEEDED
    # 工作线程已被取消回调唤醒：后续调用立即得到响应，而不是排在 60 秒的睡眠后面。
    started = time.monotonic()
    assert echo(channel, "after").message == "after"
    assert time.monotonic() - started < 5


def test_cancelled_call_does_not_run_test_mode_side_effects(
    channel: grpc.Channel, monkeypatch: pytest.MonkeyPatch
) -> None:
    # 客户端超时后，等待被取消回调唤醒；此时不能再执行 @sim:crash / @sim:grandchild 的副作用。
    monkeypatch.setenv(ENV_TEST_MODES, "1")
    waited = threading.Event()
    replies: list[str] = []
    original_wait = service._wait_or_cancel  # pyright: ignore[reportPrivateUsage]

    def spy_wait(context: grpc.ServicerContext, delay_ms: int) -> None:
        original_wait(context, delay_ms)
        waited.set()

    def spy_reply(message: str) -> str:
        replies.append(message)
        return message

    monkeypatch.setattr(service, "_wait_or_cancel", spy_wait)
    monkeypatch.setattr(service, "_reply", spy_reply)
    with pytest.raises(grpc.RpcError):
        echo(channel, service.GRANDCHILD_COMMAND, delay_ms=60_000, timeout=0.3)
    assert waited.wait(5), "取消后处理函数应被唤醒"
    time.sleep(0.3)  # 给“等待之后的代码”留出执行时间：有副作用的话早已发生
    assert replies == []


def test_wait_returns_at_once_when_the_rpc_has_already_ended() -> None:
    class EndedContext:
        def add_callback(self, callback: Callable[[], None]) -> bool:
            return False  # grpc：RPC 已结束，回调不会再被调用

    started = time.monotonic()
    service._wait_or_cancel(EndedContext(), 3000)  # pyright: ignore[reportPrivateUsage, reportArgumentType]
    assert time.monotonic() - started < 1


def test_test_commands_are_plain_text_unless_the_gate_is_open(
    channel: grpc.Channel, monkeypatch: pytest.MonkeyPatch
) -> None:
    monkeypatch.delenv(ENV_TEST_MODES, raising=False)
    killed: list[int] = []
    monkeypatch.setattr(service.os, "_exit", killed.append)
    for command in (service.CRASH_COMMAND, service.GRANDCHILD_COMMAND, service.PIDS_COMMAND):
        assert echo(channel, command).message == command
    assert killed == []


def test_gate_requires_exactly_one(monkeypatch: pytest.MonkeyPatch) -> None:
    for value in ("", "0", "true", "yes", "2"):
        monkeypatch.setenv(ENV_TEST_MODES, value)
        assert not service.modes_enabled()
    monkeypatch.setenv(ENV_TEST_MODES, "1")
    assert service.modes_enabled()


def test_crash_command_exits_the_process_with_the_crash_code(
    channel: grpc.Channel, monkeypatch: pytest.MonkeyPatch
) -> None:
    monkeypatch.setenv(ENV_TEST_MODES, "1")
    codes: list[int] = []

    def fake_exit(code: int) -> None:
        codes.append(code)
        raise SystemExit(code)  # 真实 os._exit 不返回；这里让处理函数提前结束，避免继续往下走

    monkeypatch.setattr(service.os, "_exit", fake_exit)
    with pytest.raises(grpc.RpcError):
        echo(channel, service.CRASH_COMMAND)
    assert codes == [service.CRASH_EXIT_CODE]


def test_pids_command_reports_this_process(channel: grpc.Channel, monkeypatch: pytest.MonkeyPatch) -> None:
    monkeypatch.setenv(ENV_TEST_MODES, "1")
    assert echo(channel, service.PIDS_COMMAND).message == f"pids:{os.getpid()}"


# -- 真实子进程：python -m duohelm_sim_echo -------------------------------------------------------------


def _pid_alive(pid: int) -> bool:
    if sys.platform == "win32":
        import ctypes

        kernel32 = ctypes.WinDLL("kernel32", use_last_error=True)
        handle = kernel32.OpenProcess(0x1000, False, pid)  # PROCESS_QUERY_LIMITED_INFORMATION
        if not handle:
            return False
        try:
            code = ctypes.c_ulong()
            return bool(kernel32.GetExitCodeProcess(handle, ctypes.byref(code))) and code.value == 259  # STILL_ACTIVE
        finally:
            kernel32.CloseHandle(handle)
    try:
        os.kill(pid, 0)
    except ProcessLookupError:
        return False
    except PermissionError:
        return True
    return True


def test_subprocess_serves_then_exits_cleanly_on_shutdown_and_leaves_no_children(work: Path) -> None:
    ready = work / "ready"
    env = dict(os.environ)
    env.update(
        {
            ENV_TRANSPORT: "tcp",
            ENV_ENDPOINT: "127.0.0.1:0",
            ENV_READY_FILE: str(ready),
            ENV_SESSION_TOKEN: TOKEN,
            ENV_TEST_MODES: "1",
            "PYTHONPATH": str(PLUGIN_ROOT),
            "PYTHONUNBUFFERED": "1",
        }
    )
    proc = subprocess.Popen(
        [sys.executable, "-m", "duohelm_sim_echo"],
        env=env,
        stdin=subprocess.DEVNULL,
        stdout=subprocess.PIPE,
        stderr=subprocess.STDOUT,
    )
    grandchild = 0
    try:
        deadline = time.monotonic() + 30
        while not ready.exists():
            assert proc.poll() is None, "插件在就绪前退出"
            assert time.monotonic() < deadline, "插件未在 30 秒内就绪"
            time.sleep(0.05)
        endpoint = ready.read_text(encoding="utf-8")
        assert endpoint.startswith("127.0.0.1:")
        with grpc.insecure_channel(endpoint) as ch:
            reply = echo(ch, service.GRANDCHILD_COMMAND)
            assert reply.message.startswith("grandchild:")
            grandchild = int(reply.message.removeprefix("grandchild:"))
            assert _pid_alive(grandchild)
            shutdown = ch.unary_unary(
                "/duohelm.plugin.v1.PluginLifecycle/Shutdown",
                request_serializer=lifecycle_pb2.ShutdownRequest.SerializeToString,
                response_deserializer=lifecycle_pb2.ShutdownResponse.FromString,
            )
            shutdown(lifecycle_pb2.ShutdownRequest(grace_period_ms=2000), metadata=AUTH, timeout=5)
        assert proc.wait(timeout=15) == 0
    finally:
        if proc.poll() is None:
            proc.kill()
            proc.wait(10)
        # 孙进程由本测试自己拉起，插件不负责回收（回收是托管方的职责）：测试结束前必须清理，不留残留。
        if grandchild and _pid_alive(grandchild):
            _terminate(grandchild)
        assert proc.stdout is not None
        output = proc.stdout.read().decode("utf-8", "replace")
        proc.stdout.close()
    assert TOKEN not in output, "插件日志不得包含会话 Token"
    assert grandchild and not _still_alive_after_wait(grandchild), "孙进程必须在测试结束前退出"


def _terminate(pid: int) -> None:
    if sys.platform == "win32":
        subprocess.run(["taskkill", "/F", "/T", "/PID", str(pid)], capture_output=True, check=False)
    else:
        os.kill(pid, 9)


def _still_alive_after_wait(pid: int) -> bool:
    """等待 pid 退出；仍存活返回 True。"""
    deadline = time.monotonic() + 10
    while time.monotonic() < deadline:
        if not _pid_alive(pid):
            return False
        time.sleep(0.05)
    return True
