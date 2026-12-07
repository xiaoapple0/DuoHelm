package proctree

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// 辅助进程（TestHelperProcess 模式）：测试二进制自己按环境变量重入，扮演“内核”“插件”“孙进程”。
// 测试里不启动 go 子进程，也不依赖外部可执行文件。
const (
	envRole   = "PROCTREE_HELPER_ROLE"   // kernel | plugin | stubborn | sleeper | exit0
	envDir    = "PROCTREE_HELPER_DIR"    // 各辅助进程交换 pid 与标记文件的目录
	envMode   = "PROCTREE_HELPER_MODE"   // plugin 的行为，见 pluginMain
	envAction = "PROCTREE_HELPER_ACTION" // kernel 在插件就绪后的动作：wait | exit | panic
)

// 插件模式。
const (
	modeGraceful = "graceful" // 收到 SIGTERM 或 stdin 的 shutdown 行后退出 0；孙进程照常派生
	modeHang     = "hang"     // 忽略 SIGTERM，不读 stdin：只有强杀才能结束它
	modeExit7    = "exit7"    // 派生孙进程后立即以 7 退出，孙进程留在原地
	modeBare     = "bare"     // 不派生孙进程，就绪后立即以 0 退出
)

// helperWait 是辅助进程等待对方的上限；正常情况下毫秒级完成，宽松的上限只用来在失败时不挂死。
const helperWait = 30 * time.Second

// TestHelperProcess 不是真正的测试：以辅助进程身份运行时由 helperCmd 重入，环境变量里没有角色时立即返回。
func TestHelperProcess(t *testing.T) {
	role := os.Getenv(envRole)
	if role == "" {
		return
	}
	os.Exit(helperMain(role, os.Getenv(envDir), os.Getenv(envMode), os.Getenv(envAction)))
}

// helperCmd 构造重入测试二进制的命令。环境变量只在这里追加，调用方的沙箱环境保持不变。
func helperCmd(role, dir, mode, action string, extraEnv ...string) *exec.Cmd {
	cmd := exec.Command(os.Args[0], "-test.run=^TestHelperProcess$")
	cmd.Env = append(os.Environ(), envRole+"="+role, envDir+"="+dir, envMode+"="+mode, envAction+"="+action)
	cmd.Env = append(cmd.Env, extraEnv...)
	return cmd
}

func helperMain(role, dir, mode, action string) int {
	switch role {
	case "kernel":
		return kernelMain(dir, mode, action)
	case "plugin":
		return pluginMain(dir, mode)
	case "stubborn":
		return stubbornMain(dir)
	case "sleeper":
		return sleeperMain(dir)
	case "exit0":
		return 0
	default:
		fmt.Fprintf(os.Stderr, "未知辅助角色 %q\n", role)
		return 99
	}
}

// writePID 原子地写入 <dir>/<name>.pid（先写临时文件再改名），读取方不会读到半截内容。
func writePID(dir, name string) {
	writeFile(dir, name+".pid", strconv.Itoa(os.Getpid()))
}

func writeFile(dir, name, content string) {
	tmp := filepath.Join(dir, name+".tmp")
	if err := os.WriteFile(tmp, []byte(content), 0o600); err != nil {
		os.Exit(90)
	}
	if err := os.Rename(tmp, filepath.Join(dir, name)); err != nil {
		os.Exit(91)
	}
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func helperWaitFile(path string) bool {
	deadline := time.Now().Add(helperWait)
	for time.Now().Before(deadline) {
		if fileExists(path) {
			return true
		}
		time.Sleep(10 * time.Millisecond)
	}
	return false
}

// kernelMain 扮演内核：经 proctree.Start 启动插件，插件就绪后写 kernel.ready，然后按 action 退出或等待被杀。
func kernelMain(dir, mode, action string) int {
	cmd := helperCmd("plugin", dir, mode, "")
	if _, err := cmd.StdinPipe(); err != nil {
		return 80
	}
	if _, err := Start(context.Background(), cmd); err != nil {
		fmt.Fprintln(os.Stderr, "kernel: Start 失败:", err)
		return 81
	}
	if !helperWaitFile(filepath.Join(dir, "plugin.ready")) {
		return 82
	}
	writeFile(dir, "kernel.ready", "1")
	if action != "wait" && !helperWaitFile(filepath.Join(dir, "kernel.go")) {
		return 83
	}
	switch action {
	case "exit":
		return 3
	case "panic":
		panic("kernel 模拟未捕获的 panic")
	default: // wait：等着被强杀
		time.Sleep(10 * time.Minute)
		return 0
	}
}

// pluginMain 扮演插件：派生两个孙进程（忽略优雅退出的 stubborn 与会响应 SIGTERM 的 sleeper），登记 pid 后写 plugin.ready。
func pluginMain(dir, mode string) int {
	writePID(dir, "plugin")

	term := make(chan os.Signal, 1)
	switch mode {
	case modeHang:
		signal.Ignore(syscall.SIGTERM)
	default:
		signal.Notify(term, syscall.SIGTERM)
	}

	if mode != modeBare {
		for _, role := range []string{"stubborn", "sleeper"} {
			c := helperCmd(role, dir, "", "")
			if err := c.Start(); err != nil {
				return 70
			}
		}
		for _, name := range []string{"stubborn", "sleeper"} {
			if !helperWaitFile(filepath.Join(dir, name+".pid")) {
				return 71
			}
		}
	}
	writeFile(dir, "plugin.ready", "1")

	switch mode {
	case modeExit7, modeBare:
		// 等测试登记好进程引用（Windows 上要先打开句柄）再退出，否则进程可能在被登记前就已消失。
		if !helperWaitFile(filepath.Join(dir, "plugin.go")) {
			return 72
		}
		if mode == modeExit7 {
			return 7
		}
		return 0
	case modeHang:
		time.Sleep(10 * time.Minute)
		return 0
	}
	// graceful：stdin 的 shutdown 行（Windows 上的应用层停用请求）或 SIGTERM（POSIX）。
	shutdown := make(chan struct{}, 1)
	go func() {
		sc := bufio.NewScanner(os.Stdin)
		for sc.Scan() {
			if strings.TrimSpace(sc.Text()) == "shutdown" {
				shutdown <- struct{}{}
				return
			}
		}
	}()
	select {
	case <-term:
		writeFile(dir, "plugin.term", "1")
	case <-shutdown:
		writeFile(dir, "plugin.shutdown", "1")
	}
	return 0
}

// stubbornMain 是“忽略优雅退出的孙进程”：收到 SIGTERM 只记录一个标记文件，继续运行，只有强杀能结束它。
func stubbornMain(dir string) int {
	c := make(chan os.Signal, 4)
	signal.Notify(c, syscall.SIGTERM)
	writePID(dir, "stubborn")
	for range c {
		writeFile(dir, "stubborn.term", "1")
	}
	return 0
}

// sleeperMain 是会响应 SIGTERM 的孙进程：收到后写标记文件并退出。
func sleeperMain(dir string) int {
	c := make(chan os.Signal, 1)
	signal.Notify(c, syscall.SIGTERM)
	writePID(dir, "sleeper")
	<-c
	writeFile(dir, "sleeper.term", "1")
	return 0
}
