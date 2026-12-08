"""服务端 Token 鉴权拦截器：一元与流式 RPC 都必须带 `authorization: Bearer <token>`。

语义与内核侧 pluginipc 的服务端校验器逐条对齐（fail closed）：
  - authorization 必须恰好一条，且严格以大小写敏感的 "Bearer " 开头；
  - 比较用 hmac.compare_digest（先各取 SHA-256，使比较与期望 Token 的长度无关）；
  - 任何失败（缺失、重复、前缀不对、Token 不符、值不是文本）都返回同一个 UNAUTHENTICATED，
    不区分原因，也不含 Token 内容；业务 handler 不会被调用。
"""

from __future__ import annotations

import hashlib
import hmac
from collections.abc import Callable, Iterator
from typing import Any

import grpc

AUTH_METADATA_KEY = "authorization"
_BEARER_PREFIX = "Bearer "
_DENY_MESSAGE = "缺少或无效的会话 Token"


def _digest(text: str) -> bytes:
    return hashlib.sha256(text.encode("utf-8", errors="surrogatepass")).digest()


def _deny_unary(request: object, context: grpc.ServicerContext) -> object:
    context.abort(grpc.StatusCode.UNAUTHENTICATED, _DENY_MESSAGE)
    raise AssertionError("unreachable: context.abort 总是抛出异常")  # pragma: no cover


def _deny_stream(request_or_iterator: object, context: grpc.ServicerContext) -> Iterator[object]:
    context.abort(grpc.StatusCode.UNAUTHENTICATED, _DENY_MESSAGE)
    raise AssertionError("unreachable: context.abort 总是抛出异常")  # pragma: no cover


class BearerTokenInterceptor(grpc.ServerInterceptor):  # pyright: ignore[reportUntypedBaseClass]
    """校验会话 Token 的服务端拦截器。必须是 grpc.server(interceptors=[...]) 里的第一个拦截器。"""

    def __init__(self, token: str) -> None:
        if token == "":
            raise ValueError("会话 Token 不能为空")
        self._want = _digest(token)

    def authorized(self, metadata: tuple[tuple[str, str | bytes], ...] | None) -> bool:
        """metadata 是否带有恰好一条合法的 Bearer Token。"""
        values = [value for key, value in (metadata or ()) if key.lower() == AUTH_METADATA_KEY]
        if len(values) != 1:
            return False
        header = values[0]
        if not isinstance(header, str) or not header.startswith(_BEARER_PREFIX):
            return False
        return hmac.compare_digest(self._want, _digest(header[len(_BEARER_PREFIX) :]))

    def intercept_service(
        self,
        continuation: Callable[[grpc.HandlerCallDetails], grpc.RpcMethodHandler[Any, Any] | None],
        handler_call_details: grpc.HandlerCallDetails,
    ) -> grpc.RpcMethodHandler[Any, Any] | None:
        handler = continuation(handler_call_details)
        metadata = tuple(handler_call_details.invocation_metadata or ())
        if self.authorized(metadata):
            return handler
        # 拒绝处理器的 RPC 类型必须与真实处理器一致：用一元处理器去应答双向流会让 grpc 运行期错乱。
        # 方法不存在时没有“真实类型”可对照，统一用一元拒绝处理器：未鉴权的调用者看到的永远是 UNAUTHENTICATED，
        # 而不是借 UNIMPLEMENTED 探测出有哪些方法。
        if handler is None:
            return grpc.unary_unary_rpc_method_handler(_deny_unary)
        if handler.request_streaming and handler.response_streaming:
            return grpc.stream_stream_rpc_method_handler(_deny_stream)
        if handler.request_streaming:
            return grpc.stream_unary_rpc_method_handler(_deny_unary)
        if handler.response_streaming:
            return grpc.unary_stream_rpc_method_handler(_deny_stream)
        return grpc.unary_unary_rpc_method_handler(_deny_unary)
