// Command duohelm-gateway 是独立网关宿主的二进制入口：跨机 mTLS 网关服务与同机的管理命令行。
//
// 命令行由 cobra 解析（见 cli.go），退出码：0 成功；1 运行期错误；2 用法错误；3 无法连接本机运行中的网关
// （未运行、状态文件非法、鉴权失败）。
//
//	duohelm-gateway --version
//	duohelm-gateway serve --listen <地址> [--data-dir <目录>] [--plugin-dir <目录>] [--heartbeat-timeout 15s]
//	duohelm-gateway pair [--ttl 5m] [--json]
//	duohelm-gateway unpair [--json]
//	duohelm-gateway status [--json]
//	duohelm-gateway guard [--max-per-minute N] [--json]
//	duohelm-gateway disable-execution | enable-execution
//	duohelm-gateway update check [--manifest-url <URL>|--offline-dir <目录>] [--pubkey-file <文件>] [--json]
//	duohelm-gateway update apply [同 check 的参数] [--yes]   （Issue #87 P8.2c；网关没有停机接口，运行中拒绝更新）
//
// 除 serve 外的子命令都是本机管理命令：读取 <数据目录>/gateway-api.json 连接同机网关的回环管理服务
// （gateway/internal/admin），没有任何跨机入口。
package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/xiaoapple0/duohelm/internal/updatecli"
	"github.com/xiaoapple0/duohelm/internal/updatecli/builtin"
)

// version 由 M4 打包阶段用 -ldflags -X 注入真实版本，此前固定为 dev。
var version = "dev"

// updateEnv 返回本二进制内置的更新环境（Component 与 CurrentVersion 由本包的 update 命令补全）。
func updateEnv() updatecli.Env { return builtin.For(version) }

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err := execute(ctx, os.Args[1:], Env{
		Stdout: os.Stdout, Stderr: os.Stderr, Version: version,
		// 内置更新源与信任公钥：发布构建按渠道（版本号带预发布标识为预发布渠道）经 -ldflags 注入，dev 构建与未注入渠道的构建为空，
		// 此时 --manifest-url 一律被拒绝，只能用 --offline-dir 配合 --pubkey-file 更新；见 internal/updatecli/builtin。
		Update: updateEnv(),
		Stdin:  os.Stdin, IsTerminal: isTerminal,
	})
	stop()
	if err != nil {
		fmt.Fprintln(os.Stderr, "duohelm-gateway:", err)
		os.Exit(exitCode(err))
	}
}
