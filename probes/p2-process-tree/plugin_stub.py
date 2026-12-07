"""场景 5 的“插件”桩：模拟一个 Python 插件（SDK）进程。

行为：
- 登记自己的真实 pid（os.getpid()）、父 pid 与解释器路径到 py.pid / py.info；
- 派生一个忽略 SIGTERM / CTRL_BREAK 的 Python 孙进程并登记为 pygrand；
- 收到 SIGTERM（POSIX）或 CTRL_BREAK / SIGINT（Windows）时记录到 py.signals 并退出；
- 从 stdin 读一行 "shutdown"（代替 gRPC Shutdown RPC）后记录 plugin.graceful 并退出；
- stdin EOF 时继续存活（本探针里 Python 侧不做父进程监看，清理由内核侧机制负责）。
所有产物写在环境变量 P2_DIR 指向的目录里。
"""
import os
import signal
import subprocess
import sys
import threading
import time

D = os.environ["P2_DIR"]


def put(name, text, mode="w"):
    tmp = os.path.join(D, name + ".tmp")
    if mode == "w":
        with open(tmp, "w", encoding="utf-8") as f:
            f.write(text)
        os.replace(tmp, os.path.join(D, name))
    else:
        with open(os.path.join(D, name), "a", encoding="utf-8") as f:
            f.write(text)


GRAND = (
    "import os, signal, sys, time\n"
    "d = os.environ['P2_DIR']\n"
    "for s in (getattr(signal, 'SIGTERM', None), getattr(signal, 'SIGBREAK', None), signal.SIGINT):\n"
    "    if s is not None:\n"
    "        signal.signal(s, signal.SIG_IGN)\n"
    "tmp = os.path.join(d, 'pygrand.pid.tmp')\n"
    "with open(tmp, 'w') as f:\n"
    "    f.write(str(os.getpid()))\n"
    "os.replace(tmp, os.path.join(d, 'pygrand.pid'))\n"
    "while True:\n"
    "    time.sleep(1)\n"
)


def on_signal(signum, _frame):
    put("py.signals", signal.Signals(signum).name + "\n", "a")
    os._exit(0)


if os.name == "nt":
    for s in (signal.SIGBREAK, signal.SIGINT):
        signal.signal(s, on_signal)
else:
    for s in (signal.SIGTERM, signal.SIGINT):
        signal.signal(s, on_signal)

put("py.info", "pid=%d ppid=%d exe=%s prefix=%s base_prefix=%s" % (
    os.getpid(), os.getppid(), sys.executable, sys.prefix, sys.base_prefix))
put("py.pid", str(os.getpid()))
subprocess.Popen([sys.executable, "-c", GRAND], stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
while not os.path.exists(os.path.join(D, "pygrand.pid")):
    time.sleep(0.02)
put("plugin.ready", "ok")



def watch_stdin():
    for line in sys.stdin:
        if line.strip() == "shutdown":
            put("plugin.graceful", "shutdown" + chr(10))
            os._exit(0)


# 主线程用短 sleep 循环：Windows 上 Python 只在字节码边界处理 SIGBREAK，阻塞在 stdin 读上会延后信号处理。
# stdin 读取放在后台线程（真实 SDK 里 gRPC 服务线程同理）。stdin EOF 时继续存活：本探针里 Python 侧不做父进程监看。
threading.Thread(target=watch_stdin, daemon=True).start()
while True:
    time.sleep(0.05)
