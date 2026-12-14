package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"strconv"
	"strings"
	"time"
	"unicode"

	"connectrpc.com/connect"
	"github.com/spf13/cobra"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	gatewayv1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/gateway/v1"
)

const (
	// 与 gateway.proto 对 CreatePairingCodeRequest.ttl_seconds 的约定一致：允许 1 秒到 1 小时。
	minPairTTL = time.Second
	maxPairTTL = time.Hour
	// defaultPairTTL 是 pair 的默认配对码有效期。
	defaultPairTTL = 5 * time.Minute
)

// writeJSON 把 protobuf 消息按 protojson（UseProtoNames、EmitUnpopulated）写成一个缩进的 JSON 文档。
// protojson 会故意随机化空白以防止调用方依赖字节级输出，这里经 json.Indent 规整成确定的两空格缩进。
func writeJSON(w io.Writer, m proto.Message) error {
	raw, err := protojson.MarshalOptions{UseProtoNames: true, EmitUnpopulated: true}.Marshal(m)
	if err != nil {
		return err
	}
	var buf bytes.Buffer
	if err := json.Indent(&buf, raw, "", "  "); err != nil {
		return err
	}
	buf.WriteByte('\n')
	_, err = w.Write(buf.Bytes())
	return err
}

// clean 把文本里的控制字符转义后再显示：内核标识、插件名等来自对端或磁盘的文本不能控制用户的终端。
func clean(s string) string {
	if !strings.ContainsFunc(s, func(r rune) bool { return unicode.IsControl(r) || r == unicode.ReplacementChar }) {
		return s
	}
	q := strconv.QuoteToGraphic(s)
	return q[1 : len(q)-1]
}

func fmtTime(ns int64) string { return time.Unix(0, ns).Format(time.RFC3339) }

func yesNo(b bool) string {
	if b {
		return "是"
	}
	return "否"
}

// ---- pair ----

func newPairCmd(g *globals, env *Env) *cobra.Command {
	var (
		ttl     time.Duration
		jsonOut bool
	)
	cmd := &cobra.Command{
		Use:   "pair [--ttl 5m] [--json]",
		Short: "在本机运行中的网关上生成一次性配对码（内嵌服务端证书指纹）",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if ttl < minPairTTL || ttl > maxPairTTL {
				return usagef("--ttl 必须在 %s 到 %s 之间", minPairTTL, maxPairTTL)
			}
			if ttl%time.Second != 0 {
				return usagef("--ttl 必须是整秒")
			}
			return g.withAdmin(cmd, env, func(ctx context.Context, c *adminClient) error {
				resp, err := c.CreatePairingCode(ctx, connect.NewRequest(&gatewayv1.CreatePairingCodeRequest{TtlSeconds: uint32(ttl / time.Second)}))
				if err != nil {
					return c.classify("生成配对码", err)
				}
				// 配对码只出现在这条命令的标准输出里（人类输出与 --json 都是；它是这条命令的产物，网关不会再次返回），
				// 不进入日志与错误。
				if jsonOut {
					return writeJSON(env.Stdout, resp.Msg)
				}
				m := resp.Msg
				_, err = fmt.Fprintf(env.Stdout, "配对码：%s\n服务端证书指纹：%s\n网关标识：%s\n有效期至：%s\n"+
					"配对码只显示这一次，一次配对成功或超过有效期后作废；请通过安全渠道交给内核主机，不要写入日志或工单。\n",
					m.GetPairingCode(), m.GetServerCertFingerprint(), m.GetGatewayId(), fmtTime(m.GetExpiresAtNs()))
				return err
			})
		},
	}
	cmd.Flags().DurationVar(&ttl, "ttl", defaultPairTTL, "配对码有效期（1s 到 1h，整秒）")
	cmd.Flags().BoolVar(&jsonOut, "json", false, "输出 JSON（protojson；pair 的输出包含配对码，其余命令的输出都不含它）")
	return cmd
}

// ---- unpair ----

