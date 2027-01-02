"""入口：`python -m duohelm_eltdx`（内核按 duohelm.toml 的 entrypoint 拉起）。启动时不导入 eltdx、不联网。"""

import sys

from duohelm_eltdx.library import utf8_output
from duohelm_eltdx.service import PLUGIN_INFO, RealtimeService, register
from duohelm_sdk import run_plugin

if __name__ == "__main__":
    utf8_output()
    service = RealtimeService()
    try:
        code = run_plugin(PLUGIN_INFO, [register(service)])
    finally:
        service.close()
    sys.exit(code)
