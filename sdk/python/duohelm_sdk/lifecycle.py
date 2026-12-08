"""内置 PluginLifecycle 实现：Handshake 上报身份与契约，Health 报告就绪，Shutdown 请求有序退出。"""

from __future__ import annotations

from collections.abc import Mapping, Sequence
from dataclasses import dataclass
from typing import Protocol

import grpc
from duohelm.plugin.v1 import lifecycle_pb2, lifecycle_pb2_grpc

# 主生命周期契约名：HandshakeRequest / HandshakeResponse 的字段 1 都固定填它，精确版本号放在 contract_versions。
LIFECYCLE_CONTRACT = "duohelm.plugin.v1"


@dataclass(frozen=True)
class PluginInfo:
    """插件在 Handshake 里上报的身份与能力，必须与 duohelm.toml 一致（内核逐项核对）。"""

    plugin_id: str
    plugin_version: str
    # 插件实现的全部契约及其 SemVer，必须包含主生命周期契约 duohelm.plugin.v1。
    contract_versions: Mapping[str, str]
    capabilities: Sequence[str] = ()

    def __post_init__(self) -> None:
        if not self.plugin_id or not self.plugin_version:
            raise ValueError("plugin_id 与 plugin_version 不能为空")
        if LIFECYCLE_CONTRACT not in self.contract_versions:
            raise ValueError(f"contract_versions 必须包含主生命周期契约 {LIFECYCLE_CONTRACT}")


class LifecycleHost(Protocol):
    """LifecycleService 需要运行时提供的两件事。"""

    def health(self) -> tuple[bool, str]:
        """(是否就绪, 状态说明)。"""
        ...

    def request_shutdown(self, grace_seconds: float | None) -> None:
        """登记退出请求并立即返回（不得在调用线程里同步停止服务器）；None 表示由插件自行决定宽限期。

        实现可能取锁，因此只在普通线程（如 gRPC 工作线程）里调用，不得在信号处理函数里调用。
        """
        ...


class LifecycleService(lifecycle_pb2_grpc.PluginLifecycleServicer):
    def __init__(self, info: PluginInfo, host: LifecycleHost) -> None:
        self._info = info
        self._host = host

    def Handshake(  # noqa: N802 - gRPC 生成的方法名
        self, request: lifecycle_pb2.HandshakeRequest, context: grpc.ServicerContext
    ) -> lifecycle_pb2.HandshakeResponse:
        if request.contract_version != LIFECYCLE_CONTRACT:
            context.abort(
                grpc.StatusCode.INVALID_ARGUMENT,
                f"不支持的生命周期契约 {request.contract_version!r}，本插件只实现 {LIFECYCLE_CONTRACT!r}",
            )
        return lifecycle_pb2.HandshakeResponse(
            contract_version=LIFECYCLE_CONTRACT,
            capabilities=list(self._info.capabilities),
            plugin_id=self._info.plugin_id,
            plugin_version=self._info.plugin_version,
            contract_versions=dict(self._info.contract_versions),
        )

    def Health(  # noqa: N802
        self, request: lifecycle_pb2.HealthRequest, context: grpc.ServicerContext
    ) -> lifecycle_pb2.HealthResponse:
        ready, message = self._host.health()
        return lifecycle_pb2.HealthResponse(ready=ready, status_message=message)

    def Shutdown(  # noqa: N802
        self, request: lifecycle_pb2.ShutdownRequest, context: grpc.ServicerContext
    ) -> lifecycle_pb2.ShutdownResponse:
        # 只登记请求并立刻返回响应；真正的 server.stop(grace) 由运行时的主线程在响应送出之后异步执行。
        # 在这里同步 stop(0) 会取消本 RPC 自己，内核收到的是 CANCELLED 而不是 ShutdownResponse。
        grace_ms = request.grace_period_ms
        self._host.request_shutdown(grace_ms / 1000 if grace_ms > 0 else None)
        return lifecycle_pb2.ShutdownResponse()
