"""入口：`python -m duohelm_sim_echo`（内核按 duohelm.toml 的 entrypoint 拉起）。"""

import sys

from duohelm_sdk import run_plugin
from duohelm_sim_echo.service import PLUGIN_INFO, register

if __name__ == "__main__":
    sys.exit(run_plugin(PLUGIN_INFO, [register]))
