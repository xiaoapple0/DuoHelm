package cli

import (
	"context"
	"fmt"
	"io"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/spf13/cobra"

	kernelv1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/kernel/v1"
	"github.com/xiaoapple0/duohelm/kernel/client"
)

// 本文件是 duohelm gateway 子命令（Issue #85 G3b-2）：跨机网关的列表、配对与解除配对，全部只是内核控制 API 的客户端。

// pairOpTimeout 是 gateway pair 的超时：内核要拨号网关、完成握手与配对、写库并写密钥库，
// 比查询用的 10 秒长；服务端自己对每一步另有时限，这里只是兜底。
const pairOpTimeout = 60 * time.Second

// redactedCode 是配对码在 CLI 文本里的替身，与内核控制 API 一致。
const redactedCode = "[已隐藏]"

var gatewayTableHeader = []string{"ID", "NAME", "ADDR", "STATE", "ENABLED", "PAIRED AT"}

func newGatewayCmd(g *globals, env *Env) *cobra.Command {
	cmd := &cobra.Command{
		Use:           "gateway",
		Short:         "管理跨机网关（list、pair、unpair）",
		Args:          cobra.NoArgs,
		SilenceErrors: true,
		SilenceUsage:  true,
		RunE: func(*cobra.Command, []string) error {
			return Usagef("缺少子命令 list、pair 或 unpair（用 duohelm gateway --help 查看用法）")
		},
	}
	cmd.AddCommand(newGatewayListCmd(g, env), newGatewayPairCmd(g, env), newGatewayUnpairCmd(g, env))
	return cmd
}

func newGatewayListCmd(g *globals, env *Env) *cobra.Command {
	return &cobra.Command{
		Use:   "list",
		Short: "列出已配对的网关及其连接状态（按网关 ID 升序）",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return g.withClient(cmd, env, rpcTimeout, func(ctx context.Context, c *client.Client) error {
				resp, err := c.ListGateways(ctx, connect.NewRequest(&kernelv1.ListGatewaysRequest{}))
				if err != nil {
					return fmt.Errorf("列出网关: %w", err)
				}
				if g.json {
					return writeJSON(env.Stdout, resp.Msg)
				}
				return printGateways(env.Stdout, resp.Msg.GetGateways())
			})
		},
	}
}

func newGatewayPairCmd(g *globals, env *Env) *cobra.Command {
	var name, addr, code, fingerprint string
	cmd := &cobra.Command{
		Use:   "pair --name <显示名> --addr <host:port> --code <配对码> [--fingerprint <指纹>]",
		Short: "用网关本机 duohelm-gateway pair 给出的一次性配对码与网关配对",
		Long: "内核主动连接网关、校验服务端证书指纹并提交内核的客户端证书，成功后自动开始连接。\n" +
			"配对码是凭证：本命令不会把它写进任何输出或错误信息。命令行参数可能被同机其他用户的进程列表看到，\n" +
			"只在可信的单用户主机上使用，并让 shell 不要把这条命令记入历史。\n" +
			"网关地址既不是回环也不是私网地址时会连接公网：DuoHelm 不提供中继，请先用 WireGuard 或 Tailscale 等虚拟内网连接两台主机。",
		// 不用 cobra.NoArgs：它的错误文本会原样回显多余的位置参数，而误把配对码写成位置参数正是典型笔误。
		Args: func(_ *cobra.Command, args []string) error {
			if len(args) > 0 {
				return Usagef("gateway pair 不接受位置参数，请用 --name / --addr / --code 给出（用 duohelm gateway pair --help 查看用法）")
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, _ []string) error {
			// 缺参数与空白的用法错误只点名参数，不回显取值（--code 的取值就是凭证）。
			for _, f := range []struct{ flag, what, v string }{
				{"name", "--name", name}, {"addr", "--addr", addr}, {"code", "--code", code},
			} {
				if !cmd.Flags().Changed(f.flag) {
					return Usagef("缺少 %s（用 duohelm gateway pair --help 查看用法）", f.what)
				}
				if strings.TrimSpace(f.v) == "" {
					return Usagef("%s不能为空白", f.what)
				}
			}
			if cmd.Flags().Changed("fingerprint") {
				if err := requireName("--fingerprint", fingerprint); err != nil {
					return err
				}
			}
			err := g.withClient(cmd, env, pairOpTimeout, func(ctx context.Context, c *client.Client) error {
				resp, err := c.PairGateway(ctx, connect.NewRequest(&kernelv1.PairGatewayRequest{
					Name: name, Addr: addr, PairingCode: code, ServerFingerprint: fingerprint,
				}))
				if err != nil {
					return fmt.Errorf("配对网关: %w", err)
				}
				if g.json {
					return writeJSON(env.Stdout, redactPairResponse(resp.Msg, code))
				}
				if err := printGateways(env.Stdout, []*kernelv1.GatewayInfo{resp.Msg.GetGateway()}); err != nil {
					return err
				}
				// 风险提示（例如跨公网建议改用 WireGuard / Tailscale）写到 stderr，不混进可被脚本解析的表格。
				for _, w := range resp.Msg.GetWarnings() {
					if _, err := fmt.Fprintf(env.Stderr, "警告: %s\n", cell(redactCode(w, code))); err != nil {
						return err
					}
				}
				return nil
			})
			return redactError(err, code)
		},
	}
	cmd.Flags().StringVar(&name, "name", "", "网关显示名（必填，最长 64 字节）")
	cmd.Flags().StringVar(&addr, "addr", "", "网关地址 host:port（必填）")
	cmd.Flags().StringVar(&code, "code", "", "网关本机 duohelm-gateway pair 给出的一次性配对码（必填）")
	cmd.Flags().StringVar(&fingerprint, "fingerprint", "", "可选：带外核对过的完整服务端证书指纹（64 位十六进制，可带冒号），必须与配对码内嵌的指纹一致")
	return cmd
}

func newGatewayUnpairCmd(g *globals, env *Env) *cobra.Command {
	return &cobra.Command{
		Use:   "unpair <网关ID>",
		Short: "解除与网关的配对：断开连接并删除内核保存的配对记录与客户端私钥",
		Long: "网关 ID 见 duohelm gateway list。本命令只删内核侧的记录：网关侧仍保留内核的客户端证书，\n" +
			"需要在网关主机上另行执行 duohelm-gateway unpair，网关才会拒绝这个内核。",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			id := args[0]
			if err := requireName("网关 ID", id); err != nil {
				return err
			}
			return g.withClient(cmd, env, rpcTimeout, func(ctx context.Context, c *client.Client) error {
				resp, err := c.UnpairGateway(ctx, connect.NewRequest(&kernelv1.UnpairGatewayRequest{GatewayId: id}))
				if err != nil {
					return fmt.Errorf("解除网关 %s 的配对: %w", cell(id), err)
				}
				if g.json {
					return writeJSON(env.Stdout, resp.Msg)
				}
				_, err = fmt.Fprintf(env.Stdout, "已解除与网关 %s 的配对（内核侧）。网关主机上仍保留本内核的证书，需要在网关主机执行 duohelm-gateway unpair。\n", cell(id))
				return err
			})
		},
	}
}

