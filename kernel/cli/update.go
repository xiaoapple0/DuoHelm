package cli

import (
	"context"
	"errors"
	"fmt"

	"github.com/spf13/cobra"

	"github.com/xiaoapple0/duohelm/internal/update"
	"github.com/xiaoapple0/duohelm/internal/updatecli"
	"github.com/xiaoapple0/duohelm/kernel/client"
)

// updateComponent 是 duohelm 在更新清单里的组件名。
const updateComponent = "duohelm"

// updateShutdownReason 是更新前请求内核停机时写进 kernel.shutdown 审计的原因。
const updateShutdownReason = "duohelm update apply"

// updateOptionsFlags 绑定 check 与 apply 共用的来源与信任参数。
func updateOptionsFlags(cmd *cobra.Command, o *updatecli.Options) {
	cmd.Flags().StringVar(&o.ManifestURL, "manifest-url", "", "更新清单 manifest.json 的 HTTPS 地址（签名取自同地址加 .sig；只允许内置更新源，与 --offline-dir 互斥）")
	cmd.Flags().StringVar(&o.OfflineDir, "offline-dir", "", "离线更新目录：放 manifest.json、manifest.json.sig 与制品文件，不发任何网络请求（与 --manifest-url 互斥）")
	cmd.Flags().StringVar(&o.PubkeyFile, "pubkey-file", "", "信任的 Ed25519 公钥文件（duohelm-sign 生成的 .pub）；给出时只信任其中的公钥，不给则用内置公钥")
}

// updateEnv 补全 Env.Update 里由本命令决定的字段。
func (e *Env) updateEnv() updatecli.Env {
	ue := e.Update
	ue.Component = updateComponent
	ue.CurrentVersion = e.Version
	return ue
}

func newUpdateCmd(g *globals, env *Env) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "update",
		Short: "检查并应用经 Ed25519 签名校验的自动更新",
		Long: "检查并应用自动更新：清单必须经信任公钥验签，防降级与防冻结，制品经 SHA-256 校验，替换失败自动回滚。\n" +
			"应用更新前若本机内核正在运行，先经控制 API 请求它有序停机（由内核写 kernel.shutdown 审计，带目标版本与制品摘要），\n" +
			"替换完成后需要自行重新启动 daemon；新版本 daemon 启动时补写 kernel.updated 审计。",
		Args: cobra.NoArgs,
		RunE: func(*cobra.Command, []string) error {
			return Usagef("缺少子命令：update check 或 update apply（用 duohelm update --help 查看用法）")
		},
	}
	cmd.AddCommand(newUpdateCheckCmd(g, env), newUpdateApplyCmd(g, env))
	return cmd
}

func newUpdateCheckCmd(g *globals, env *Env) *cobra.Command {
	var o updatecli.Options
	cmd := &cobra.Command{
		Use:   "check",
		Short: "检查是否有可用更新（只读，不下载制品、不改动任何文件）",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			res, err := updatecli.Check(cmd.Context(), env.updateEnv(), o)
			if err != nil {
				return updateErr(err)
			}
			if g.json {
				return updatecli.WriteJSON(env.Stdout, res)
			}
			return updatecli.WriteCheckHuman(env.Stdout, res)
		},
	}
	updateOptionsFlags(cmd, &o)
	return cmd
}

func newUpdateApplyCmd(g *globals, env *Env) *cobra.Command {
	var o updatecli.Options
	cmd := &cobra.Command{
		Use:   "apply",
		Short: "下载、校验并应用更新（需要确认：终端里输入 update，或加 --yes）",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := g.checkDataDir(cmd); err != nil {
				return err
			}
			res, err := updatecli.Apply(cmd.Context(), env.updateEnv(), o,
				updatecli.IO{Stdin: env.Stdin, IsTerminal: env.IsTerminal, Prompt: env.Stderr},
				func(ctx context.Context, p update.Plan) (bool, error) { return g.stopKernelForUpdate(ctx, cmd, env, p) })
			if err != nil {
				// 失败时 stdout 不输出任何内容；daemon 已被停掉时在 stderr 提示，别让用户以为它还在跑。
				if res != nil && res.DaemonStopped {
					_, _ = fmt.Fprintln(env.Stderr, "注意：更新失败，但更新前运行中的 daemon 已停止，请检查后重新启动它")
				}
				return updateErr(err)
			}
			if g.json {
				return updatecli.WriteJSON(env.Stdout, res)
			}
			return updatecli.WriteApplyHuman(env.Stdout, res)
		},
	}
	updateOptionsFlags(cmd, &o)
	cmd.Flags().BoolVar(&o.Yes, "yes", false, "跳过确认（脚本与非终端环境必须显式给出）")
	return cmd
}

// updateErr 把 updatecli 的用法错误映射成本包的 [*UsageError]（退出码 2），其余原样返回。
func updateErr(err error) error {
	var u *updatecli.UsageError
	if errors.As(err, &u) {
		return Usagef("%s", u.Msg)
	}
	return err
}

// stopKernelForUpdate 是更新的“停 daemon”步骤：本机内核正在运行时，经控制 API 请求有序停机并等它真正退出。
// 请求里带上目标版本与制品 SHA-256，由内核写进 kernel.shutdown 审计（CLI 不持有数据库，R1）。
// 内核没有运行（没有状态文件，或状态文件残留自已退出的内核）时没有东西要停，也没有审计要写，返回 (false, nil)；
// 状态文件无效、鉴权失败、被内核拒绝或等待退出超时一律返回错误，更新随之中止（Fail-Closed，不替换任何文件）。
// 返回的 stopped 为 true 表示内核已受理停机（之后即使等待超时，它也可能已经停了），调用方据此提示用户重新启动 daemon。
func (g *globals) stopKernelForUpdate(ctx context.Context, cmd *cobra.Command, env *Env, p update.Plan) (stopped bool, err error) {
	c, err := g.dial(cmd, env)
	if errors.Is(err, client.ErrNotRunning) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("连接运行中的内核: %w", err)
	}
	defer c.Close()
	rctx, cancel := context.WithTimeout(ctx, rpcTimeout)
	_, err = c.RequestShutdown(rctx, client.ShutdownOptions{
		Reason: updateShutdownReason, UpdateToVersion: p.TargetVersion, ArtifactSHA256: p.Artifact.SHA256,
	})
	cancel()
	switch {
	case errors.Is(err, client.ErrNotRunning):
		return false, nil
	case err != nil:
		return false, fmt.Errorf("请求内核停机: %w", err)
	}
	wctx, wcancel := context.WithTimeout(ctx, defaultShutdownWait)
	defer wcancel()
	if err := c.WaitStopped(wctx); err != nil {
		return true, fmt.Errorf("内核已受理停机，但 %s 内没有确认退出: %w", defaultShutdownWait, err)
	}
	return true, nil
}
