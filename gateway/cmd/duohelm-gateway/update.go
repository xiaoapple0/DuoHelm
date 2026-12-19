package main

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"

	"github.com/spf13/cobra"

	"github.com/xiaoapple0/duohelm/gateway/internal/admin"
	"github.com/xiaoapple0/duohelm/internal/netguard"
	"github.com/xiaoapple0/duohelm/internal/update"
	"github.com/xiaoapple0/duohelm/internal/updatecli"
	"github.com/xiaoapple0/duohelm/kernel/apistate"
)

// updateComponent 是 duohelm-gateway 在更新清单里的组件名。
const updateComponent = "duohelm-gateway"

// updateEnv 补全 Env.Update 里由本命令决定的字段。
func (e *Env) updateEnv() updatecli.Env {
	ue := e.Update
	ue.Component = updateComponent
	ue.CurrentVersion = e.Version
	return ue
}

// updateErr 把 updatecli 的用法错误映射成本包的 [*usageError]（退出码 2），其余原样返回。
func updateErr(err error) error {
	var u *updatecli.UsageError
	if errors.As(err, &u) {
		return usagef("%s", u.Msg)
	}
	return err
}

func updateOptionsFlags(cmd *cobra.Command, o *updatecli.Options, asJSON *bool) {
	cmd.Flags().StringVar(&o.ManifestURL, "manifest-url", "", "更新清单 manifest.json 的 HTTPS 地址（签名取自同地址加 .sig；只允许内置更新源，与 --offline-dir 互斥）")
	cmd.Flags().StringVar(&o.OfflineDir, "offline-dir", "", "离线更新目录：放 manifest.json、manifest.json.sig 与制品文件，不发任何网络请求（与 --manifest-url 互斥）")
	cmd.Flags().StringVar(&o.PubkeyFile, "pubkey-file", "", "信任的 Ed25519 公钥文件（duohelm-sign 生成的 .pub）；给出时只信任其中的公钥，不给则用内置公钥")
	cmd.Flags().BoolVar(asJSON, "json", false, "输出 JSON")
}

func newUpdateCmd(g *globals, env *Env) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "update",
		Short: "检查并应用经 Ed25519 签名校验的自动更新",
		Long: "检查并应用自动更新：清单必须经信任公钥验签，防降级与防冻结，制品经 SHA-256 校验，替换失败自动回滚。\n" +
			"网关没有远程停机接口：应用更新前本机网关（serve）必须已经停止，否则拒绝更新；替换完成后请自行重新启动。",
		Args: cobra.NoArgs,
		RunE: func(*cobra.Command, []string) error {
			return usagef("缺少子命令：update check 或 update apply（用 duohelm-gateway update --help 查看用法）")
		},
	}
	cmd.AddCommand(newUpdateCheckCmd(env), newUpdateApplyCmd(g, env))
	return cmd
}

func newUpdateCheckCmd(env *Env) *cobra.Command {
	var (
		o      updatecli.Options
		asJSON bool
	)
	cmd := &cobra.Command{
		Use:   "check",
		Short: "检查是否有可用更新（只读，不下载制品、不改动任何文件）",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			res, err := updatecli.Check(cmd.Context(), env.updateEnv(), o)
			if err != nil {
				return updateErr(err)
			}
			if asJSON {
				return updatecli.WriteJSON(env.Stdout, res)
			}
			return updatecli.WriteCheckHuman(env.Stdout, res)
		},
	}
	updateOptionsFlags(cmd, &o, &asJSON)
	return cmd
}

func newUpdateApplyCmd(g *globals, env *Env) *cobra.Command {
	var (
		o      updatecli.Options
		asJSON bool
	)
	cmd := &cobra.Command{
		Use:   "apply",
		Short: "下载、校验并应用更新（需要确认：终端里输入 update，或加 --yes）",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			dir, err := g.resolveDataDir(cmd, env)
			if err != nil {
				return err
			}
			res, err := updatecli.Apply(cmd.Context(), env.updateEnv(), o,
				updatecli.IO{Stdin: env.Stdin, IsTerminal: env.IsTerminal, Prompt: env.Stderr},
				func(context.Context, update.Plan) (bool, error) { return false, requireGatewayStopped(dir) })
			if err != nil {
				return updateErr(err)
			}
			if asJSON {
				return updatecli.WriteJSON(env.Stdout, res)
			}
			return updatecli.WriteApplyHuman(env.Stdout, res)
		},
	}
	updateOptionsFlags(cmd, &o, &asJSON)
	cmd.Flags().BoolVar(&o.Yes, "yes", false, "跳过确认（脚本与非终端环境必须显式给出）")
	return cmd
}

// requireGatewayStopped 是网关的“停 daemon”步骤：网关没有远程停机接口（也没有审计链），所以不替它停机，
// 只确认本机数据目录下没有网关在运行；还在运行就中止更新，不替换任何文件（Fail-Closed）。
// 判定与 serve 启动前的 [checkNotRunning] 不同：serve 面对不可信的状态文件可以覆盖它，更新却不能——读取失败意味着“未知”而不是“没有运行”。
// 只有状态文件不存在（[apistate.ErrNotRunning]）或其管理地址已无人监听（上次异常退出的残留）才视为没有运行；
// 状态文件损坏、权限过宽、不是普通文件或其他读取错误一律中止更新（Fail-Closed），由用户确认网关已停止并清理该文件后重试。
// 这是尽力而为的检查，不是锁：它挡不住另一个数据目录下的网关，也挡不住检查之后才启动的网关（Windows 上替换运行中的二进制会失败并回滚）。
func requireGatewayStopped(dir string) error {
	stt, err := apistate.ReadFile(dir, admin.StateFileName)
	if errors.Is(err, apistate.ErrNotRunning) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("无法确认网关是否在运行（读取 %s 失败），请确认网关已停止并删除该状态文件后重试: %w", filepath.Join(dir, admin.StateFileName), err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), probeTimeout)
	defer cancel()
	conn, err := netguard.DialContext(ctx, "tcp", stt.Addr) // 管理地址必为回环；经 netguard 拨号，任何非回环地址在拨号前就被拒绝
	if err != nil {
		return nil
	}
	_ = conn.Close()
	return fmt.Errorf("网关仍在运行（管理地址 %s，pid %d），请先停止 duohelm-gateway serve 再更新", stt.Addr, stt.PID)
}