// printGateways 输出网关表；没有网关时输出一行说明而不是只有表头。
func printGateways(w io.Writer, gateways []*kernelv1.GatewayInfo) error {
	if len(gateways) == 0 {
		_, err := io.WriteString(w, "没有已配对的网关\n")
		return err
	}
	rows := make([][]string, 0, len(gateways))
	for _, gw := range gateways {
		rows = append(rows, []string{
			cell(gw.GetGatewayId()), cell(gw.GetName()), cell(gw.GetAddr()), gatewayStateName(gw.GetState()),
			yesNo(gw.GetEnabled()), formatTimeNs(gw.GetPairedAtNs()),
		})
	}
	return writeTable(w, gatewayTableHeader, rows)
}

// gatewayStateName 把连接状态枚举转成小写短名；未设置或不认识的取值展示为 unknown，绝不当作 online。
func gatewayStateName(s kernelv1.GatewayState) string {
	switch s {
	case kernelv1.GatewayState_GATEWAY_STATE_LOCKED:
		return "locked"
	case kernelv1.GatewayState_GATEWAY_STATE_OFFLINE:
		return "offline"
	case kernelv1.GatewayState_GATEWAY_STATE_RECONCILING:
		return "reconciling"
	case kernelv1.GatewayState_GATEWAY_STATE_ONLINE:
		return "online"
	}
	return "unknown"
}

// redactedError 是抹掉配对码之后的错误：文本是脱敏后的，Unwrap 保留原错误链，ExitCode 才能据 errors.Is 得到退出码 3。
// 原错误只用于 errors.Is / As 判定，不参与文本输出。
type redactedError struct {
	msg string
	err error
}

func (e *redactedError) Error() string { return e.msg }
func (e *redactedError) Unwrap() error { return e.err }

// redactError 抹掉 err 文本里的配对码；err 为 nil 或文本本来就不含配对码时原样返回。
func redactError(err error, code string) error {
	if err == nil {
		return nil
	}
	msg := err.Error()
	if clean := redactCode(msg, code); clean != msg {
		return &redactedError{msg: clean, err: err}
	}
	return err
}

// redactPairResponse 返回抹掉配对码的响应副本：正常情况下服务端已抹过，这里是第二道防线。
func redactPairResponse(m *kernelv1.PairGatewayResponse, code string) *kernelv1.PairGatewayResponse {
	out := &kernelv1.PairGatewayResponse{Gateway: m.GetGateway()}
	for _, w := range m.GetWarnings() {
		out.Warnings = append(out.Warnings, redactCode(w, code))
	}
	return out
}

// redactCode 抹掉 s 中出现的配对码：原文，以及去掉 '-' 与空格后的规范写法，大小写不敏感。code 为空时原样返回。
func redactCode(s, code string) string {
	if code == "" {
		return s
	}
	s = replaceFold(s, code, redactedCode)
	if canon := canonicalCode(code); canon != "" {
		s = replaceFold(s, canon, redactedCode)
	}
	return s
}

// canonicalCode 去掉配对码里的分隔符 '-' 与空格。
func canonicalCode(raw string) string {
	return strings.Map(func(r rune) rune {
		if r == '-' || r == ' ' {
			return -1
		}
		return r
	}, raw)
}

// replaceFold 把 s 中所有与 old 大小写不敏感相等的片段换成 repl（逐 rune 窗口用 strings.EqualFold 比较，不依赖 ToLower 保持字节长度）。
func replaceFold(s, old, repl string) string {
	var b strings.Builder
	rs := []rune(s)
	n := len([]rune(old))
	for i := 0; i < len(rs); {
		if i+n <= len(rs) && strings.EqualFold(string(rs[i:i+n]), old) {
			b.WriteString(repl)
			i += n
			continue
		}
		b.WriteRune(rs[i])
		i++
	}
	return b.String()
}
