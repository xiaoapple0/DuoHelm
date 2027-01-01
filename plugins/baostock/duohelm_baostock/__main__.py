"""入口：`python -m duohelm_baostock`（内核按 duohelm.toml 的 entrypoint 拉起）。启动时不导入 baostock、不联网。"""

import sys

from duohelm_baostock.library import utf8_output
from duohelm_baostock.service import PLUGIN_INFO, register
from duohelm_baostock.session import Session
from duohelm_sdk import run_plugin

if __name__ == "__main__":
    utf8_output()
    session = Session()
    try:
        code = run_plugin(PLUGIN_INFO, [register(session)])
    finally:
        session.close()
    sys.exit(code)
