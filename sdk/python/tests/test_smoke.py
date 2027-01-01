"""冒烟测试：生成契约经 duohelm-proto 装进 .venv 后可被导入，并完成序列化 / 反序列化往返。"""

import json
import os
import sys
from importlib import metadata
from pathlib import Path

from duohelm.echo.v1 import echo_pb2, echo_pb2_grpc
from duohelm.marketdata.history.v1 import history_pb2, history_pb2_grpc
from duohelm.marketdata.realtime.v1 import realtime_pb2, realtime_pb2_grpc
from duohelm.plugin.v1 import lifecycle_pb2, lifecycle_pb2_grpc

import duohelm_sdk
from duohelm_sdk.testing import is_cleared_env_name


def test_generated_contracts_come_from_the_installed_duohelm_proto() -> None:
    # 经 [tool.uv.sources] 装进 .venv 的 duohelm-proto 提供生成代码，而不是靠 pytest 的 rootdir / sys.path 凑出来。
    assert sys.prefix != sys.base_prefix, "测试必须在 uv 管理的 .venv 里运行"
    direct_url = json.loads(metadata.distribution("duohelm-proto").read_text("direct_url.json") or "{}")
    assert direct_url["url"].endswith("/gen/python")
    assert direct_url["dir_info"]["editable"] is True

    gen_python = Path(lifecycle_pb2.__file__).resolve().parents[3]
    assert (gen_python.parent.name, gen_python.name) == ("gen", "python")
    assert Path(echo_pb2.__file__).resolve().is_relative_to(gen_python)


def test_generated_grpc_modules_import_and_expose_the_services() -> None:
    # *_pb2_grpc.py 在导入时就会核对运行期 grpcio 不低于生成它的 grpcio-tools；只导入 *_pb2 覆盖不到这道检查。
    # 生成的 grpc 存根没有类型标注（pyright strict 不允许直接引用其成员），这里只按名字确认服务确实生成了。
    assert "EchoServiceStub" in dir(echo_pb2_grpc)
    assert "add_EchoServiceServicer_to_server" in dir(echo_pb2_grpc)
    assert "PluginLifecycleStub" in dir(lifecycle_pb2_grpc)
    assert "add_PluginLifecycleServicer_to_server" in dir(lifecycle_pb2_grpc)


def test_sdk_package_is_isolated_from_generated_namespace() -> None:
    # SDK 的顶层包固定为 duohelm_sdk，不占用 duohelm 顶层包名（生成物使用 duohelm.*）。
    assert duohelm_sdk.__name__ == "duohelm_sdk"
    assert lifecycle_pb2.DESCRIPTOR.package == "duohelm.plugin.v1"
    assert echo_pb2.DESCRIPTOR.package == "duohelm.echo.v1"


def test_handshake_messages_round_trip_with_appended_fields() -> None:
    request = lifecycle_pb2.HandshakeRequest(
        contract_version="duohelm.plugin.v1",
        kernel_version="0.1.0",
        kernel_contracts={"duohelm.plugin.v1": "1.0.0", "duohelm.echo.v1": "1.0.0"},
    )
    decoded_request = lifecycle_pb2.HandshakeRequest.FromString(request.SerializeToString())
    assert decoded_request == request
    assert decoded_request.kernel_contracts["duohelm.echo.v1"] == "1.0.0"

    response = lifecycle_pb2.HandshakeResponse(
        contract_version="duohelm.plugin.v1",
        capabilities=["echo"],
        plugin_id="cn.duohelm.sim.echo",
        plugin_version="0.1.0",
        contract_versions={"duohelm.plugin.v1": "1.0.0"},
    )
    decoded_response = lifecycle_pb2.HandshakeResponse.FromString(response.SerializeToString())
    assert decoded_response == response
    assert decoded_response.plugin_id == "cn.duohelm.sim.echo"

    health = lifecycle_pb2.HealthResponse(ready=True, status_message="ok")
    assert lifecycle_pb2.HealthResponse.FromString(health.SerializeToString()) == health
    shutdown = lifecycle_pb2.ShutdownRequest(grace_period_ms=5000)
    assert lifecycle_pb2.ShutdownRequest.FromString(shutdown.SerializeToString()).grace_period_ms == 5000


def test_echo_messages_round_trip() -> None:
    request = echo_pb2.EchoRequest(message="你好", delay_ms=10)
    assert echo_pb2.EchoRequest.FromString(request.SerializeToString()) == request

    response = echo_pb2.EchoResponse(message="你好", pid=1234)
    assert echo_pb2.EchoResponse.FromString(response.SerializeToString()) == response

    stream_request = echo_pb2.EchoStreamRequest(message="s", delay_ms=0)
    assert echo_pb2.EchoStreamRequest.FromString(stream_request.SerializeToString()) == stream_request
    stream_response = echo_pb2.EchoStreamResponse(message="s", pid=1)
    assert echo_pb2.EchoStreamResponse.FromString(stream_response.SerializeToString()) == stream_response


