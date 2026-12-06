"""P1 探针的 Python 侧：grpcio 同步服务端，回显 StringValue，并强制校验会话 Token。

配置全部经环境变量传入（与 Issue #20 M1.6 规格的变量名一致，Token 不经命令行参数，避免出现在进程列表里）：

  DUOHELM_PLUGIN_TRANSPORT  "uds" 或 "tcp"
  DUOHELM_PLUGIN_ENDPOINT   uds 时是 socket 路径；tcp 时是 127.0.0.1:0
  DUOHELM_READY_FILE        绑定完成后写入实际端点的就绪文件路径（临时文件 + os.replace 原子落盘）
  DUOHELM_SESSION_TOKEN     一次性会话 Token（读取后立即从本进程环境中移除，绝不打印）
  P1_SKIP_UNLINK            仅探针用：设为 1 时退出前不显式删除 socket，用来单独观察 grpcio 自身是否清理

关闭信号：父进程关闭本进程的 stdin（读到 EOF）即优雅退出。Windows 没有 SIGTERM，stdin EOF 三平台一致。
bind 失败（例如 Windows 上 grpcio 不支持 unix:）时向 stderr 写 "P1-UNSUPPORTED: ..." 并以退出码 3 结束，
让探针把“不支持”与“崩溃”区分开。
"""

import hmac
import json
import os
import platform
import sys
from concurrent import futures

import grpc
from google import protobuf
from google.protobuf import wrappers_pb2

SERVICE = "duohelm.probe.v1.Echo"
EXIT_UNSUPPORTED = 3


def _deny(handler):
    """返回与原 handler 流式形态一致、总是以 UNAUTHENTICATED 终止的 handler。

    handler 为 None（方法不存在）时同样拒绝：未鉴权的调用方不应能借 UNIMPLEMENTED 探测方法是否存在。
    """

    def abort(*args):
        context = args[-1]
        context.abort(grpc.StatusCode.UNAUTHENTICATED, "missing or invalid session token")

    if handler is None or (not handler.request_streaming and not handler.response_streaming):
        return grpc.unary_unary_rpc_method_handler(abort)
    if handler.request_streaming and handler.response_streaming:
        return grpc.stream_stream_rpc_method_handler(abort)
    if handler.request_streaming:
        return grpc.stream_unary_rpc_method_handler(abort)
    return grpc.unary_stream_rpc_method_handler(abort)


class BearerAuth(grpc.ServerInterceptor):
    """校验 metadata 中的 authorization: Bearer <token>，覆盖一元与全部流式形态。"""

    def __init__(self, token):
        self._expected = ("Bearer " + token).encode("utf-8")

    def intercept_service(self, continuation, handler_call_details):
        got = b""
        for key, value in handler_call_details.invocation_metadata:
            if key == "authorization":
                got = value.encode("utf-8") if isinstance(value, str) else value
                break
        handler = continuation(handler_call_details)
        # compare_digest 为常量时间比较；长度不同也走同一比较路径。
        if not hmac.compare_digest(got, self._expected):
            return _deny(handler)
        return handler


def _unary(request, context):
    return wrappers_pb2.StringValue(value="echo:" + request.value)


def _bidi(request_iterator, context):
    for request in request_iterator:
        yield wrappers_pb2.StringValue(value="echo:" + request.value)


def _build_server(token):
    server = grpc.server(futures.ThreadPoolExecutor(max_workers=4), interceptors=[BearerAuth(token)])
    string_value = wrappers_pb2.StringValue
    handlers = {
        "Unary": grpc.unary_unary_rpc_method_handler(
            _unary,
            request_deserializer=string_value.FromString,
            response_serializer=string_value.SerializeToString,
        ),
        "Bidi": grpc.stream_stream_rpc_method_handler(
            _bidi,
            request_deserializer=string_value.FromString,
            response_serializer=string_value.SerializeToString,
        ),
    }
    server.add_generic_rpc_handlers((grpc.method_handlers_generic_handler(SERVICE, handlers),))
    return server


def _write_ready(path, endpoint):
    """临时文件 + os.replace，避免 Go 侧读到半截或空文件。POSIX 下权限 0600（Windows 上 chmod 不设置 NTFS DACL）。"""
    tmp = path + ".tmp"
    with open(tmp, "w", encoding="utf-8") as f:
        f.write(endpoint)
    if os.name == "posix":
        os.chmod(tmp, 0o600)
    os.replace(tmp, path)


def _unsupported(message):
    print("P1-UNSUPPORTED: " + message, file=sys.stderr, flush=True)
    sys.exit(EXIT_UNSUPPORTED)


def main():
    transport = os.environ["DUOHELM_PLUGIN_TRANSPORT"]
    endpoint = os.environ["DUOHELM_PLUGIN_ENDPOINT"]
    ready_file = os.environ["DUOHELM_READY_FILE"]
    token = os.environ.pop("DUOHELM_SESSION_TOKEN")
    skip_unlink = os.environ.get("P1_SKIP_UNLINK") == "1"

    # 绑定前收紧 umask：新建的 socket 文件权限为 0600。Windows 无 POSIX umask 语义，跳过。
    if os.name == "posix":
        os.umask(0o077)

    server = _build_server(token)
    sock_path = None
    try:
        if transport == "uds":
            sock_path = endpoint
            listen = "unix:" + endpoint
        elif transport == "tcp":
            listen = endpoint  # 127.0.0.1:0，由系统分配随机回环端口
        else:
            raise SystemExit("unknown transport: " + transport)

        try:
            port = server.add_insecure_port(listen)
        except RuntimeError as e:
            _unsupported("add_insecure_port(%r) raised %s: %s" % (listen, type(e).__name__, e))
        if port == 0:
            _unsupported("add_insecure_port(%r) returned 0 (bind failed)" % listen)
        if transport == "tcp":
            endpoint = "127.0.0.1:%d" % port  # 无论传入什么，这里的主机固定为回环

        server.start()
        print(
            "P1-ENV " + json.dumps({
                "os": platform.platform(),
                "python": platform.python_version(),
                "grpcio": grpc.__version__,
                "protobuf": protobuf.__version__,
            }),
            flush=True,
        )
        _write_ready(ready_file, endpoint)

        # 阻塞到父进程关闭 stdin（EOF）。
        sys.stdin.buffer.read()
        server.stop(grace=2).wait()
    finally:
        if sock_path and not skip_unlink:
            try:
                os.unlink(sock_path)
            except FileNotFoundError:
                pass


if __name__ == "__main__":
    main()
