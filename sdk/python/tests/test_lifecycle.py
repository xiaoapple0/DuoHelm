"""内置 PluginLifecycle：Handshake 上报身份与契约、Health 报告就绪、Shutdown 只登记请求。"""

from __future__ import annotations

from collections.abc import Iterator
from concurrent import futures

import grpc
import pytest
from duohelm.plugin.v1 import lifecycle_pb2, lifecycle_pb2_grpc
from support import INFO, TOKEN, LifecycleClient

from duohelm_sdk.auth import BearerTokenInterceptor
from duohelm_sdk.lifecycle import LIFECYCLE_CONTRACT, LifecycleService, PluginInfo


class FakeHost:
    def __init__(self) -> None:
        self.ready = True
        self.message = "就绪"
        self.shutdowns: list[float | None] = []

    def health(self) -> tuple[bool, str]:
        return self.ready, self.message

    def request_shutdown(self, grace_seconds: float | None) -> None:
        self.shutdowns.append(grace_seconds)


@pytest.fixture
def host() -> FakeHost:
    return FakeHost()


@pytest.fixture
def client(host: FakeHost) -> Iterator[LifecycleClient]:
    server = grpc.server(futures.ThreadPoolExecutor(max_workers=2), interceptors=[BearerTokenInterceptor(TOKEN)])
    lifecycle_pb2_grpc.add_PluginLifecycleServicer_to_server(LifecycleService(INFO, host), server)  # pyright: ignore[reportUnknownMemberType]
    port = server.add_insecure_port("127.0.0.1:0")
    server.start()
    with grpc.insecure_channel(f"127.0.0.1:{port}") as channel:
        yield LifecycleClient(channel)
    server.stop(0).wait(5)


def test_handshake_reports_identity_contracts_and_capabilities(client: LifecycleClient) -> None:
    response = client.handshake()
    assert response.contract_version == LIFECYCLE_CONTRACT
    assert response.plugin_id == "cn.duohelm.test.sdk"
    assert response.plugin_version == "1.2.3"
    assert dict(response.contract_versions) == {LIFECYCLE_CONTRACT: "1.0.0", "duohelm.echo.v1": "1.0.0"}
    assert list(response.capabilities) == ["echo"]


def test_handshake_with_a_foreign_contract_is_rejected(client: LifecycleClient) -> None:
    with pytest.raises(grpc.RpcError) as info:
        client.handshake("duohelm.plugin.v9")
    assert isinstance(info.value, grpc.Call)
    assert info.value.code() == grpc.StatusCode.INVALID_ARGUMENT


def test_health_mirrors_the_host(client: LifecycleClient, host: FakeHost) -> None:
    assert client.health().ready is True
    host.ready, host.message = False, "正在退出"
    response = client.health()
    assert (response.ready, response.status_message) == (False, "正在退出")


@pytest.mark.parametrize(("grace_ms", "want"), [(0, None), (-5, None), (2500, 2.5)])
def test_shutdown_only_registers_the_request_and_returns(
    client: LifecycleClient, host: FakeHost, grace_ms: int, want: float | None
) -> None:
    assert client.shutdown(grace_ms) == lifecycle_pb2.ShutdownResponse()
    assert host.shutdowns == [want]


def test_plugin_info_requires_identity_and_the_lifecycle_contract() -> None:
    with pytest.raises(ValueError):
        PluginInfo(plugin_id="", plugin_version="1", contract_versions={LIFECYCLE_CONTRACT: "1.0.0"})
    with pytest.raises(ValueError):
        PluginInfo(plugin_id="a.b", plugin_version="", contract_versions={LIFECYCLE_CONTRACT: "1.0.0"})
    with pytest.raises(ValueError, match=LIFECYCLE_CONTRACT):
        PluginInfo(plugin_id="a.b", plugin_version="1", contract_versions={"duohelm.echo.v1": "1.0.0"})