func newUnpairCmd(g *globals, env *Env) *cobra.Command {
	var jsonOut bool
	cmd := &cobra.Command{
		Use:   "unpair [--json]",
		Short: "解除与当前内核的配对：作废其证书指纹与未使用的配对码，并立即断开已建立的连接",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return g.withAdmin(cmd, env, func(ctx context.Context, c *adminClient) error {
				resp, err := c.Unpair(ctx, connect.NewRequest(&gatewayv1.UnpairRequest{}))
				if err != nil {
					return c.classify("解除配对", err)
				}
				if jsonOut {
					return writeJSON(env.Stdout, resp.Msg)
				}
				text := "当前没有已配对的内核，未作任何改动。"
				if resp.Msg.GetWasPaired() {
					text = "已解除配对：内核的证书指纹已作废，已建立的连接已断开，网关进入失联保护。"
				}
				_, err = fmt.Fprintln(env.Stdout, text)
				return err
			})
		},
	}
	cmd.Flags().BoolVar(&jsonOut, "json", false, "输出 JSON（protojson）")
	return cmd
}

// ---- status ----

func newStatusCmd(g *globals, env *Env) *cobra.Command {
	var jsonOut bool
	cmd := &cobra.Command{
		Use:   "status [--json]",
		Short: "查看网关的配对、失联保护、急停同步、本地禁止执行、限额与托管插件状态",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return g.withAdmin(cmd, env, func(ctx context.Context, c *adminClient) error {
				resp, err := c.GetLocalStatus(ctx, connect.NewRequest(&gatewayv1.GetLocalStatusRequest{}))
				if err != nil {
					return c.classify("查询网关状态", err)
				}
				if jsonOut {
					return writeJSON(env.Stdout, resp.Msg)
				}
				return printStatus(env.Stdout, resp.Msg)
			})
		},
	}
	cmd.Flags().BoolVar(&jsonOut, "json", false, "输出 JSON（protojson）")
	return cmd
}

// printStatus 输出面向人阅读的状态（不保证稳定）。
func printStatus(w io.Writer, s *gatewayv1.GetLocalStatusResponse) error {
	var b strings.Builder
	fmt.Fprintf(&b, "网关标识：%s\n", clean(s.GetGatewayId()))
	fmt.Fprintf(&b, "版本：%s\n", clean(s.GetVersion()))
	fmt.Fprintf(&b, "跨机监听：%s\n", clean(s.GetListenAddr()))
	fmt.Fprintf(&b, "服务端证书指纹：%s\n", clean(s.GetServerCertFingerprint()))
	fmt.Fprintf(&b, "服务端证书到期：%s\n", fmtTime(s.GetServerCertNotAfterNs()))
	if s.GetPaired() {
		fmt.Fprintf(&b, "配对：已配对（内核标识 %s，证书指纹 %s，配对于 %s）\n",
			clean(s.GetPairedKernelId()), clean(s.GetPairedKernelFingerprint()), fmtTime(s.GetPairedAtNs()))
	} else {
		b.WriteString("配对：未配对\n")
	}
	fmt.Fprintf(&b, "待用配对码：%s\n", yesNo(s.GetPairingCodePending()))
	st := s.GetState()
	if st.GetIsolated() {
		b.WriteString("失联保护：已进入（拒绝一切转发调用，直到内核重建心跳并同步安全状态）\n")
	} else {
		b.WriteString("失联保护：未进入\n")
	}
	if st.GetHalted() {
		b.WriteString("内核急停：!!! 已急停 !!!（拒绝一切转发调用，直到内核同步解除）\n")
	} else {
		b.WriteString("内核急停：未急停\n")
	}
	if st.GetExecutionDisabled() {
		b.WriteString("本地禁止执行：!!! 已开启 !!!（用 duohelm-gateway enable-execution 关闭）\n")
	} else {
		b.WriteString("本地禁止执行：未开启\n")
	}
	if s.LastHeartbeatAtNs != nil {
		fmt.Fprintf(&b, "最近心跳：%s\n", fmtTime(s.GetLastHeartbeatAtNs()))
	} else {
		b.WriteString("最近心跳：从未收到\n")
	}
	writeGuard(&b, s.GetGuard())
	r := s.GetRejections()
	fmt.Fprintf(&b, "累计拒绝：失联保护 %d，急停 %d，本地禁止执行 %d，不在白名单 %d，超频次 %d\n",
		r.GetIsolated(), r.GetHalted(), r.GetExecutionDisabled(), r.GetNotAllowed(), r.GetRateLimited())
	if ps := s.GetPlugins(); len(ps) == 0 {
		b.WriteString("托管插件：无\n")
	} else {
		b.WriteString("托管插件：\n")
		for _, p := range ps {
			fmt.Fprintf(&b, "  %s（%s %s）%s\n", clean(p.GetName()), clean(p.GetPluginId()), clean(p.GetPluginVersion()), pluginState(p.GetState()))
		}
	}
	_, err := io.WriteString(w, b.String())
	return err
}

