"""DuoHelm Python 插件 SDK（duohelm_sdk）。

插件只需要提供 [PluginInfo] 与业务服务的注册函数，交给 [run_plugin]：它读取内核注入的 DUOHELM_* 环境变量，
仅在本机回环绑定、装好 Token 鉴权，内置 PluginLifecycle（Handshake / Health / Shutdown），发布就绪文件，
并在 Shutdown RPC 或终止信号时优雅退出。
"""

from duohelm_sdk.auth import BearerTokenInterceptor
from duohelm_sdk.env import PluginEnv, PluginEnvError
from duohelm_sdk.lifecycle import LIFECYCLE_CONTRACT, PluginInfo
from duohelm_sdk.ready import publish_ready_file
from duohelm_sdk.server import PluginRuntime, PluginStartupError, ServiceRegistrar, bind_server, run_plugin

__all__ = [
    "LIFECYCLE_CONTRACT",
    "BearerTokenInterceptor",
    "PluginEnv",
    "PluginEnvError",
    "PluginInfo",
    "PluginRuntime",
    "PluginStartupError",
    "ServiceRegistrar",
    "__version__",
    "bind_server",
    "publish_ready_file",
    "run_plugin",
]

__version__ = "0.1.0"
