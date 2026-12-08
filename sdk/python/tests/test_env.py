"""PluginEnv：四个 DUOHELM_* 环境变量的严格校验（与内核 pluginipc 同口径，fail closed）。"""

import base64
import os

import pytest

from duohelm_sdk.env import (
    ENV_ENDPOINT,
    ENV_READY_FILE,
    ENV_SESSION_TOKEN,
    ENV_TRANSPORT,
    MAX_UDS_PATH_BYTES,
    PluginEnv,
    PluginEnvError,
)

TOKEN = base64.urlsafe_b64encode(bytes(range(32))).decode("ascii").rstrip("=")
READY = os.path.abspath(os.path.join(os.sep, "run", "ready"))
UDS = os.path.abspath(os.path.join(os.sep, "run", "p.sock"))


def tcp_env(**overrides: str) -> dict[str, str]:
    env = {ENV_TRANSPORT: "tcp", ENV_ENDPOINT: "127.0.0.1:0", ENV_READY_FILE: READY, ENV_SESSION_TOKEN: TOKEN}
    env.update(overrides)
    return env


def test_valid_tcp_and_uds_environments_parse() -> None:
    env = PluginEnv.from_environ(tcp_env())
    assert (env.transport, env.endpoint, env.ready_file, env.token) == ("tcp", "127.0.0.1:0", READY, TOKEN)
    uds = PluginEnv.from_environ(tcp_env(**{ENV_TRANSPORT: "uds", ENV_ENDPOINT: UDS}))
    assert (uds.transport, uds.endpoint) == ("uds", UDS)


def test_from_environ_defaults_to_os_environ(monkeypatch: pytest.MonkeyPatch) -> None:
    for name, value in tcp_env().items():
        monkeypatch.setenv(name, value)
    assert PluginEnv.from_environ().token == TOKEN


@pytest.mark.parametrize("missing", [ENV_TRANSPORT, ENV_ENDPOINT, ENV_READY_FILE, ENV_SESSION_TOKEN])
def test_missing_or_empty_variable_is_rejected(missing: str) -> None:
    env = tcp_env()
    del env[missing]
    with pytest.raises(PluginEnvError, match=missing):
        PluginEnv.from_environ(env)
    with pytest.raises(PluginEnvError, match=missing):
        PluginEnv.from_environ(tcp_env(**{missing: ""}))


@pytest.mark.parametrize("transport", ["TCP", "udp", "pipe", " tcp"])
def test_unknown_transport_is_rejected(transport: str) -> None:
    with pytest.raises(PluginEnvError, match=ENV_TRANSPORT):
        PluginEnv.from_environ(tcp_env(**{ENV_TRANSPORT: transport}))


@pytest.mark.parametrize(
    "endpoint",
    [
        "0.0.0.0:0",
        "[::]:0",
        "[::1]:0",
        "localhost:0",
        "127.0.0.2:0",
        "127.0.0.1",
        "127.0.0.1:",
        "127.0.0.1:65536",
        "127.0.0.1:-1",
        "127.0.0.1:080",
        "127.0.0.1:+80",
        "127.0.0.1: 80",
        "127.0.0.1:८०",  # 非 ASCII 数字
        "unix:/run/x.sock",
        " 127.0.0.1:0",
    ],
)
def test_tcp_endpoint_must_be_exactly_loopback_ipv4(endpoint: str) -> None:
    with pytest.raises(PluginEnvError, match=ENV_ENDPOINT):
        PluginEnv.from_environ(tcp_env(**{ENV_ENDPOINT: endpoint}))


@pytest.mark.parametrize("port", ["0", "1", "443", "65535"])
def test_tcp_port_bounds_are_accepted(port: str) -> None:
    assert PluginEnv.from_environ(tcp_env(**{ENV_ENDPOINT: "127.0.0.1:" + port})).endpoint.endswith(":" + port)


@pytest.mark.parametrize("endpoint", ["relative.sock", "run/p.sock", "p.sock"])
def test_uds_endpoint_must_be_an_absolute_path(endpoint: str) -> None:
    with pytest.raises(PluginEnvError, match=ENV_ENDPOINT):
        PluginEnv.from_environ(tcp_env(**{ENV_TRANSPORT: "uds", ENV_ENDPOINT: endpoint}))


def test_uds_path_with_nul_or_too_long_is_rejected() -> None:
    with pytest.raises(PluginEnvError, match=ENV_ENDPOINT):
        PluginEnv.from_environ(tcp_env(**{ENV_TRANSPORT: "uds", ENV_ENDPOINT: UDS + "\x00x"}))
    too_long = os.path.abspath(os.path.join(os.sep, "r", "a" * MAX_UDS_PATH_BYTES))
    with pytest.raises(PluginEnvError, match=ENV_ENDPOINT):
        PluginEnv.from_environ(tcp_env(**{ENV_TRANSPORT: "uds", ENV_ENDPOINT: too_long}))


def test_ready_file_must_be_absolute_without_nul() -> None:
    for bad in ("ready", "./ready", READY + "\x00"):
        with pytest.raises(PluginEnvError, match=ENV_READY_FILE):
            PluginEnv.from_environ(tcp_env(**{ENV_READY_FILE: bad}))


@pytest.mark.parametrize(
    "token",
    [
        "short",
        TOKEN[:-1],
        TOKEN + "A",
        TOKEN[:-1] + "=",
        TOKEN[:-1] + "+",  # 标准 Base64 字母表
        TOKEN[:-1] + "/",
        TOKEN[:-1] + " ",
        # 末位多余的位非 0 的非规范编码：解码后与原文不一致
        TOKEN[:-1] + "B",
        "é" * 43,
    ],
)
def test_malformed_token_is_rejected_without_echoing_it(token: str) -> None:
    with pytest.raises(PluginEnvError, match=ENV_SESSION_TOKEN) as info:
        PluginEnv.from_environ(tcp_env(**{ENV_SESSION_TOKEN: token}))
    assert token not in str(info.value) or token == ""


def test_token_never_appears_in_repr_or_errors() -> None:
    env = PluginEnv.from_environ(tcp_env())
    assert TOKEN not in repr(env)
    assert TOKEN not in str(env)
    bad = tcp_env(**{ENV_ENDPOINT: "0.0.0.0:0"})
    with pytest.raises(PluginEnvError) as info:
        PluginEnv.from_environ(bad)
    assert TOKEN not in str(info.value)


def test_env_is_immutable() -> None:
    env = PluginEnv.from_environ(tcp_env())
    with pytest.raises(AttributeError):
        env.token = "x"  # type: ignore[misc]  # pyright: ignore[reportAttributeAccessIssue]