func pluginState(s gatewayv1.HostedPluginState) string {
	return strings.ToLower(strings.TrimPrefix(s.String(), "HOSTED_PLUGIN_STATE_"))
}

func writeGuard(b *strings.Builder, cfg *gatewayv1.GuardConfig) {
	methods := make([]string, 0, len(cfg.GetAllowedMethods()))
	for _, m := range cfg.GetAllowedMethods() {
		methods = append(methods, clean(m))
	}
	list := strings.Join(methods, "，")
	if list == "" {
		list = "（空：拒绝一切转发）"
	}
	fmt.Fprintf(b, "兜底限额：每分钟最多 %d 次；允许的方法：%s\n", cfg.GetMaxCallsPerMinute(), list)
}

// ---- guard ----

func newGuardCmd(g *globals, env *Env) *cobra.Command {
	var (
		maxPerMinute int64
		jsonOut      bool
	)
	cmd := &cobra.Command{
		Use:   "guard [--max-per-minute N] [--json]",
		Short: "查看兜底限额；给出 --max-per-minute 时调低每分钟最大调用次数（只允许调低，放宽请在网关主机本地改配置并重启）",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			set := cmd.Flags().Changed("max-per-minute")
			if set && (maxPerMinute < 1 || maxPerMinute > math.MaxUint32) {
				return usagef("--max-per-minute 必须在 1 到 %d 之间", uint32(math.MaxUint32))
			}
			return g.withAdmin(cmd, env, func(ctx context.Context, c *adminClient) error {
				var cfg *gatewayv1.GuardConfig
				if set {
					n := uint32(maxPerMinute)
					resp, err := c.SetGuard(ctx, connect.NewRequest(&gatewayv1.SetGuardRequest{MaxCallsPerMinute: &n}))
					if err != nil {
						return c.classify("调低兜底限额", err)
					}
					if jsonOut {
						return writeJSON(env.Stdout, resp.Msg)
					}
					cfg = resp.Msg.GetGuard()
				} else {
					resp, err := c.GetGuard(ctx, connect.NewRequest(&gatewayv1.GetGuardRequest{}))
					if err != nil {
						return c.classify("查询兜底限额", err)
					}
					if jsonOut {
						return writeJSON(env.Stdout, resp.Msg)
					}
					cfg = resp.Msg.GetGuard()
				}
				var b strings.Builder
				writeGuard(&b, cfg)
				_, err := io.WriteString(env.Stdout, b.String())
				return err
			})
		},
	}
	cmd.Flags().Int64Var(&maxPerMinute, "max-per-minute", 0, "把每分钟最大调用次数调低到 N（1 到 4294967295，不得超过当前值）")
	cmd.Flags().BoolVar(&jsonOut, "json", false, "输出 JSON（protojson）")
	return cmd
}

// ---- disable-execution / enable-execution ----

func newExecutionCmd(g *globals, env *Env, disable bool) *cobra.Command {
	use, short, text := "enable-execution", "关闭本地“禁止执行”开关（失联保护与内核急停仍然生效）", "已关闭本地禁止执行。"
	if disable {
		use, short, text = "disable-execution", "打开本地“禁止执行”开关：网关拒绝一切转发调用，重启后保持", "已开启本地禁止执行：网关拒绝一切转发调用。"
	}
	return &cobra.Command{
		Use:   use,
		Short: short,
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return g.withAdmin(cmd, env, func(ctx context.Context, c *adminClient) error {
				resp, err := c.SetExecutionDisabled(ctx, connect.NewRequest(&gatewayv1.SetExecutionDisabledRequest{Disabled: disable}))
				if err != nil {
					return c.classify("设置本地禁止执行", err)
				}
				// 成功响应里的开关值必须与请求一致；不一致意味着状态未知，不能打印“已生效”。
				if resp.Msg.GetExecutionDisabled() != disable {
					return fmt.Errorf("设置本地禁止执行: 网关返回的开关状态与请求不一致，请用 duohelm-gateway status 核对")
				}
				_, err = fmt.Fprintln(env.Stdout, text)
				return err
			})
		},
	}
}