def test_market_data_contracts_import_and_expose_the_services() -> None:
    assert realtime_pb2.DESCRIPTOR.package == "duohelm.marketdata.realtime.v1"
    assert history_pb2.DESCRIPTOR.package == "duohelm.marketdata.history.v1"
    assert "RealtimeServiceStub" in dir(realtime_pb2_grpc)
    assert "add_RealtimeServiceServicer_to_server" in dir(realtime_pb2_grpc)
    assert "HistoryServiceStub" in dir(history_pb2_grpc)
    assert "add_HistoryServiceServicer_to_server" in dir(history_pb2_grpc)


def test_snapshot_optional_prices_distinguish_unset_from_zero() -> None:
    unset = realtime_pb2.Snapshot(symbol="600000.SH", received_at_ns=1)
    zero = realtime_pb2.Snapshot(
        symbol="600000.SH",
        received_at_ns=1,
        source_time_ns=0,
        last_price_e4=0,
        open_price_e4=0,
        prev_close_e4=0,
    )
    decoded_unset = realtime_pb2.Snapshot.FromString(unset.SerializeToString())
    decoded_zero = realtime_pb2.Snapshot.FromString(zero.SerializeToString())
    for field in ("source_time_ns", "last_price_e4", "open_price_e4", "prev_close_e4"):
        assert not decoded_unset.HasField(field), field
        assert decoded_zero.HasField(field), field


def test_snapshot_batch_keeps_every_snapshot_of_the_same_minute_in_order() -> None:
    # 同一代码、同一分钟内的开、高、低、收：一批里四份都要能放下，顺序不变。
    minute_ns = 1_772_415_000_000_000_000
    prices = [100_000, 101_500, 99_000, 100_500]
    batch = realtime_pb2.SnapshotBatch(
        snapshots=[
            realtime_pb2.Snapshot(
                symbol="600000.SH",
                received_at_ns=minute_ns + i * 1_000_000_000,
                source_time_ns=minute_ns + i * 1_000_000_000,
                last_price_e4=price,
                open_price_e4=prices[0],
            )
            for i, price in enumerate(prices)
        ]
    )
    response = realtime_pb2.SubscribeResponse(snapshots=batch)
    decoded = realtime_pb2.SubscribeResponse.FromString(response.SerializeToString())
    assert decoded.WhichOneof("payload") == "snapshots"
    assert [s.symbol for s in decoded.snapshots.snapshots] == ["600000.SH"] * 4
    assert [s.last_price_e4 for s in decoded.snapshots.snapshots] == prices


def test_source_status_can_express_a_partially_live_connection() -> None:
    status = realtime_pb2.SourceStatus(
        connections=[
            realtime_pb2.Connection(
                id=1,
                state=realtime_pb2.CONNECTION_STATE_CONNECTED,
                assigned_symbols=["600000.SH", "000001.SZ"],
                live_symbols=["000001.SZ"],
            )
        ]
    )
    response = realtime_pb2.SubscribeResponse(status=status)
    decoded = realtime_pb2.SubscribeResponse.FromString(response.SerializeToString())
    assert decoded.WhichOneof("payload") == "status"
    (connection,) = decoded.status.connections
    assert connection.state == realtime_pb2.CONNECTION_STATE_CONNECTED
    assert list(connection.assigned_symbols) == ["600000.SH", "000001.SZ"]
    assert list(connection.live_symbols) == ["000001.SZ"]


def test_sandbox_redirects_home_and_clears_project_env(sandbox: Path) -> None:
    # autouse 沙箱（duohelm_sdk.testing）：HOME 等指向测试私有目录，DUOHELM_* / GIT_* / 代理变量被清理。
    assert Path(os.environ["HOME"]) == sandbox
    assert Path(os.environ["USERPROFILE"]) == sandbox
    assert Path.home() == sandbox
    assert not [name for name in os.environ if name.startswith(("DUOHELM_", "GIT_"))]
    assert "HTTP_PROXY" not in os.environ


def test_sandbox_env_name_matching_ignores_case() -> None:
    # POSIX 的环境变量区分大小写，`git_dir`、`http_proxy` 这类小写变体同样会被工具读取，必须一起清掉。
    cleared = (
        "GIT_DIR",
        "git_dir",
        "Git_Config_Global",
        "DUOHELM_HOME",
        "duohelm_home",
        "HTTP_PROXY",
        "http_proxy",
        "Grpc_Proxy",
    )
    for name in cleared:
        assert is_cleared_env_name(name), name
    for name in ("PATH", "GITHUB_TOKEN", "DUOHELM", "NO_PROXY_X", "HOME"):
        assert not is_cleared_env_name(name), name
