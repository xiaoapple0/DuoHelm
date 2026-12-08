"""BearerTokenInterceptor：一元与流式 RPC 都必须带正确 Token；失败一律 UNAUTHENTICATED 且业务 handler 不被调用。"""

from __future__ import annotations

import hmac
from collections.abc import Iterator
from concurrent import futures
from typing import Any

import grpc
import pytest
from duohelm.echo.v1 import echo_pb2
from support import TOKEN, WRONG_TOKEN, bearer, register_echo

from duohelm_sdk import auth
from duohelm_sdk.auth import BearerTokenInterceptor

ECHO = "/duohelm.echo.v1.EchoService/Echo"
ECHO_STREAM = "/duohelm.echo.v1.EchoService/EchoStream"


@pytest.fixture
def channel() -> Iterator[grpc.Channel]:
    server = grpc.server(futures.ThreadPoolExecutor(max_workers=4), interceptors=[BearerTokenInterceptor(TOKEN)])
    register_echo(server)
    port = server.add_insecure_port("127.0.0.1:0")
    server.start()
    with grpc.insecure_channel(f"127.0.0.1:{port}") as ch:
        yield ch
    server.stop(0).wait(5)


def call_unary(ch: grpc.Channel, metadata: Any = None) -> echo_pb2.EchoResponse:
    stub = ch.unary_unary(
        ECHO,
        request_serializer=echo_pb2.EchoRequest.SerializeToString,
        response_deserializer=echo_pb2.EchoResponse.FromString,
    )
    return stub(echo_pb2.EchoRequest(message="hi"), metadata=metadata, timeout=5)


def call_stream(ch: grpc.Channel, metadata: Any = None) -> list[str]:
    stub = ch.stream_stream(
        ECHO_STREAM,
        request_serializer=echo_pb2.EchoStreamRequest.SerializeToString,
        response_deserializer=echo_pb2.EchoStreamResponse.FromString,
    )
    frames = (echo_pb2.EchoStreamRequest(message=m) for m in ("a", "b", "c"))
    return [r.message for r in stub(frames, metadata=metadata, timeout=5)]


def test_correct_token_passes_unary_and_streaming(channel: grpc.Channel) -> None:
    assert call_unary(channel, bearer(TOKEN)).message == "hi"
    assert call_stream(channel, bearer(TOKEN)) == ["a", "b", "c"]


BAD_METADATA: list[tuple[str, Any]] = [
    ("missing", None),
    ("wrong-token", bearer(WRONG_TOKEN)),
    ("empty-token", (("authorization", "Bearer "),)),
    ("no-prefix", (("authorization", TOKEN),)),
    ("lowercase-scheme", (("authorization", "bearer " + TOKEN),)),
    ("basic-scheme", (("authorization", "Basic " + TOKEN),)),
    ("trailing-space", (("authorization", "Bearer " + TOKEN + " "),)),
    ("duplicate-same", (("authorization", "Bearer " + TOKEN), ("authorization", "Bearer " + TOKEN))),
    ("duplicate-good-then-bad", (("authorization", "Bearer " + TOKEN), ("authorization", "Bearer " + WRONG_TOKEN))),
    ("binary-valued", (("authorization-bin", ("Bearer " + TOKEN).encode()),)),
    ("other-header", (("x-token", TOKEN),)),
]


@pytest.mark.parametrize("metadata", [m for _, m in BAD_METADATA], ids=[i for i, _ in BAD_METADATA])
def test_unary_rejects_bad_credentials(channel: grpc.Channel, metadata: Any) -> None:
    with pytest.raises(grpc.RpcError) as info:
        call_unary(channel, metadata)
    assert isinstance(info.value, grpc.Call)
    assert info.value.code() == grpc.StatusCode.UNAUTHENTICATED


@pytest.mark.parametrize("metadata", [m for _, m in BAD_METADATA], ids=[i for i, _ in BAD_METADATA])
def test_streaming_rejects_bad_credentials(channel: grpc.Channel, metadata: Any) -> None:
    with pytest.raises(grpc.RpcError) as info:
        call_stream(channel, metadata)
    assert isinstance(info.value, grpc.Call)
    assert info.value.code() == grpc.StatusCode.UNAUTHENTICATED


def test_unknown_method_without_token_is_unauthenticated_not_unimplemented(channel: grpc.Channel) -> None:
    stub = channel.unary_unary("/duohelm.nope.v1.Nope/Nope", request_serializer=bytes, response_deserializer=bytes)
    with pytest.raises(grpc.RpcError) as info:
        stub(b"", timeout=5)
    assert isinstance(info.value, grpc.Call)
    assert info.value.code() == grpc.StatusCode.UNAUTHENTICATED


def test_unknown_method_with_token_is_unimplemented(channel: grpc.Channel) -> None:
    stub = channel.unary_unary("/duohelm.nope.v1.Nope/Nope", request_serializer=bytes, response_deserializer=bytes)
    with pytest.raises(grpc.RpcError) as info:
        stub(b"", metadata=bearer(TOKEN), timeout=5)
    assert isinstance(info.value, grpc.Call)
    assert info.value.code() == grpc.StatusCode.UNIMPLEMENTED


def test_denial_message_does_not_leak_the_token(channel: grpc.Channel) -> None:
    with pytest.raises(grpc.RpcError) as info:
        call_unary(channel, bearer(WRONG_TOKEN))
    assert isinstance(info.value, grpc.Call)
    text = (info.value.details() or "") + str(info.value)
    assert TOKEN not in text and WRONG_TOKEN not in text


def test_token_comparison_uses_hmac_compare_digest(monkeypatch: pytest.MonkeyPatch) -> None:
    calls: list[tuple[bytes, bytes]] = []
    real = hmac.compare_digest

    def spy(a: bytes, b: bytes) -> bool:
        calls.append((a, b))
        return real(a, b)

    monkeypatch.setattr(auth.hmac, "compare_digest", spy)
    interceptor = BearerTokenInterceptor(TOKEN)
    assert interceptor.authorized(bearer(TOKEN))
    assert not interceptor.authorized(bearer(WRONG_TOKEN))
    assert len(calls) == 2
    assert all(len(a) == len(b) == 32 for a, b in calls), "比较的是定长 SHA-256 摘要，与 Token 长度无关"


def test_authorized_edge_cases() -> None:
    interceptor = BearerTokenInterceptor(TOKEN)
    assert not interceptor.authorized(None)
    assert not interceptor.authorized(())
    # 键名大小写不敏感（HTTP/2 头部在线上必为小写，这里防御性处理）
    assert interceptor.authorized((("Authorization", "Bearer " + TOKEN),))
    # 值为 bytes（-bin 以外的键出现二进制值）一律拒绝，而不是尝试解码
    assert not interceptor.authorized((("authorization", ("Bearer " + TOKEN).encode()),))


def test_empty_expected_token_is_refused() -> None:
    with pytest.raises(ValueError):
        BearerTokenInterceptor("")
