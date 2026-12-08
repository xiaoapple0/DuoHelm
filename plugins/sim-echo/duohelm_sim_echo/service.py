"""EchoService 实现与受门控的测试模式。

普通行为（始终开启）：
  - Echo：原样回显 message，pid 为本插件进程的 os.getpid()；
  - EchoStream：双向流，每收到一帧回一帧；
  - delay_ms > 0：先等待这么久再回应；等待期间若 RPC 被取消（客户端超时 / 断开）立刻返回，不占着工作线程。

测试模式（仅当环境变量 SIM_ECHO_TEST_MODES=1 时生效；变量名刻意不带 DUOHELM_ 前缀，因为 Go 测试沙箱会清掉
DUOHELM_* 变量，而它由测试显式设置并经内核继承给插件）。以 message 前缀触发：
  - "@sim:crash"：立即用 os._exit(7) 退出进程，模拟插件崩溃（不返回响应）；
  - "@sim:grandchild"：拉起一个长期阻塞的孙进程并回显 "grandchild:<pid>"，用于验证托管方回收整棵进程树；
  - "@sim:pids"：回显 "pids:<本进程 pid>"。
未开启时这些前缀就是普通文本，被原样回显。
"""

from __future__ import annotations

import os
import subprocess
import sys
import threading
from collections.abc import Iterator

import grpc
from duohelm.echo.v1 import echo_pb2

from duohelm_sdk import LIFECYCLE_CONTRACT, PluginInfo

ECHO_CONTRACT = "duohelm.echo.v1"
ENV_TEST_MODES = "SIM_ECHO_TEST_MODES"
SERVICE_NAME = "duohelm.echo.v1.EchoService"

CRASH_COMMAND = "@sim:crash"
GRANDCHILD_COMMAND = "@sim:grandchild"
PIDS_COMMAND = "@sim:pids"
CRASH_EXIT_CODE = 7

# 孙进程阻塞足够久，以至于任何测试都不会靠它自然退出来“通过”；回收不干净就会被残留检查抓到。
_GRANDCHILD_CODE = "import time\ntime.sleep(3600)\n"

PLUGIN_INFO = PluginInfo(
    plugin_id="cn.duohelm.sim.echo",
    plugin_version="0.1.0",
    contract_versions={LIFECYCLE_CONTRACT: "1.0.0", ECHO_CONTRACT: "1.0.0"},
    capabilities=("echo",),
)


def modes_enabled(environ: dict[str, str] | None = None) -> bool:
    env = os.environ if environ is None else environ
    return env.get(ENV_TEST_MODES) == "1"


def _wait_or_cancel(context: grpc.ServicerContext, delay_ms: int) -> None:
    """等待 delay_ms 毫秒；RPC 提前结束（超时 / 断开 / 服务器停止）时立即返回。"""
    if delay_ms <= 0:
        return
    done = threading.Event()
    if not context.add_callback(done.set):
        return  # RPC 在注册回调前就已结束：回调永远不会触发，不能再等满 delay_ms
    done.wait(delay_ms / 1000)


def _spawn_grandchild() -> int:
    # 不继承标准流：孙进程不能持有内核的管道，否则会拖住日志转发的收尾；其余属性（进程组 / Job）由托管方管理。
    child = subprocess.Popen(
        [sys.executable, "-c", _GRANDCHILD_CODE],
        stdin=subprocess.DEVNULL,
        stdout=subprocess.DEVNULL,
        stderr=subprocess.DEVNULL,
    )
    return child.pid


def _command_reply(message: str) -> str | None:
    """处理测试模式命令；返回应回显的文本，None 表示不是命令（按普通回显处理）。"""
    if not modes_enabled():
        return None
    if message == CRASH_COMMAND:
        os._exit(CRASH_EXIT_CODE)
    if message == GRANDCHILD_COMMAND:
        return f"grandchild:{_spawn_grandchild()}"
    if message == PIDS_COMMAND:
        return f"pids:{os.getpid()}"
    return None


def _reply(message: str) -> str:
    reply = _command_reply(message)
    return message if reply is None else reply


class EchoService:
    def Echo(  # noqa: N802
        self, request: echo_pb2.EchoRequest, context: grpc.ServicerContext
    ) -> echo_pb2.EchoResponse:
        _wait_or_cancel(context, request.delay_ms)
        if not context.is_active():
            # 客户端已超时 / 断开：不再执行 @sim:crash、@sim:grandchild 的副作用（与 EchoStream 同口径）；响应无人接收。
            return echo_pb2.EchoResponse()
        return echo_pb2.EchoResponse(message=_reply(request.message), pid=os.getpid())

    def EchoStream(  # noqa: N802
        self, request_iterator: Iterator[echo_pb2.EchoStreamRequest], context: grpc.ServicerContext
    ) -> Iterator[echo_pb2.EchoStreamResponse]:
        for request in request_iterator:
            _wait_or_cancel(context, request.delay_ms)
            if not context.is_active():
                return
            yield echo_pb2.EchoStreamResponse(message=_reply(request.message), pid=os.getpid())


def register(server: grpc.Server) -> None:
    """把 EchoService 挂到 SDK 已装好鉴权的 server 上（用通用 handler，免去对未标注类型的生成存根的依赖）。"""
    service = EchoService()
    handler = grpc.method_handlers_generic_handler(
        SERVICE_NAME,
        {
            "Echo": grpc.unary_unary_rpc_method_handler(
                service.Echo,
                request_deserializer=echo_pb2.EchoRequest.FromString,
                response_serializer=echo_pb2.EchoResponse.SerializeToString,
            ),
            "EchoStream": grpc.stream_stream_rpc_method_handler(
                service.EchoStream,
                request_deserializer=echo_pb2.EchoStreamRequest.FromString,
                response_serializer=echo_pb2.EchoStreamResponse.SerializeToString,
            ),
        },
    )
    server.add_generic_rpc_handlers((handler,))
