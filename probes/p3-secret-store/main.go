// Command p3-secret-store 是探针 P3：三平台系统密钥库（Windows 凭据管理器 / macOS 钥匙串 / Linux Secret Service）
// 在 CGO_ENABLED=0 下的可用性、限制与泄漏行为的实测，用来为内核 secrets 包选型。
// 运行方法、通过标准与实测结论见 README.md。
//
// 探针是手动运行的一次性程序，不进入 CI 默认流水线与发布物，不使用任何真实凭证。
// 它只在名为 "DuoHelm Probe P3" 的服务下写入条目名以 "duohelm-probe-" 开头的测试条目，结束前全部删除，不读取任何其他条目。
// 另有 -mode passfile：候选 4 口令加密文件（Argon2id + XChaCha20-Poly1305）的功能检查与派生耗时实测，纯本地、三平台通用（P3（二））。
// 同一个可执行文件按环境变量 P3_ROLE 重入：父进程（编排、采样、报告）与子进程（对一个候选运行检查项）。
package main

import (
	"errors"
	"fmt"
	"io"
	"os"
)

var (
	errLockRefused       = errors.New("locked 模式会锁住密钥库，只允许在一次性 runner 会话里运行：需设置 P3_ALLOW_LOCK=1（macOS 另需 P3_KEYCHAIN 指向临时钥匙串）")
	errLockNotApplicable = errors.New("本平台没有可从外部锁定的密钥库")
)

func main() {
	if os.Getenv(envRole) == "child" {
		os.Exit(runChild())
	}
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func say(w io.Writer, format string, a ...any) { _, _ = fmt.Fprintf(w, format, a...) }
